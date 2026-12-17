package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func (e *Engine) redelivery(ctx context.Context, _ map[string]any) error {
	if e.redeliver == nil {
		return fmt.Errorf("补发服务未连接")
	}
	now := time.Now()
	start := time.Date(now.In(ratingLocation).Year(), now.In(ratingLocation).Month(), now.In(ratingLocation).Day(), 0, 0, 0, 0, ratingLocation)
	rows, err := e.db.QueryContext(ctx, `SELECT o.order_no,o.owner_id,o.account_id,o.data FROM xy_orders o JOIN xy_accounts a ON a.owner_id=o.owner_id AND a.account_id=o.account_id WHERE a.status='active' AND a.scheduled_redelivery=1 AND (a.auto_confirm=1 OR a.only_send_card=1 OR EXISTS(SELECT 1 FROM resource_records r WHERE r.owner_id=a.owner_id AND r.account_id=a.account_id AND r.kind='agree_deliver' AND r.enabled=1 AND json_extract(r.data,'$.enabled')=1 AND COALESCE(json_extract(r.data,'$.pickup_url'),'')<>'')) AND lower(o.status) IN ('pending_payment','processing','pending_ship') AND COALESCE(json_extract(o.data,'$.auto_delivered'),0)=0 AND COALESCE(json_extract(o.data,'$.card_only_delivered'),0)=0 AND COALESCE(json_extract(o.data,'$.delivery_card_sent'),0)=0 AND COALESCE(json_extract(o.data,'$.delivery_send_in_progress'),0)=0 AND COALESCE(json_extract(o.data,'$.agree_deliver_agreed'),0)=0 AND COALESCE(json_extract(o.data,'$.delivery_result.delivery_incomplete'),0)=0 ORDER BY o.id`)
	if err != nil {
		return err
	}
	type pending struct {
		order, account string
		owner          int64
		data           map[string]any
		placed         time.Time
	}
	var orders []pending
	for rows.Next() {
		var row pending
		var raw string
		if err = rows.Scan(&row.order, &row.owner, &row.account, &raw); err != nil {
			break
		}
		row.data = map[string]any{}
		if json.Unmarshal([]byte(raw), &row.data) != nil {
			continue
		}
		placed, valid := ratingPlacedAt(row.data["placed_at"])
		if !valid || placed.Before(start) || !placed.Before(start.AddDate(0, 0, 1)) {
			continue
		}
		until := deliveryRetryTime(row.data["redelivery_retry_at"])
		if now.Before(until) {
			continue
		}
		orders = append(orders, row)
	}
	rowErr := rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if rowErr != nil {
		return rowErr
	}
	batch := rand.Text()
	var failures []string
	for index, order := range orders {
		var cooled int
		if err := e.db.QueryRowContext(ctx, `SELECT count(*) FROM xy_accounts WHERE owner_id=? AND account_id=? AND CAST(COALESCE(json_extract(metadata,'$.delivery_session_retry_at'),0) AS INTEGER)>?`, order.owner, order.account, now.Unix()).Scan(&cooled); err != nil {
			return err
		}
		if cooled > 0 {
			continue
		}
		err := e.redeliver(ctx, order.order)
		retry := time.Time{}
		if err != nil {
			delay := time.Duration(0)
			if strings.Contains(err.Error(), "订单状态") || strings.Contains(err.Error(), "订单未付款") || strings.Contains(err.Error(), "小刀订单等待") {
				delay = 120 * time.Second
			}
			for _, word := range []string{"token", "expired", "超时", "timeout", "繁忙", "busy", "网络", "network", "不可用", "unavailable", "api请求失败", "无法获取订单状态"} {
				if strings.Contains(strings.ToLower(err.Error()), word) {
					delay = 10 * time.Minute
					break
				}
			}
			retry = time.Now().Add(delay)
			failures = append(failures, order.order+": "+err.Error())
			if strings.Contains(err.Error(), "SESSION_EXPIRED") || strings.Contains(err.Error(), "请重新登录") || strings.Contains(err.Error(), "TOKEN_EMPTY") || strings.Contains(err.Error(), "令牌为空") || strings.Contains(err.Error(), "已掉线") {
				if _, dbErr := e.db.ExecContext(ctx, `UPDATE xy_accounts SET metadata=json_set(COALESCE(metadata,'{}'),'$.delivery_session_retry_at',?) WHERE owner_id=? AND account_id=?`, time.Now().Add(5*time.Minute).Unix(), order.owner, order.account); dbErr != nil {
					return dbErr
				}
			}
		}
		if _, dbErr := e.db.ExecContext(ctx, `UPDATE xy_orders SET data=json_set(data,'$.last_redelivery_attempt',?,'$.redelivery_retry_at',?),updated_at=CURRENT_TIMESTAMP WHERE owner_id=? AND account_id=? AND order_no=?`, time.Now().Unix(), retry.Unix(), order.owner, order.account, order.order); dbErr != nil {
			return dbErr
		}
		logData, _ := json.Marshal(map[string]any{"batch_id": batch, "order_no": order.order, "success": err == nil, "error": errorString(err)})
		level, message := "INFO", "补发货完成"
		if err != nil {
			level, message = "ERROR", "补发货失败"
		}
		if _, dbErr := e.db.ExecContext(ctx, `INSERT INTO event_logs(owner_id,account_id,kind,level,message,data) VALUES(?,?,'scheduled_redelivery',?,?,?)`, order.owner, order.account, level, message, string(logData)); dbErr != nil {
			return dbErr
		}
		if index < len(orders)-1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("补发部分失败: %s", strings.Join(failures, "; "))
	}
	return nil
}
func deliveryRetryTime(value any) time.Time {
	seconds, _ := strconv.ParseFloat(fmt.Sprint(value), 64)
	return time.Unix(int64(seconds), 0)
}
func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
