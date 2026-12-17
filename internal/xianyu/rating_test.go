package xianyu

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zhinianboke/xianyu-auto-go/internal/database"
)

func ratingFixture(t *testing.T) (*sql.DB, *RatingService, Account) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "rating.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`INSERT INTO xy_accounts(id,owner_id,account_id,cookie) VALUES(1,1,'a','unb=seller');
	 INSERT INTO resource_records(owner_id,account_id,kind,data) VALUES(1,'a','auto_rate','{"enabled":true,"rate_type":"text","text_content":"好评","thanks_enabled":true,"thanks_content":"谢谢"}');
	 INSERT INTO xy_catalog_items(owner_id,account_id,item_id) VALUES(1,'a','item');
	 INSERT INTO xy_orders(owner_id,account_id,order_no,item_id,buyer_id,status,data) VALUES(1,'a','1234567890123456789','item','buyer','completed','{"chat_id":"123456","delivery_card_sent":true}')`)
	if err != nil {
		t.Fatal(err)
	}
	s := NewRatingService(db, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	return db, s, Account{ID: 1, OwnerID: 1, AccountID: "a", Cookie: "unb=seller"}
}

func ratingDetail(eligible, rated bool) map[string]any {
	nodes := []any{map[string]any{"title": "交易成功", "completed": eligible || rated}}
	if rated {
		nodes = append(nodes, map[string]any{"title": "已评价", "completed": true})
	} else {
		nodes = append(nodes, map[string]any{"title": "待评价", "completed": false})
	}
	return map[string]any{"data": map[string]any{"components": []any{map[string]any{"render": "orderStatusVO", "data": map[string]any{"orderStatusNodeList": nodes}}}}}
}

func TestRatingAutomaticParityAndSharedThanks(t *testing.T) {
	db, s, a := ratingFixture(t)
	calls, sends := 0, 0
	s.call = func(_ context.Context, o MTOPOptions) MTOPResult {
		calls++
		if calls == 1 {
			if o.API != "mtop.idle.web.trade.order.detail" || o.Data["tid"] != "1234567890123456789" {
				t.Fatal("catch-up did not check the selected order", o)
			}
			return MTOPResult{Success: true, Response: ratingDetail(true, false), Cookie: "unb=seller; refreshed=1"}
		}
		if o.API != "mtop.taobao.idle.rate.create" || o.Data["feedback"] != "好评" || o.Cookie != "unb=seller; refreshed=1" {
			t.Fatal("wrong rating submission", o)
		}
		return MTOPResult{Success: true}
	}
	s.SetChatTransport(func(context.Context, string, string, string) (string, error) {
		t.Fatal("existing order chat was ignored")
		return "", nil
	}, func(_ context.Context, account, chat, buyer, message string) (string, error) {
		sends++
		if account != "a" || chat != "123456" || buyer != "buyer" || message != "谢谢" {
			t.Fatal("wrong thanks recipient/content")
		}
		return "mid", nil
	})
	r := s.Automatic(context.Background(), a, "1234567890123456789", "item", "", true)
	if !r.Success || r.Error != "" || calls != 2 || sends != 1 {
		t.Fatalf("rating=%+v calls=%d sends=%d", r, calls, sends)
	}
	// A replay through the IM path, then a manual thanks invocation, must not
	// perform another rating or another successful post-rating send.
	r = s.Automatic(context.Background(), a, "1234567890123456789", "item", "123456", false)
	if !r.Skipped {
		t.Fatal("rated order not skipped", r)
	}
	if err := s.SendThanks(context.Background(), a, "1234567890123456789", ""); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || sends != 1 {
		t.Fatal("duplicate rating/thanks", calls, sends)
	}
	var rated, thanked, delivered int
	if err := db.QueryRow(`SELECT json_extract(data,'$.is_rated'),json_extract(data,'$.is_thanks_sent'),json_extract(data,'$.delivery_card_sent') FROM xy_orders`).Scan(&rated, &thanked, &delivered); err != nil || rated != 1 || thanked != 1 || delivered != 1 {
		t.Fatal("order flags lost", rated, thanked, delivered, err)
	}
}

func TestRatingCooldownTerminalAndAlreadyRated(t *testing.T) {
	for _, mode := range []string{"transient", "terminal", "already_rated", "not_eligible", "session_expired"} {
		t.Run(mode, func(t *testing.T) {
			db, s, a := ratingFixture(t)
			now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
			s.now = func() time.Time { return now }
			calls := 0
			s.call = func(_ context.Context, o MTOPOptions) MTOPResult {
				calls++
				if mode == "session_expired" {
					return MTOPResult{Error: "FAIL_SYS_SESSION_EXPIRED::Session过期"}
				}
				if o.API == "mtop.idle.web.trade.order.detail" {
					return MTOPResult{Success: true, Response: ratingDetail(mode != "not_eligible", mode == "already_rated")}
				}
				if mode == "terminal" {
					return MTOPResult{Error: "FAIL_BIZ_BAD_REQUEST::超出30天的订单不允许评价"}
				}
				return MTOPResult{Error: "稍后重试"}
			}
			r := s.Automatic(context.Background(), a, "1234567890123456789", "item", "", true)
			if mode == "already_rated" {
				if !r.Success || calls != 1 {
					t.Fatal(r, calls)
				}
			} else if r.Success {
				t.Fatal("failure counted as successful evaluation")
			}
			before := calls
			if !s.Automatic(context.Background(), a, "1234567890123456789", "item", "", true).Skipped || calls != before {
				t.Fatal("immediate retry was not suppressed")
			}
			now = now.Add(11 * time.Minute)
			s.Automatic(context.Background(), a, "1234567890123456789", "item", "", true)
			if mode == "terminal" || mode == "already_rated" {
				if calls != before {
					t.Fatal("terminal/rated order retried")
				}
			} else if calls == before {
				t.Fatal("transient failure did not leave cooldown")
			}
			var rated int
			_ = db.QueryRow(`SELECT COALESCE(json_extract(data,'$.is_rated'),0) FROM xy_orders`).Scan(&rated)
			if (rated == 1) != (mode == "terminal" || mode == "already_rated") {
				t.Fatal("wrong terminal status", rated)
			}
		})
	}
}

func TestRatingGuardsAndConcurrentEvents(t *testing.T) {
	db, s, a := ratingFixture(t)
	s.call = func(context.Context, MTOPOptions) MTOPResult {
		t.Fatal("disabled/foreign request made a platform call")
		return MTOPResult{}
	}
	if !s.Automatic(context.Background(), a, "1234567890123456789", "foreign-item", "", false).Skipped {
		t.Fatal("foreign item")
	}
	foreign := a
	foreign.OwnerID = 2
	if !s.Automatic(context.Background(), foreign, "1234567890123456789", "", "", false).Skipped {
		t.Fatal("foreign owner")
	}
	_, _ = db.Exec(`UPDATE resource_records SET data=json_set(data,'$.enabled',json('false'))`)
	if !s.Automatic(context.Background(), a, "1234567890123456789", "item", "", false).Skipped {
		t.Fatal("disabled configuration")
	}
	_, _ = db.Exec(`UPDATE resource_records SET data=json_set(data,'$.enabled',json('true'),'$.thanks_enabled',json('false'))`)
	entered, release := make(chan struct{}), make(chan struct{})
	s.call = func(context.Context, MTOPOptions) MTOPResult {
		close(entered)
		<-release
		return MTOPResult{Success: true}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.Automatic(context.Background(), a, "1234567890123456789", "item", "", false)
	}()
	<-entered
	if !s.Automatic(context.Background(), a, "1234567890123456789", "item", "", true).Skipped {
		t.Error("overlapping scheduler/IM evaluation was not skipped")
	}
	close(release)
	wg.Wait()
}

func TestRatingThanksFailureDoesNotMarkSent(t *testing.T) {
	db, s, a := ratingFixture(t)
	sends := 0
	s.SetChatTransport(nil, func(context.Context, string, string, string, string) (string, error) {
		sends++
		if sends == 1 {
			return "mid", errors.New("platform rejected")
		}
		return "mid", nil
	})
	if s.SendThanks(context.Background(), a, "1234567890123456789", "123456") == nil {
		t.Fatal("missing send failure")
	}
	var sent int
	_ = db.QueryRow(`SELECT COALESCE(json_extract(data,'$.is_thanks_sent'),0) FROM xy_orders`).Scan(&sent)
	if sent != 0 {
		t.Fatal("rejected send marked complete")
	}
	if err := s.SendThanks(context.Background(), a, "1234567890123456789", "123456"); err != nil {
		t.Fatal(err)
	}
	if err := s.SendThanks(context.Background(), a, "1234567890123456789", "123456"); err != nil || sends != 2 {
		t.Fatal("thanks retry/dedup", err, sends)
	}
}

func TestRatingSyncPushOrderIDAndBusinessDispatch(t *testing.T) {
	db, s, a := ratingFixture(t)
	_, _ = db.Exec(`UPDATE resource_records SET data=json_set(data,'$.thanks_enabled',json('false'))`)
	done := make(chan struct{}, 1)
	s.call = func(_ context.Context, o MTOPOptions) MTOPResult {
		if o.API != "mtop.taobao.idle.rate.create" || o.Data["tradeId"] != "1234567890123456789" {
			t.Error("wrong immediate rating", o)
		}
		done <- struct{}{}
		return MTOPResult{Success: true}
	}
	decoded := map[string]any{"1": map[string]any{"2": "123456@goofish", "3": "rating-mid", "10": map[string]any{"senderUserId": "system", "reminderContent": "快给ta一个评价吧~", "reminderUrl": "fleamarket://message_chat?itemId=item"}, "6": map[string]any{"3": map[string]any{"5": `{"dxCard":{"url":"fleamarket://order_detail?id=1234567890123456789"}}`}}}}
	frame, _ := json.Marshal(map[string]any{"body": map[string]any{"syncPushPackage": map[string]any{"data": []any{map[string]any{"data": base64.StdEncoding.EncodeToString(encodeReplyTestMessagePackMap(decoded))}}}}})
	values := ParseIncomingMany("a", frame)
	if len(values) != 1 || extractOrderID(values[0].Raw) != "1234567890123456789" {
		t.Fatal("sync push lost decoded order ID")
	}
	m := NewManager(db, s.log, nil)
	m.SetRatingService(s)
	if err := m.handleIncoming(context.Background(), a, "seller", values[0], func(int, []byte) error { t.Error("system rating message became a keyword/default reply"); return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("rating request not dispatched before system/card filter")
	}
	// Let the async handler finish its state write before fixture cleanup.
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		var rated int
		_ = db.QueryRow(`SELECT COALESCE(json_extract(data,'$.is_rated'),0) FROM xy_orders`).Scan(&rated)
		if rated == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRatingRequestDedupWithoutLocalOrder(t *testing.T) {
	db, s, a := ratingFixture(t)
	_, _ = db.Exec(`DELETE FROM xy_orders; UPDATE resource_records SET data=json_set(data,'$.thanks_enabled',json('false'))`)
	calls := 0
	s.call = func(context.Context, MTOPOptions) MTOPResult { calls++; return MTOPResult{Success: true} }
	m := NewManager(db, s.log, nil)
	m.SetRatingService(s)
	v := Incoming{AccountID: "a", MessageID: "same-platform-message", ChatID: "123456", ItemID: "item", Text: "快给ta一个评价吧~", Raw: []byte(`{"orderId":"1234567890123456789"}`)}
	m.handleRatingRequest(context.Background(), a, v)
	m.handleRatingRequest(context.Background(), a, v)
	if calls != 1 {
		t.Fatal("replayed IM event rated an unsynchronized order twice", calls)
	}
}

func TestRatingTextChecksExplicitRejectionAndCleansPending(t *testing.T) {
	db, s, _ := ratingFixture(t)
	m := NewManager(db, s.log, nil)
	active := &activeWriter{pending: map[string]chan map[string]any{}}
	m.writers["a"] = active
	for _, reject := range []bool{true, false} {
		active.send = func(_ int, payload []byte) error {
			var request map[string]any
			_ = json.Unmarshal(payload, &request)
			active.pendingMu.Lock()
			waiter := active.pending[responseMID(request)]
			active.pendingMu.Unlock()
			response := map[string]any{"code": 200}
			if reject {
				response["body"] = map[string]any{"reason": "risk control"}
			}
			waiter <- response
			return nil
		}
		_, err := m.SendRatingText(context.Background(), "a", "123456", "buyer", "thanks")
		if (err != nil) != reject {
			t.Fatal("send acknowledgement ignored", reject, err)
		}
		if len(active.pending) != 0 {
			t.Fatal("pending send receipt leaked")
		}
	}
}
