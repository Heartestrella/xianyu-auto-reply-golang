package xianyu

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type replySendReceipt struct {
	writer *activeWriter
	mid    string
	result chan map[string]any
}

func (r *replySendReceipt) close() {
	r.writer.pendingMu.Lock()
	delete(r.writer.pending, r.mid)
	r.writer.pendingMu.Unlock()
}

func (m *Manager) trackReplySend(account string, payload []byte) *replySendReceipt {
	var request map[string]any
	if json.Unmarshal(payload, &request) != nil {
		return nil
	}
	mid := responseMID(request)
	if mid == "" {
		return nil
	}
	m.mu.Lock()
	active := m.writers[account]
	m.mu.Unlock()
	if active == nil {
		return nil
	}
	r := &replySendReceipt{writer: active, mid: mid, result: make(chan map[string]any, 1)}
	active.pendingMu.Lock()
	if active.pending == nil {
		active.pending = map[string]chan map[string]any{}
	}
	active.pending[mid] = r.result
	active.pendingMu.Unlock()
	return r
}

// Follow original upstream's transport + business-error interpretation: a
// transport 200 alone does not mean success when body.reason rejects the send.
func replySendRejection(response map[string]any) string {
	code := text(response["code"])
	details, ok := response["body"].([]any)
	if !ok {
		details = []any{response["body"]}
	}
	for _, detail := range details {
		body := object(detail)
		businessCode := strings.ToUpper(strings.TrimSpace(text(body["code"])))
		failed := strings.HasPrefix(businessCode, "FAIL_") || strings.HasPrefix(businessCode, "ERROR_") || (len(businessCode) == 3 && (businessCode[0] == '4' || businessCode[0] == '5') && businessCode[1] >= '0' && businessCode[1] <= '9' && businessCode[2] >= '0' && businessCode[2] <= '9')
		if reason := text(body["reason"]); reason != "" || failed {
			if reason == "" {
				reason = "闲鱼发送回执返回状态码 " + businessCode
			}
			return strings.TrimSpace(reason + " " + text(body["moreInfo"]))
		}
	}
	if code != "" && code != "200" {
		return fmt.Sprintf("闲鱼发送回执返回状态码 %s", code)
	}
	return ""
}

func (m *Manager) watchReplySend(parent context.Context, a Account, claim replyClaim, logID, onceRecordID int64, parts int, pending []*replySendReceipt) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	defer func() {
		for _, receipt := range pending {
			receipt.close()
		}
	}()
	rejected, confirmed := 0, 0
	var failure string
	for _, receipt := range pending {
		select {
		case response := <-receipt.result:
			if reason := replySendRejection(response); reason != "" {
				rejected++
				failure = reason
			} else if text(response["code"]) == "200" {
				confirmed++
			}
		case <-ctx.Done():
		}
	}
	status, level, reason := "timeout", "WARN", "send_failed"
	if confirmed == parts {
		status, level, reason = "success", "INFO", "reply_sent"
	} else if rejected > 0 {
		status, level = "failed", "ERROR"
	} else {
		failure = "等待闲鱼发送回执超时，送达状态未知"
	}
	// Release dedup/once state only if EVERY part was explicitly rejected.
	// Timeouts and mixed/partial results must not resend an accepted prefix.
	if rejected == parts {
		m.releaseRejectedReply(a, claim, onceRecordID)
	}
	_, err := m.db.Exec(`UPDATE event_logs SET level=?,data=json_set(data,'$.send_status',?,'$.decision_reason',?,'$.error_message',?,'$.confirmed_parts',?,'$.rejected_parts',?) WHERE id=? AND owner_id=? AND account_id=? AND kind='auto_reply'`, level, status, reason, failure, confirmed, rejected, logID, a.OwnerID, a.AccountID)
	if err != nil {
		m.log.Error("save auto reply send acknowledgement", "account", a.AccountID, "error", err)
	}
}

func (m *Manager) releaseRejectedReply(a Account, claim replyClaim, onceRecordID int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		m.log.Error("release rejected auto reply", "error", err)
		return
	}
	defer tx.Rollback()
	for _, key := range claim.keys {
		if _, err = tx.ExecContext(ctx, `DELETE FROM auto_reply_receipts WHERE owner_id=? AND account_id=? AND receipt_key=? AND claim_token=?`, a.OwnerID, a.AccountID, key.key, claim.token); err != nil {
			m.log.Error("release rejected auto reply", "error", err)
			return
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM default_reply_records WHERE id=? AND owner_id=? AND account_id=?`, onceRecordID, a.OwnerID, a.AccountID); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		m.log.Error("release rejected auto reply", "error", err)
	}
}
