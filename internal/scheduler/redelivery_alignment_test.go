package scheduler

import (
	"context"
	"fmt"
	"github.com/zhinianboke/xianyu-auto-go/internal/database"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"
)

func TestRedeliverySelectsOnlyTodayAndEnabledModes(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "selection.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().In(ratingLocation)
	for _, account := range []string{"active", "disabled", "agree"} {
		_, err = db.Exec(`INSERT INTO xy_accounts(owner_id,account_id,cookie,scheduled_redelivery,auto_confirm) VALUES(1,?,'test',1,?)`, account, account == "active")
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.Exec(`INSERT INTO resource_records(owner_id,account_id,kind,data) VALUES(1,'agree','agree_deliver','{"enabled":true,"pickup_url":"https://example.test/pickup"}')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		order, account, status string
		placed                 any
		guard                  string
	}{
		{"today", "active", "pending_ship", now.Format(time.RFC3339), ""},
		{"paid-check", "active", "pending_payment", now.UnixMilli(), ""},
		{"processing-check", "active", "processing", now.Format("2006-01-02 15:04:05"), ""},
		{"old", "active", "pending_ship", now.AddDate(0, 0, -1).Format(time.RFC3339), ""},
		{"missing", "active", "pending_ship", nil, ""},
		{"shipped", "active", "shipped", now.UnixMilli(), ""},
		{"off", "disabled", "pending_ship", now.UnixMilli(), ""},
		{"guarded", "active", "pending_ship", now.UnixMilli(), "delivery_card_sent"},
		{"agree-link", "agree", "pending_ship", now.UnixMilli(), ""},
	} {
		_, err = db.Exec(`INSERT INTO xy_orders(owner_id,account_id,order_no,status,data) VALUES(1,?,?,?,json_object('placed_at',?))`, row.account, row.order, row.status, row.placed)
		if err != nil {
			t.Fatal(err)
		}
		if row.guard != "" {
			_, err = db.Exec(`UPDATE xy_orders SET data=json_set(data,?,json('true')) WHERE order_no=?`, "$."+row.guard, row.order)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	engine := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var orders []string
	engine.SetRedelivery(func(_ context.Context, order string) error { orders = append(orders, order); return nil })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := engine.redelivery(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(orders) != "[today paid-check processing-check agree-link]" {
		t.Fatal(orders)
	}
}
