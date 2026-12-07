package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/zhinianboke/xianyu-auto-go/internal/xianyu"
)

var ratingLocation = time.FixedZone("Asia/Shanghai", 8*60*60)

func (e *Engine) SetRatingService(service *xianyu.RatingService) { e.ratings = service }

func (e *Engine) autoRate(ctx context.Context, _ map[string]any) error {
	return e.autoRateAt(ctx, time.Now())
}

func (e *Engine) autoRateAt(ctx context.Context, now time.Time) error {
	accounts, err := e.accountsWithFlag(ctx, "scheduled_rate")
	if err != nil {
		return err
	}
	if e.ratings == nil {
		e.ratings = xianyu.NewRatingService(e.db, e.log, e.callMTOP)
	}
	failures := []string{}
	for _, a := range accounts {
		account := xianyu.Account{ID: a.ID, OwnerID: a.OwnerID, AccountID: a.AccountID, Cookie: a.Cookie, ProxyType: a.ProxyType, ProxyHost: a.ProxyHost, ProxyPort: a.ProxyPort, ProxyUser: a.ProxyUser, ProxyPass: a.ProxyPass}
		if _, enabled := e.ratings.Config(ctx, account); !enabled {
			continue
		}
		orders, err := e.pendingRateOrders(ctx, a, now)
		if err != nil {
			return err
		}
		for i, order := range orders {
			result := e.ratings.Automatic(ctx, account, order.id, order.item, "", true)
			if result.Cookie != "" {
				account.Cookie = result.Cookie
			}
			if result.Skipped {
				continue
			}
			data, _ := json.Marshal(map[string]any{"order_no": order.id, "success": result.Success, "error": result.Error})
			if _, err := e.db.ExecContext(ctx, `INSERT INTO event_logs(owner_id,kind,account_id,level,message,data) VALUES(?,'scheduled_rate',?,?,?,?)`, a.OwnerID, a.AccountID, map[bool]string{true: "INFO", false: "ERROR"}[result.Success], map[bool]string{true: "评价成功", false: "评价失败"}[result.Success], string(data)); err != nil {
				return err
			}
			if !result.Success {
				failures = append(failures, order.id+": "+result.Error)
			}
			if i < len(orders)-1 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * time.Second):
				}
			}
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("评价部分失败: %s", strings.Join(failures, "; "))
	}
	return nil
}

type pendingRatingOrder struct{ id, item string }

func (e *Engine) pendingRateOrders(ctx context.Context, a syncAccount, now time.Time) ([]pendingRatingOrder, error) {
	local := now.In(ratingLocation)
	start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, ratingLocation)
	rows, err := e.db.QueryContext(ctx, `SELECT order_no,COALESCE(item_id,''),data FROM xy_orders WHERE owner_id=? AND account_id=? AND status IN ('shipped','completed') AND COALESCE(json_extract(data,'$.is_rated'),0)=0 ORDER BY id`, a.OwnerID, a.AccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orders := []pendingRatingOrder{}
	for rows.Next() {
		var order pendingRatingOrder
		var raw string
		if err := rows.Scan(&order.id, &order.item, &raw); err != nil {
			return nil, err
		}
		data := map[string]any{}
		if json.Unmarshal([]byte(raw), &data) != nil {
			continue
		}
		placed, valid := ratingPlacedAt(data["placed_at"])
		if valid && !placed.Before(start) && placed.Before(start.AddDate(0, 0, 1)) {
			orders = append(orders, order)
		}
	}
	return orders, rows.Err()
}

func ratingPlacedAt(value any) (time.Time, bool) {
	text := strings.TrimSpace(fmt.Sprint(value))
	if n, ok := value.(float64); ok {
		text = strconv.FormatFloat(n, 'f', 0, 64)
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil && n > 0 {
		if n < 100000000000 {
			return time.Unix(n, 0), true
		}
		return time.UnixMilli(n), true
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, text, ratingLocation); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
