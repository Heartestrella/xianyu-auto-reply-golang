package xianyu

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestReplySendRejection(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		fail bool
	}{
		{`{"code":200,"body":{"messageId":"sent"}}`, false},
		{`{"code":403}`, true},
		{`{"code":200,"body":[{"code":"FAIL_SYS_SESSION_EXPIRED","reason":"session expired"}]}`, true},
		{`{"code":200,"body":{"code":"500","moreInfo":"blocked"}}`, true},
		{`{"code":200,"body":{"reason":"risk control","moreInfo":"do not retry"}}`, true},
	} {
		var response map[string]any
		_ = json.Unmarshal([]byte(tc.raw), &response)
		if got := replySendRejection(response); (got != "") != tc.fail {
			t.Fatalf("response=%s rejection=%q", tc.raw, got)
		}
	}
}

func TestReplySendAcknowledgementAndRejectedOnceRetry(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		t.Run(map[bool]string{false: "accepted", true: "rejected"}[rejected], func(t *testing.T) {
			db, m, a := replyFixture(t)
			active := &activeWriter{pending: map[string]chan map[string]any{}}
			m.writers[a.AccountID] = active
			writes := 0
			write := func(_ int, payload []byte) error {
				writes++
				var request map[string]any
				_ = json.Unmarshal(payload, &request)
				active.pendingMu.Lock()
				waiter := active.pending[responseMID(request)]
				active.pendingMu.Unlock()
				response := map[string]any{"code": 200}
				if rejected {
					response["body"] = map[string]any{"reason": "send rejected"}
				}
				if waiter == nil {
					t.Fatal("send was not registered before socket write")
				}
				waiter <- response
				return nil
			}
			v := buyerMessage("default", "你好")
			if err := m.handleIncoming(context.Background(), a, "seller", v, write); err != nil {
				t.Fatal(err)
			}
			wantStatus := map[bool]string{false: "success", true: "failed"}[rejected]
			deadline := time.Now().Add(2 * time.Second)
			var status string
			for time.Now().Before(deadline) {
				_ = db.QueryRow(`SELECT json_extract(data,'$.send_status') FROM event_logs WHERE kind='auto_reply' ORDER BY id DESC LIMIT 1`).Scan(&status)
				if status == wantStatus {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if status != wantStatus {
				t.Fatalf("send status=%s want=%s", status, wantStatus)
			}
			if rejected {
				var once, receipts int
				_ = db.QueryRow(`SELECT count(*) FROM default_reply_records`).Scan(&once)
				_ = db.QueryRow(`SELECT count(*) FROM auto_reply_receipts`).Scan(&receipts)
				if once != 0 || receipts != 0 {
					t.Fatalf("rejected reply consumed once=%d receipts=%d", once, receipts)
				}
				if err := m.handleIncoming(context.Background(), a, "seller", v, func(_ int, _ []byte) error { writes++; return nil }); err != nil || writes != 2 {
					t.Fatalf("rejected reply could not be retried: writes=%d err=%v", writes, err)
				}
			}
		})
	}
}

func TestReplyPartialOrUnknownAcknowledgementKeepsReservation(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(map[bool]string{false: "partial rejection", true: "timeout"}[unknown], func(t *testing.T) {
			db, m, a := replyFixture(t)
			v := buyerMessage("partial", "不能用")
			claim, reason, err := m.claimReply(context.Background(), a, v, time.Now())
			if err != nil || reason != "" {
				t.Fatal(reason, err)
			}
			m.finishReplyClaim(a, claim, true)
			logID := m.logReplyDecision(context.Background(), a, v, replyDecision{}, "sent", "reply_sent", nil)
			active := &activeWriter{pending: map[string]chan map[string]any{}}
			first := &replySendReceipt{writer: active, mid: "first", result: make(chan map[string]any, 1)}
			second := &replySendReceipt{writer: active, mid: "second", result: make(chan map[string]any, 1)}
			first.result <- map[string]any{"code": 200}
			if !unknown {
				second.result <- map[string]any{"code": 403}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			m.watchReplySend(ctx, a, claim, logID, 0, 2, []*replySendReceipt{first, second})
			_, reason, err = m.claimReply(context.Background(), a, v, time.Now())
			if err != nil || reason != "duplicate_message" {
				t.Fatalf("partial/unknown acknowledgement released dedup: %q %v", reason, err)
			}
			var status string
			_ = db.QueryRow(`SELECT json_extract(data,'$.send_status') FROM event_logs WHERE id=?`, logID).Scan(&status)
			if status != map[bool]string{false: "failed", true: "timeout"}[unknown] {
				t.Fatalf("unexpected receipt status: %s", status)
			}
		})
	}
}
