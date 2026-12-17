package xianyu

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"

	"github.com/gorilla/websocket"
)

func (m *Manager) SetRatingService(service *RatingService) { m.ratings = service }

func (m *Manager) handleRatingRequest(ctx context.Context, a Account, incoming Incoming) {
	order := extractOrderID(incoming.Raw)
	if order == "" {
		m.log.Warn("rating request has no order ID", "account", a.AccountID)
		return
	}
	// The baseline deduplicates incoming messages before business dispatch.
	// Reuse the PR's receipt store, without applying chat-text cooldown to
	// separate orders whose rating reminders happen to contain identical text.
	identity := incoming.MessageID
	if identity == "" {
		identity = string(incoming.Raw)
	}
	claim := replyClaim{token: rand.Text(), keys: []replyReceipt{{key: "rating:" + receiptHash(order, identity), ttl: 30 * 24 * time.Hour}}}
	now := time.Now()
	result, err := m.db.ExecContext(ctx, `INSERT INTO auto_reply_receipts(owner_id,account_id,receipt_key,claim_token,expires_at) VALUES(?,?,?,?,?) ON CONFLICT(owner_id,account_id,receipt_key) DO UPDATE SET claim_token=excluded.claim_token,expires_at=excluded.expires_at WHERE auto_reply_receipts.expires_at<=?`, a.OwnerID, a.AccountID, claim.keys[0].key, claim.token, now.Add(5*time.Minute).UnixMilli(), now.UnixMilli())
	if err != nil {
		m.log.Error("claim rating request", "error", err)
		return
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return
	}
	completed := false
	defer func() { m.finishReplyClaim(a, claim, completed) }()
	rating := m.ratings.Automatic(ctx, a, order, incoming.ItemID, incoming.ChatID, false)
	completed = rating.Success
	if rating.Skipped {
		return
	}
	data, _ := json.Marshal(map[string]any{"order_no": order, "success": rating.Success, "error": rating.Error, "source": "rating_request"})
	_, _ = m.db.ExecContext(ctx, `INSERT INTO event_logs(owner_id,kind,account_id,level,message,data) VALUES(?,'rate',?,?,?,?)`, a.OwnerID, a.AccountID, map[bool]string{true: "INFO", false: "ERROR"}[rating.Success], map[bool]string{true: "评价成功", false: "评价失败"}[rating.Success], string(data))
}

// Baseline thanks messages wait for an explicit platform rejection. An absent
// receipt remains unknown/sent and is not retried blindly on the next event.
func (m *Manager) SendRatingText(ctx context.Context, account, chat, buyer, content string) (string, error) {
	m.mu.Lock()
	active := m.writers[account]
	m.mu.Unlock()
	if active == nil {
		return "", errors.New("账号IM未连接")
	}
	var cookie string
	if err := m.db.QueryRowContext(ctx, `SELECT cookie FROM xy_accounts WHERE account_id=?`, account).Scan(&cookie); err != nil {
		return "", err
	}
	uid := ParseCookies(cookie)["unb"]
	if uid == "" || chat == "" || buyer == "" || content == "" {
		return "", errors.New("评价后消息缺少账号或会话信息")
	}
	payload, mid := TextMessage(chat, buyer, uid, content)
	response := make(chan map[string]any, 1)
	active.pendingMu.Lock()
	if active.pending == nil {
		active.pending = map[string]chan map[string]any{}
	}
	active.pending[mid] = response
	active.pendingMu.Unlock()
	defer func() { active.pendingMu.Lock(); delete(active.pending, mid); active.pendingMu.Unlock() }()
	if err := active.send(websocket.TextMessage, payload); err != nil {
		return mid, err
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case result := <-response:
		if reason := replySendRejection(result); reason != "" {
			return mid, errors.New(reason)
		}
		return mid, nil
	case <-ctx.Done():
		return mid, ctx.Err()
	case <-timer.C:
		return mid, nil
	}
}
