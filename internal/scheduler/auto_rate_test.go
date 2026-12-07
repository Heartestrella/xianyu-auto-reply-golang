package scheduler

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/zhinianboke/xianyu-auto-go/internal/database"
	"github.com/zhinianboke/xianyu-auto-go/internal/xianyu"
)

func TestPendingRatingsUseRealPlacedDateAndBeijingDay(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "rating.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)
	today := time.Date(2026, 12, 3, 0, 1, 0, 0, ratingLocation)
	for _, row := range []struct {
		id, status, account string
		owner               int
		placed              any
		rated               bool
	}{
		{"milliseconds", "completed", "a", 1, today.UnixMilli(), false},
		{"seconds", "shipped", "a", 1, today.Unix(), false},
		{"text", "completed", "a", 1, "2026-12-03 00:01:00", false},
		{"utc", "completed", "a", 1, today.UTC().Format(time.RFC3339), false},
		{"old-imported-today", "completed", "a", 1, now.AddDate(0, 0, -40).UnixMilli(), false},
		{"yesterday", "completed", "a", 1, today.Add(-2 * time.Minute).UnixMilli(), false},
		{"missing-date", "completed", "a", 1, nil, false},
		{"invalid-date", "completed", "a", 1, "not a date", false},
		{"already-rated", "completed", "a", 1, today.UnixMilli(), true},
		{"cancelled", "cancelled", "a", 1, today.UnixMilli(), false},
		{"foreign-account", "completed", "b", 1, today.UnixMilli(), false},
		{"foreign-owner", "completed", "a", 2, today.UnixMilli(), false},
	} {
		data, _ := json.Marshal(map[string]any{"placed_at": row.placed, "is_rated": row.rated})
		if _, err := db.Exec(`INSERT INTO xy_orders(owner_id,account_id,order_no,status,data) VALUES(?,?,?,?,?)`, row.owner, row.account, row.id, row.status, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	e := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	orders, err := e.pendingRateOrders(context.Background(), syncAccount{OwnerID: 1, AccountID: "a"}, now)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, order := range orders {
		ids = append(ids, order.id)
	}
	if !reflect.DeepEqual(ids, []string{"milliseconds", "seconds", "text", "utc"}) {
		t.Fatalf("unexpected automatic rating candidates: %v", ids)
	}
}

func TestScheduledRatingChecksOnlyLocalEligibleOrder(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "rating.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO xy_accounts(id,owner_id,account_id,cookie,scheduled_rate) VALUES(1,1,'a','unb=seller',1);
	 INSERT INTO resource_records(owner_id,account_id,kind,data) VALUES(1,'a','auto_rate','{"enabled":true,"text_content":"好评"}');
	 INSERT INTO xy_orders(owner_id,account_id,order_no,status,data) VALUES(1,'a','today','completed','{"placed_at":"2026-12-03 08:00:00"}'),(1,'a','old','completed','{"placed_at":"2026-10-01 08:00:00"}')`)
	if err != nil {
		t.Fatal(err)
	}
	e := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	calls := 0
	e.mtopCall = func(_ context.Context, o xianyu.MTOPOptions) xianyu.MTOPResult {
		calls++
		switch o.API {
		case "mtop.idle.web.trade.order.detail":
			if o.Data["tid"] != "today" {
				t.Fatal("old order was checked", o.Data)
			}
			return xianyu.MTOPResult{Success: true, Response: map[string]any{"data": map[string]any{"components": []any{map[string]any{"render": "orderStatusVO", "data": map[string]any{"orderStatusNodeList": []any{map[string]any{"title": "交易成功", "completed": true}, map[string]any{"title": "待评价", "completed": false}}}}}}}}
		case "mtop.taobao.idle.rate.create":
			if o.Data["tradeId"] != "today" {
				t.Fatal("old order was submitted", o.Data)
			}
			return xianyu.MTOPResult{Success: true}
		default:
			t.Fatalf("automatic path must not scan merchant pending list: %s", o.API)
		}
		return xianyu.MTOPResult{}
	}
	for i := 0; i < 2; i++ {
		if err := e.autoRateAt(context.Background(), time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatal("rated order was submitted again", calls)
	}
	var oldRated, logs int
	_ = db.QueryRow(`SELECT COALESCE(json_extract(data,'$.is_rated'),0) FROM xy_orders WHERE order_no='old'`).Scan(&oldRated)
	_ = db.QueryRow(`SELECT count(*) FROM event_logs WHERE kind='scheduled_rate'`).Scan(&logs)
	if oldRated != 0 || logs != 1 {
		t.Fatal("old order or duplicate logs changed", oldRated, logs)
	}
}
