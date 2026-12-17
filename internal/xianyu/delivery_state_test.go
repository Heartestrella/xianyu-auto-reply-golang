package xianyu

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinianboke/xianyu-auto-go/internal/database"
)

func deliveryFixture(t *testing.T) (*sql.DB, *Manager, Account, *int) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "delivery.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`INSERT INTO xy_accounts(id,owner_id,account_id,cookie,auto_confirm,send_before_confirm) VALUES(1,1,'a','unb=123',1,1);
	 INSERT INTO xy_orders(owner_id,account_id,order_no,item_id,buyer_id,status,data) VALUES(1,'a','order','item','buyer','pending_ship','{"chat_id":"chat","amount":"10","auto_delivered":false}');
	 INSERT INTO xy_catalog_items(owner_id,account_id,item_id,data) VALUES(1,'a','item','{}');
	 INSERT INTO cards(id,user_id,name,type,data) VALUES(1,1,'stock','data','{"data_content":"first\nsecond\nthird"}');
	 INSERT INTO card_item_relations(card_id,item_id) VALUES(1,'item')`)
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(db, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	m.deliveryWait = time.Millisecond
	sent := new(int)
	m.writers["a"] = &activeWriter{send: func(_ int, _ []byte) error { *sent++; return nil }}
	return db, m, Account{ID: 1, OwnerID: 1, AccountID: "a", Cookie: "unb=123", AutoConfirm: true, SendBeforeConfirm: true}, sent
}

func deliveryState(t *testing.T, db *sql.DB) (string, map[string]any, string, int) {
	t.Helper()
	var status, raw, stock string
	var count int
	if err := db.QueryRow(`SELECT status,data FROM xy_orders WHERE order_no='order'`).Scan(&status, &raw); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT json_extract(data,'$.data_content'),COALESCE(json_extract(data,'$.delivery_count'),0) FROM cards WHERE id=1`).Scan(&stock, &count); err != nil {
		t.Fatal(err)
	}
	state := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		t.Fatal(err)
	}
	return status, state, stock, count
}

func TestDeliveryConfirmationFailureSurvivesRetriesAndRestart(t *testing.T) {
	db, m, a, sent := deliveryFixture(t)
	calls := 0
	m.deliveryMTOPCall = func(_ context.Context, o MTOPOptions) MTOPResult {
		calls++
		if o.API != "mtop.taobao.idle.logistic.consign.dummy" || o.Data["orderId"] != "order" {
			t.Fatal("wrong confirmation request", o.API)
		}
		return MTOPResult{Error: "FAIL_SYS_SESSION_EXPIRED::Session过期"}
	}
	for i := 0; i < 6; i++ {
		m.autoDeliver(context.Background(), a, "order", Incoming{ChatID: "chat"})
	}
	restarted := NewManager(db, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	restarted.writers["a"] = m.writers["a"]
	restarted.autoDeliver(context.Background(), a, "order", Incoming{ChatID: "chat"})
	if err := restarted.Redeliver(context.Background(), "order"); err == nil {
		t.Fatal("incomplete shipment should require manual review")
	}
	status, state, stock, count := deliveryState(t, db)
	if *sent != 1 || calls != 1 || stock != "second\nthird" || count != 1 || status != "pending_ship" {
		t.Fatalf("sent=%d confirms=%d stock=%q count=%d status=%s", *sent, calls, stock, count, status)
	}
	if !HasDeliveryAttempt(state) || state["delivery_content"] != "first" || state["amount"] != "10" || state["auto_delivered"] == true || !strings.Contains(stringSetting(state, "delivery_fail_reason"), "Session过期") {
		t.Fatal("lost durable failure state", state)
	}
	result, _ := state["delivery_result"].(map[string]any)
	if result["delivery_incomplete"] != true || result["platform_shipping_confirmed"] != false {
		t.Fatal("failed confirmation marked complete", result)
	}
}

func TestDeliveryPreConfirmationFailureCanRetrySameCard(t *testing.T) {
	db, m, a, sent := deliveryFixture(t)
	a.ConfirmBeforeSend = true
	_, _ = db.Exec(`UPDATE xy_accounts SET confirm_before_send=1,send_before_confirm=0`)
	success := false
	m.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult {
		return MTOPResult{Success: success, Error: "temporary failure"}
	}
	m.autoDeliver(context.Background(), a, "order", Incoming{ChatID: "chat"})
	_, state, stock, count := deliveryState(t, db)
	if *sent != 0 || stock != "first\nsecond\nthird" || count != 0 || HasDeliveryAttempt(state) {
		t.Fatal("pre-send failure consumed stock", state, stock)
	}
	success = true
	m.autoDeliver(context.Background(), a, "order", Incoming{ChatID: "chat"})
	status, state, stock, count := deliveryState(t, db)
	if *sent != 1 || status != "shipped" || stock != "second\nthird" || count != 1 || state["auto_delivered"] != true {
		t.Fatal("retry did not finish original delivery", state, stock)
	}
}

func TestDeliveryOfflineDoesNotReserveStock(t *testing.T) {
	db, m, a, sent := deliveryFixture(t)
	delete(m.writers, "a")
	m.autoDeliver(context.Background(), a, "order", Incoming{ChatID: "chat"})
	_, state, stock, count := deliveryState(t, db)
	if *sent != 0 || count != 0 || stock != "first\nsecond\nthird" || HasDeliveryAttempt(state) {
		t.Fatal("offline account consumed a card")
	}
}

func TestDeliveryUncertainSendRetainsReservedContent(t *testing.T) {
	db, m, a, _ := deliveryFixture(t)
	writes := 0
	m.writers["a"] = &activeWriter{send: func(int, []byte) error { writes++; return errors.New("partial socket write") }}
	for i := 0; i < 3; i++ {
		m.autoDeliver(context.Background(), a, "order", Incoming{ChatID: "chat"})
	}
	_, state, stock, count := deliveryState(t, db)
	if writes != 1 || stock != "second\nthird" || count != 0 || state["delivery_content"] != "first" || state["delivery_send_in_progress"] != true {
		t.Fatal("uncertain write was retried or restocked", state, stock, writes)
	}
}

func TestDeliveryDatabaseFailureDoesNotDuplicate(t *testing.T) {
	for _, phase := range []string{"prepare", "sent"} {
		t.Run(phase, func(t *testing.T) {
			db, m, a, sent := deliveryFixture(t)
			field := "delivery_send_in_progress"
			if phase == "sent" {
				field = "delivery_card_sent"
			}
			_, err := db.Exec(`CREATE TRIGGER fail_delivery_state BEFORE UPDATE ON xy_orders WHEN json_extract(NEW.data,'$.` + field + `')=1 BEGIN SELECT RAISE(ABORT,'simulated persistence failure'); END`)
			if err != nil {
				t.Fatal(err)
			}
			m.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult {
				t.Fatal("must not confirm after persistence failure")
				return MTOPResult{}
			}
			for i := 0; i < 2; i++ {
				m.autoDeliver(context.Background(), a, "order", Incoming{ChatID: "chat"})
			}
			_, state, stock, count := deliveryState(t, db)
			if phase == "prepare" {
				if *sent != 0 || stock != "first\nsecond\nthird" || HasDeliveryAttempt(state) {
					t.Fatal("sent without durable guard", state, stock)
				}
			} else if *sent != 1 || stock != "second\nthird" || !HasDeliveryAttempt(state) {
				t.Fatal("lost guard after successful write", state, stock)
			}
			if count != 0 {
				t.Fatal("counted a transaction that failed", count)
			}
		})
	}
}
