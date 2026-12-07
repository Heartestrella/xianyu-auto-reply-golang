package xianyu

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

func incomingMessageID(one, metadata map[string]any) string {
	for _, key := range []string{"bizTag", "extJson"} {
		if id := strings.TrimSpace(text(object(metadata[key])["messageId"])); id != "" && id != "0" && id != "-1" {
			return id
		}
	}
	return strings.TrimSpace(text(one["3"]))
}

func isMessageContent(c map[string]any) bool {
	for _, key := range []string{"contentType", "text", "image", "picUrl", "audio", "dxCard"} {
		if c[key] != nil {
			return true
		}
	}
	return false
}

// Match platform notices without treating every bracketed message, or a buyer
// asking about shipping/refunds, as a system message. Business events are still
// persisted and handled by the order pipeline before this chat-only filter.
func isAutoReplySystemNotice(v Incoming) bool {
	if v.System || v.Type == "card" {
		return true
	}
	switch trimGoofish(v.SenderID) {
	case "2223046249624", "2222880673631": // Original upstream official/system users.
		return true
	}
	switch strings.TrimSpace(v.SenderName) {
	case "交易消息", "系统消息", "闲鱼消息", "工作台通知":
		return true
	}
	message := strings.TrimSpace(v.Text)
	for _, notice := range []string{
		"[我已拍下，待付款]", "[你关闭了订单，钱款已原路退返]",
		"[不想宝贝被砍价?设置不砍价回复  ]", "[你已确认收货，交易成功]",
		"[买家确认收货，交易成功]", "[你已发货]", "[注意！小心假客服骗钱！]",
		"[我完成了评价]", "[退款成功，钱款已原路退返]", "[买家申请退款]",
		"[卖家同意退款]", "[我发起了退款申请]", "[卡片消息]",
		"[请勿引导买家脱离优推抵扣商品进行交易]",
		"[我已付款，等待你发货]", "[已付款，待发货]", "[记得及时发货]",
		"[我已付款，请添加自提信息]",
	} {
		if strings.Contains(message, notice) {
			return true
		}
	}
	// Unbracketed variants are exact matches: e.g. "已发货为什么查不到"
	// is a real buyer question and must remain eligible for a reply.
	switch message {
	case "AI正在帮你回复消息，不错过每笔订单", "发来一条消息", "发来一条新消息",
		"卖家人不错？送Ta闲鱼小红花", "你人真不错，送你闲鱼小红花",
		"买家已确认收货，交易成功", "已发货", "订单已签收", "有蚂蚁森林能量可领",
		"「我将「退货退款」修改为「退款」」", "我完成了评价",
		"温馨提醒：商品信息近期有过变更", "查看商品详情",
		"我已付款，等待你发货", "我已付款，请添加自提信息",
		"快给ta一个评价吧~", "快给ta一个评价吧～":
		return true
	}
	return false
}

type replyReceipt struct {
	key string
	ttl time.Duration
}

type replyClaim struct {
	token string
	keys  []replyReceipt
}

func receiptHash(parts ...string) string {
	value, _ := json.Marshal(parts)
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

// Persist ID receipts across reconnects and application restarts. In addition,
// honor upstream's configurable chat+text cooldown (0 disables text cooldown,
// never ID deduplication). Pending claims prevent concurrent duplicate sends.
func (m *Manager) claimReply(ctx context.Context, a Account, v Incoming, now time.Time) (replyClaim, string, error) {
	claim := replyClaim{token: rand.Text()}
	var cooldown int64 = 3600
	if err := m.db.QueryRowContext(ctx, `SELECT COALESCE(message_expire_time,3600) FROM xy_accounts WHERE owner_id=? AND account_id=?`, a.OwnerID, a.AccountID).Scan(&cooldown); err != nil {
		// Tests and imported accounts can lack an account row; use the default.
		cooldown = 3600
	}
	identity := v.MessageID
	if identity == "" && !v.SentAt.IsZero() {
		identity = receiptHash(v.SentAt.Format(time.RFC3339Nano), v.Text)
	}
	if identity == "" && len(v.Raw) > 0 {
		identity = receiptHash(string(v.Raw))
	}
	if identity != "" {
		claim.keys = append(claim.keys, replyReceipt{"id:" + receiptHash(v.ChatID, v.SenderID, identity), 30 * 24 * time.Hour})
	}
	if cooldown > 0 {
		claim.keys = append(claim.keys, replyReceipt{"text:" + receiptHash(v.ChatID, v.SenderID, v.Text), time.Duration(cooldown) * time.Second})
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return claim, "", err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM auto_reply_receipts WHERE expires_at<=?`, now.UnixMilli()); err != nil {
		return claim, "", err
	}
	for _, key := range claim.keys {
		result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO auto_reply_receipts(owner_id,account_id,receipt_key,claim_token,expires_at) VALUES(?,?,?,?,?)`, a.OwnerID, a.AccountID, key.key, claim.token, now.Add(5*time.Minute).UnixMilli())
		if err != nil {
			return claim, "", err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return claim, "", err
		}
		if inserted == 0 {
			return replyClaim{}, "duplicate_message", nil
		}
	}
	return claim, "", tx.Commit()
}

func (m *Manager) finishReplyClaim(a Account, claim replyClaim, sent bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, key := range claim.keys {
		var err error
		if sent {
			_, err = m.db.ExecContext(ctx, `UPDATE auto_reply_receipts SET expires_at=? WHERE owner_id=? AND account_id=? AND receipt_key=? AND claim_token=?`, time.Now().Add(key.ttl).UnixMilli(), a.OwnerID, a.AccountID, key.key, claim.token)
		} else {
			_, err = m.db.ExecContext(ctx, `DELETE FROM auto_reply_receipts WHERE owner_id=? AND account_id=? AND receipt_key=? AND claim_token=?`, a.OwnerID, a.AccountID, key.key, claim.token)
		}
		if err != nil {
			m.log.Error("save auto reply receipt", "account", a.AccountID, "error", err)
		}
	}
}

func (m *Manager) logReplyDecision(ctx context.Context, a Account, v Incoming, reply replyDecision, status, reason string, failure error) int64 {
	data := map[string]any{
		"status": status, "process_status": status, "decision_reason": reason,
		"send_status": "skipped", "send_user_id": v.SenderID, "send_user_name": v.SenderName,
		"send_message": v.Text, "chat_id": v.ChatID, "item_id": v.ItemID, "message_id": v.MessageID,
		"reply_content": reply.Text, "image_url": reply.ImageURL, "external_contact": len(reply.RawPayload) > 0,
		"default_reply_item_id": reply.RecordItemID, "reply_once": reply.RecordOnce,
		"matched_rule_type": reply.RuleType,
	}
	level := "INFO"
	if status == "sent" {
		// A successful socket write is not a platform delivery acknowledgement.
		data["send_status"] = "unknown"
	} else if failure != nil {
		level = "ERROR"
		data["send_status"] = "failed"
		data["error_message"] = failure.Error()
	}
	payload, _ := json.Marshal(data)
	result, err := m.db.ExecContext(ctx, `INSERT INTO event_logs(owner_id,kind,account_id,level,message,data) VALUES(?,'auto_reply',?,?,?,?)`, a.OwnerID, a.AccountID, level, reply.Text, string(payload))
	if err != nil {
		return 0
	}
	id, _ := result.LastInsertId()
	return id
}
