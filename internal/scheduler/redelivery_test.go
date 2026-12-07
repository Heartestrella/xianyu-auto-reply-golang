package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/zhinianboke/xianyu-auto-go/internal/database"
)

func TestRedeliveryFailureRetriesAfterCooldown(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "retry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO xy_accounts(owner_id,account_id,cookie,scheduled_redelivery,only_send_card) VALUES(1,'a','cookie',1,1);
	INSERT INTO xy_orders(owner_id,account_id,order_no,status,data) VALUES(1,'a','order','pending_ship',json_object('placed_at',datetime('now','+8 hours')))`)
	if err != nil {
		t.Fatal(err)
	}
	e := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	calls := 0
	e.SetRedelivery(func(context.Context, string) error {
		calls++
		if calls == 1 {
			return errors.New("connection temporarily unavailable")
		}
		return nil
	})
	ctx := context.Background()
	if err = e.redelivery(ctx, nil); err == nil || calls != 1 {
		t.Fatal(calls, err)
	}
	if err = e.redelivery(ctx, nil); err != nil || calls != 1 {
		t.Fatal("cooldown ignored", calls, err)
	}
	if _, err = db.Exec(`UPDATE xy_orders SET data=json_set(data,'$.redelivery_retry_at',strftime('%s','now')-1)`); err != nil {
		t.Fatal(err)
	}
	if err = e.redelivery(ctx, nil); err != nil || calls != 2 {
		t.Fatal("failure never retried", calls, err)
	}
}

func TestRedeliverySkipsDurableCardAttempts(t *testing.T) {
	for _, raw := range []string{
		`{"auto_delivered":false,"card_only_delivered":true}`,
		`{"delivery_card_sent":true}`,
		`{"delivery_send_in_progress":true}`,
		`{"delivery_result":{"delivery_incomplete":true}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "guard.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			_, err = db.Exec(`INSERT INTO xy_accounts(owner_id,account_id,cookie,scheduled_redelivery,auto_confirm) VALUES(1,'a','cookie',1,1);
			 INSERT INTO xy_orders(owner_id,account_id,order_no,status,data) VALUES(1,'a','order','pending_ship',?)`, raw)
			if err != nil {
				t.Fatal(err)
			}
			e := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
			e.SetRedelivery(func(context.Context, string) error { t.Fatal("scheduled retry consumed another card"); return nil })
			if err = e.redelivery(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}
