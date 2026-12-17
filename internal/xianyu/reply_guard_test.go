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

func replyFixture(t *testing.T) (*sql.DB, *Manager, Account) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "reply.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Exec(`INSERT INTO xy_accounts(owner_id,account_id,cookie) VALUES(1,'account','unb=seller');
	 INSERT INTO xy_keyword_rules(owner_id,account_id,keyword,reply) VALUES(1,'account','不能用
耗尽','keyword reply');
	 INSERT INTO default_replies(owner_id,account_id,enabled,reply,data) VALUES(1,'account',1,'fallback','{"enabled":true,"reply_once":true,"reply_content":"fallback"}')`); err != nil {
		t.Fatal(err)
	}
	m := NewManager(db, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	return db, m, Account{OwnerID: 1, AccountID: "account", Cookie: "unb=seller"}
}

func buyerMessage(id, message string) Incoming {
	return Incoming{AccountID: "account", ChatID: "chat", SenderID: "buyer", Text: message, Type: "text", MessageID: id}
}

func TestReplyDuplicatePushesAcrossReconnect(t *testing.T) {
	db, m, a := replyFixture(t)
	writes := 0
	write := func(_ int, _ []byte) error { writes++; return nil }
	v := buyerMessage("message-1", "不能用")
	for i := 0; i < 5; i++ {
		if err := m.handleIncoming(context.Background(), a, "seller", v, write); err != nil {
			t.Fatal(err)
		}
		m = NewManager(db, m.log, nil)
	}
	if writes != 1 {
		t.Fatalf("duplicate push wrote %d replies", writes)
	}
	var skipped int
	if err := db.QueryRow(`SELECT count(*) FROM event_logs WHERE kind='auto_reply' AND json_extract(data,'$.decision_reason')='duplicate_message'`).Scan(&skipped); err != nil || skipped != 4 {
		t.Fatalf("duplicate decisions=%d err=%v", skipped, err)
	}
	var seq int
	var name, path string
	if err := db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	reopened, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	m = NewManager(reopened, m.log, nil)
	if err := m.handleIncoming(context.Background(), a, "seller", v, write); err != nil || writes != 1 {
		t.Fatalf("restart repeated an answered message: writes=%d err=%v", writes, err)
	}
}

func TestReportedConversationAndPaidOrderStillHandled(t *testing.T) {
	db, m, a := replyFixture(t)
	a.DeliveryDisabled = true
	if _, err := db.Exec("UPDATE xy_keyword_rules SET keyword=?", "区别\n临时"); err != nil {
		t.Fatal(err)
	}
	writes := 0
	write := func(_ int, payload []byte) error {
		writes++
		var request map[string]any
		_ = json.Unmarshal(payload, &request)
		body := request["body"].([]any)
		if object(body[0])["cid"] != "chat@goofish" {
			t.Fatal("reply addressed to a message ID instead of the conversation")
		}
		return nil
	}
	paid := buyerMessage("paid", "[我已付款，等待你发货]")
	paid.Raw = []byte(`{"orderId":"1234567890123456789"}`)
	for _, v := range []Incoming{
		buyerMessage("order", "[我已拍下，待付款]"), paid,
		buyerMessage("hello", "在吗？"),
		buyerMessage("question", "临时卡和独享卡有啥区别？"),
		buyerMessage("question", "临时卡和独享卡有啥区别？"),
	} {
		if err := m.handleIncoming(context.Background(), a, "seller", v, write); err != nil {
			t.Fatal(err)
		}
	}
	if writes != 2 {
		t.Fatalf("expected one default and one keyword reply, got %d", writes)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM xy_orders WHERE order_no='1234567890123456789'`).Scan(&status); err != nil || status != "pending_ship" {
		t.Fatalf("chat system filter swallowed paid order event: %s %v", status, err)
	}
}

func TestReplyCooldownAndIDIsolation(t *testing.T) {
	for _, cooldown := range []int{0, 3600} {
		t.Run(time.Duration(cooldown).String(), func(t *testing.T) {
			db, m, a := replyFixture(t)
			if _, err := db.Exec(`UPDATE xy_accounts SET message_expire_time=?`, cooldown); err != nil {
				t.Fatal(err)
			}
			writes := 0
			write := func(_ int, _ []byte) error { writes++; return nil }
			for _, id := range []string{"message-1", "message-1", "message-2"} {
				if err := m.handleIncoming(context.Background(), a, "seller", buyerMessage(id, "不能用"), write); err != nil {
					t.Fatal(err)
				}
			}
			want := 1
			if cooldown == 0 {
				want = 2
			}
			other := buyerMessage("message-1", "不能用")
			other.SenderID, other.ChatID = "other-buyer", "other-chat"
			if err := m.handleIncoming(context.Background(), a, "seller", other, write); err != nil {
				t.Fatal(err)
			}
			if writes != want+1 {
				t.Fatalf("writes=%d want=%d", writes, want+1)
			}
		})
	}
}

func TestSystemNoticesDoNotConsumeDefaultReplyOnce(t *testing.T) {
	db, m, a := replyFixture(t)
	writes := 0
	write := func(_ int, _ []byte) error { writes++; return nil }
	for _, message := range []string{"[我已拍下，待付款]", "[我已付款，等待你发货]", "[我发起了退款申请]", "[退款成功，钱款已原路退返]"} {
		if err := m.handleIncoming(context.Background(), a, "seller", buyerMessage(message, message), write); err != nil {
			t.Fatal(err)
		}
	}
	var records int
	_ = db.QueryRow(`SELECT count(*) FROM default_reply_records`).Scan(&records)
	if writes != 0 || records != 0 {
		t.Fatalf("system notices wrote=%d consumed once=%d", writes, records)
	}
	for _, v := range []Incoming{buyerMessage("hello-1", "你好"), buyerMessage("hello-2", "还有人在吗"), buyerMessage("keyword", "额度耗尽了")} {
		if err := m.handleIncoming(context.Background(), a, "seller", v, write); err != nil {
			t.Fatal(err)
		}
	}
	if writes != 2 {
		t.Fatalf("want one default and one keyword reply, got %d", writes)
	}
	var reason string
	_ = db.QueryRow(`SELECT json_extract(data,'$.decision_reason') FROM event_logs WHERE kind='auto_reply' AND json_extract(data,'$.message_id')='hello-2'`).Scan(&reason)
	if reason != "default_reply_once" {
		t.Fatalf("missing explanation for no reply: %q", reason)
	}
}

func TestReplyFailureReleasesClaimAndPartialSendDoesNotRepeatPrefix(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "before first write", true: "after first segment"}[partial], func(t *testing.T) {
			db, m, a := replyFixture(t)
			if partial {
				_, err := db.Exec(`UPDATE xy_keyword_rules SET reply='first######second'`)
				if err != nil {
					t.Fatal(err)
				}
			}
			attempts := 0
			write := func(_ int, _ []byte) error {
				attempts++
				if !partial || attempts == 2 {
					return errors.New("socket closed")
				}
				return nil
			}
			v := buyerMessage("retry", "不能用")
			if err := m.handleIncoming(context.Background(), a, "seller", v, write); err == nil {
				t.Fatal("expected send failure")
			}
			retried := 0
			if err := m.handleIncoming(context.Background(), a, "seller", v, func(_ int, _ []byte) error { retried++; return nil }); err != nil {
				t.Fatal(err)
			}
			if (!partial && retried != 1) || (partial && retried != 0) {
				t.Fatalf("partial=%v retried=%d", partial, retried)
			}
		})
	}
}

func TestReplyClaimConcurrencyAndExpiry(t *testing.T) {
	db, m, a := replyFixture(t)
	v := buyerMessage("parallel", "不能用")
	now := time.Now()
	claims := make(chan replyClaim, 10)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			claim, reason, err := m.claimReply(context.Background(), a, v, now)
			if err != nil {
				t.Error(err)
			} else if reason == "" {
				claims <- claim
			}
		}()
	}
	wg.Wait()
	close(claims)
	if len(claims) != 1 {
		t.Fatalf("concurrent winners=%d", len(claims))
	}
	first := <-claims
	// A crashed worker's pending lease expires. A stale completion must not
	// delete a new worker's claim for the same message.
	second, reason, err := m.claimReply(context.Background(), a, v, now.Add(6*time.Minute))
	if err != nil || reason != "" {
		t.Fatalf("expired lease not reclaimed: %q %v", reason, err)
	}
	m.finishReplyClaim(a, first, false)
	var retained int
	_ = db.QueryRow(`SELECT count(*) FROM auto_reply_receipts WHERE claim_token=?`, second.token).Scan(&retained)
	if retained != len(second.keys) {
		t.Fatalf("stale completion removed current claim")
	}
}

func TestPushAcknowledgement(t *testing.T) {
	request := map[string]any{"lwp": "/s/sync", "headers": map[string]any{"mid": "push-mid", "sid": "session", "app-key": "app", "token": "must-not-echo"}}
	var ack map[string]any
	if err := json.Unmarshal(PushAcknowledgement(request), &ack); err != nil {
		t.Fatal(err)
	}
	headers := object(ack["headers"])
	if ack["code"] != float64(200) || headers["mid"] != "push-mid" || headers["sid"] != "session" || headers["token"] != nil {
		t.Fatalf("invalid acknowledgement: %v", ack)
	}
	request["code"] = 200
	if len(PushAcknowledgement(request)) != 0 || len(PushAcknowledgement(ack)) != 0 {
		t.Fatal("acknowledgement loop on RPC response")
	}
}

func TestParseIncomingRealEnvelope(t *testing.T) {
	for _, jsonSync := range []bool{false, true} {
		one := map[string]any{
			"1": map[string]any{"1": "buyer@goofish"},
			"2": "real-chat@goofish", "3": "server-message.PNM", "5": "1795964941210",
			"10": map[string]any{"senderUserId": " buyer@goofish ", "reminderContent": "preview", "reminderUrl": "fleamarket://message_chat?sid=wrong-chat", "extJson": `{"messageId":"metadata-id"}`},
			"6":  map[string]any{"3": map[string]any{"5": `{"metadata":"not content"}`, "1": base64.StdEncoding.EncodeToString([]byte(`{"contentType":1,"text":{"text":"额度耗尽了"}}`))}},
		}
		message := map[string]any{"1": one}
		var packed []byte
		if jsonSync {
			packed, _ = json.Marshal(message)
		} else {
			packed = encodeReplyTestMessagePackMap(message)
		}
		entry := map[string]any{"data": base64.StdEncoding.EncodeToString(packed)}
		frame, _ := json.Marshal(map[string]any{"body": map[string]any{"syncPushPackage": map[string]any{"data": []any{entry, entry}}}})
		messages := ParseIncomingMany("account", frame)
		if len(messages) != 2 {
			t.Fatalf("jsonSync=%v messages=%d", jsonSync, len(messages))
		}
		v := messages[0]
		if v.ChatID != "real-chat" || v.MessageID != "metadata-id" || v.SenderID != "buyer" || v.Text != "额度耗尽了" || v.SentAt.UnixMilli() != 1795964941210 {
			t.Fatalf("incorrect envelope: %+v", v)
		}
	}
}

func TestSystemClassificationPreservesBuyerQuestions(t *testing.T) {
	for _, message := range []string{"已发货为什么还没到", "订单退款后不能用了", "[疑问]这个过期了吗", "有区别吗"} {
		if isSystemNotice(buyerMessage("message", message)) {
			t.Errorf("buyer question incorrectly filtered: %s", message)
		}
	}
	for _, patch := range []func(*Incoming){
		func(v *Incoming) { v.SenderID = "2222880673631@goofish" },
		func(v *Incoming) { v.SenderName = "工作台通知" },
		func(v *Incoming) { applyContent(v, map[string]any{"dxCard": map[string]any{}, "text": "不能用"}) },
	} {
		v := buyerMessage("message", "不能用")
		patch(&v)
		if !isSystemNotice(v) {
			t.Errorf("system notice incorrectly eligible: %+v", v)
		}
	}
	frame := []byte(`{"1":{"1":{"1":"buyer@goofish"},"2":"chat@goofish","3":"message","10":{"extJson":"{\"msgArg1\":\"MsgTips\"}","reminderContent":"活动提醒"}}}`)
	if v, ok := ParseIncoming("account", frame); !ok || !isSystemNotice(v) || v.SenderID != "buyer" {
		t.Fatalf("marketing/fallback sender parse: ok=%v %+v", ok, v)
	}
}

func encodeReplyTestMessagePackMap(value map[string]any) []byte {
	encoded, _ := json.Marshal(value)
	var decoded any
	_ = json.Unmarshal(encoded, &decoded)
	return encodeReplyTestMessagePackValue(decoded)
}

func encodeReplyTestMessagePackValue(value any) []byte {
	switch value := value.(type) {
	case map[string]any:
		out := []byte{byte(0x80 | len(value))}
		for key, item := range value {
			out = append(out, encodeReplyTestMessagePackValue(key)...)
			out = append(out, encodeReplyTestMessagePackValue(item)...)
		}
		return out
	case string:
		if len(value) < 32 {
			return append([]byte{byte(0xa0 | len(value))}, []byte(value)...)
		}
		if len(value) < 256 {
			return append([]byte{0xd9, byte(len(value))}, []byte(value)...)
		}
		panic("test string is too long for str8")
	default:
		panic("unsupported test MessagePack value")
	}
}
