package xianyu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type DeliveryRequest struct {
	OwnerID                          int64
	AccountID, OrderNo, Mode, ChatID string
}
type DeliveryResult struct {
	Success, Skipped, Confirmed, Incomplete, Already bool
	Content, Error                                   string
	Quantity                                         int
}
type deliveryOrder struct {
	ID, OwnerID                        int64
	AccountID, No, Item, Buyer, Status string
	Data                               map[string]any
}
type deliveryAccount struct {
	Account
	DisabledReason            string
	Excluded                  []string
	AutoClose, CardAfterClose bool
	Agree                     map[string]any
}

func (m *Manager) loadDeliveryAccount(ctx context.Context, owner int64, account string) (deliveryAccount, error) {
	var result deliveryAccount
	var excluded string
	err := m.db.QueryRowContext(ctx, `SELECT id,owner_id,account_id,cookie,COALESCE(proxy_type,'none'),COALESCE(proxy_host,''),proxy_port,proxy_user,proxy_pass,auto_confirm,confirm_before_send,send_before_confirm,only_send_card,delivery_disabled,COALESCE(delivery_disabled_reason,''),COALESCE(delivery_disabled_excluded_items,'[]'),auto_close_order,delivery_only_card_after_close FROM xy_accounts WHERE owner_id=? AND account_id=? AND status='active'`, owner, account).Scan(&result.ID, &result.OwnerID, &result.AccountID, &result.Cookie, &result.ProxyType, &result.ProxyHost, &result.ProxyPort, &result.ProxyUser, &result.ProxyPass, &result.AutoConfirm, &result.ConfirmBeforeSend, &result.SendBeforeConfirm, &result.OnlySendCard, &result.DeliveryDisabled, &result.DisabledReason, &excluded, &result.AutoClose, &result.CardAfterClose)
	if err != nil {
		return result, errors.New("账号不存在或未启用")
	}
	_ = json.Unmarshal([]byte(excluded), &result.Excluded)
	result.Agree = map[string]any{}
	var raw string
	err = m.db.QueryRowContext(ctx, `SELECT data FROM resource_records WHERE owner_id=? AND account_id=? AND kind='agree_deliver' AND enabled=1 ORDER BY id DESC LIMIT 1`, owner, account).Scan(&raw)
	if err == nil {
		if err := json.Unmarshal([]byte(raw), &result.Agree); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (m *Manager) loadDeliveryOrder(ctx context.Context, request DeliveryRequest) (deliveryOrder, error) {
	var order deliveryOrder
	var raw string
	err := m.db.QueryRowContext(ctx, `SELECT id,owner_id,COALESCE(account_id,''),order_no,COALESCE(item_id,''),COALESCE(buyer_id,''),status,data FROM xy_orders WHERE owner_id=? AND account_id=? AND order_no=?`, request.OwnerID, request.AccountID, request.OrderNo).Scan(&order.ID, &order.OwnerID, &order.AccountID, &order.No, &order.Item, &order.Buyer, &order.Status, &raw)
	order.Data = map[string]any{}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &order.Data)
	}
	return order, err
}

func (m *Manager) DeliverOrder(ctx context.Context, request DeliveryRequest) (result DeliveryResult) {
	value, _ := m.deliveryLocks.LoadOrStore(request.OrderNo, make(chan struct{}, 1))
	lock := value.(chan struct{})
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return DeliveryResult{Error: ctx.Err().Error()}
	}
	order, err := m.loadDeliveryOrder(ctx, request)
	if err != nil {
		return DeliveryResult{Error: "订单不存在或无权操作"}
	}
	defer func() {
		if result.Error != "" {
			m.recordDeliveryFailure(context.WithoutCancel(ctx), Account{OwnerID: order.OwnerID, AccountID: order.AccountID}, order.No, result.Error)
			if m.deliveryRecover != nil && deliverySessionExpired(result.Error) {
				go m.deliveryRecover(context.WithoutCancel(ctx), order.OwnerID, order.AccountID)
			}
		}
	}()
	waitingPickup := request.Mode == "pickup" && boolSetting(order.Data, "agree_deliver_waiting")
	if !waitingPickup && (HasDeliveryAttempt(order.Data) || boolSetting(order.Data, "agree_deliver_agreed")) {
		if err := deliveryAttemptError(order.Data); err != nil {
			return DeliveryResult{Already: true, Incomplete: true, Error: err.Error(), Content: stringSetting(order.Data, "delivery_content")}
		}
		return DeliveryResult{Success: true, Skipped: true, Already: true, Content: stringSetting(order.Data, "delivery_content")}
	}
	if isDeliveryTerminal(order.Status) {
		return DeliveryResult{Success: true, Skipped: true, Already: true}
	}
	account, err := m.loadDeliveryAccount(ctx, request.OwnerID, request.AccountID)
	if err != nil {
		return DeliveryResult{Error: err.Error()}
	}
	agree := boolSetting(account.Agree, "enabled") && stringSetting(account.Agree, "pickup_url") != ""
	if request.Mode != "manual" && request.Mode != "pickup" && !account.AutoConfirm && !account.OnlySendCard && !agree {
		return DeliveryResult{Skipped: true}
	}
	if order.Item == "" || order.Buyer == "" {
		return DeliveryResult{Error: "订单缺少商品或买家信息"}
	}
	if m.deliverySend == nil {
		m.mu.Lock()
		connected := m.writers[order.AccountID] != nil
		m.mu.Unlock()
		if !connected {
			return DeliveryResult{Error: "账号IM未连接"}
		}
	}
	if request.Mode == "pickup" && !agree {
		return DeliveryResult{Error: "未启用同意后发货，请联系卖家"}
	}
	var itemRaw string
	if err := m.db.QueryRowContext(ctx, `SELECT data FROM xy_catalog_items WHERE owner_id=? AND account_id=? AND item_id=?`, order.OwnerID, order.AccountID, order.Item).Scan(&itemRaw); err != nil {
		return DeliveryResult{Error: "商品不属于当前账号或尚未同步"}
	}
	item := map[string]any{}
	if err := json.Unmarshal([]byte(itemRaw), &item); err != nil {
		return DeliveryResult{Error: err.Error()}
	}
	if stringSetting(order.Data, "item_title") == "" {
		var title string
		_ = m.db.QueryRowContext(ctx, `SELECT COALESCE(title,'') FROM xy_catalog_items WHERE owner_id=? AND account_id=? AND item_id=?`, order.OwnerID, order.AccountID, order.Item).Scan(&title)
		order.Data["item_title"] = title
	}
	chat := request.ChatID
	if chat == "" {
		chat = stringSetting(order.Data, "chat_id", "chatId")
	}
	if !usableOrderChat(chat) {
		chat, err = EnsureOrderChat(ctx, m.db, order.OwnerID, order.AccountID, order.No, m.deliveryChat)
		if err != nil {
			return DeliveryResult{Error: err.Error()}
		}
	}
	if request.Mode == "scheduled" {
		eligible, terminal, reason := m.checkShipping(ctx, account.Account, order)
		if terminal != "" {
			_, err := m.db.ExecContext(ctx, `UPDATE xy_orders SET status=?,updated_at=CURRENT_TIMESTAMP WHERE id=?`, terminal, order.ID)
			if err != nil {
				return DeliveryResult{Error: err.Error()}
			}
			return DeliveryResult{Success: true, Skipped: true, Already: true}
		}
		if !eligible {
			return DeliveryResult{Error: reason}
		}
	}
	closed, reason, err := m.deliveryPrecheck(ctx, account, order, chat)
	if err != nil {
		return DeliveryResult{Error: err.Error()}
	}
	if reason != "" && !closed {
		return DeliveryResult{Skipped: true, Error: reason}
	}
	if closed {
		order.Status = "cancelled"
	}
	if agree && request.Mode != "pickup" && !closed {
		return m.sendPickupLink(ctx, account, order, chat)
	}
	if !closed && deliveryAmount(order.Data["amount"]) <= 0 {
		if err := m.refreshDeliveryDetail(ctx, account.Account, &order); err != nil {
			return DeliveryResult{Error: "发货前刷新订单详情失败: " + err.Error()}
		}
		if deliveryAmount(order.Data["amount"]) <= 0 {
			return DeliveryResult{Error: "订单金额为0，已停止发货"}
		}
	}
	raw, _ := json.Marshal(order.Data)
	cardID, typ, cardRaw, err := SelectDeliveryCard(ctx, m.db, order.OwnerID, order.AccountID, order.Item, string(raw))
	if err != nil {
		if strings.Contains(err.Error(), "多规格订单缺少") && !boolSetting(order.Data, "order_detail_fetched") {
			if err = m.refreshDeliveryDetail(ctx, account.Account, &order); err == nil {
				raw, _ = json.Marshal(order.Data)
				cardID, typ, cardRaw, err = SelectDeliveryCard(ctx, m.db, order.OwnerID, order.AccountID, order.Item, string(raw))
			}
		}
		if err != nil {
			return DeliveryResult{Error: err.Error()}
		}
	}
	card := map[string]any{}
	if err := json.Unmarshal([]byte(cardRaw), &card); err != nil {
		return DeliveryResult{Error: err.Error()}
	}
	if err := validateDeliveryCard(typ, card); err != nil {
		return DeliveryResult{Error: err.Error()}
	}
	if delay := deliveryNumber(card["delay_seconds"]); delay > 0 {
		if err := deliveryPause(ctx, time.Duration(delay)*time.Second); err != nil {
			return DeliveryResult{Error: err.Error()}
		}
	}
	account, err = m.loadDeliveryAccount(ctx, request.OwnerID, request.AccountID)
	if err != nil {
		return DeliveryResult{Error: err.Error()}
	}
	if !closed {
		newAgree := boolSetting(account.Agree, "enabled") && stringSetting(account.Agree, "pickup_url") != ""
		if newAgree && request.Mode != "pickup" {
			return m.sendPickupLink(ctx, account, order, chat)
		}
		if request.Mode != "manual" && request.Mode != "pickup" && !account.AutoConfirm && !account.OnlySendCard {
			return DeliveryResult{Skipped: true}
		}
		closedNow, blockedReason, checkErr := m.deliveryPrecheck(ctx, account, order, chat)
		if checkErr != nil {
			return DeliveryResult{Error: checkErr.Error()}
		}
		if blockedReason != "" {
			if !closedNow {
				return DeliveryResult{Skipped: true, Error: blockedReason}
			}
			closed, reason, order.Status = true, blockedReason, "cancelled"
		}
	}
	quantity := 1
	if (typ == "data" || typ == "api") && boolSetting(item, "multi_quantity_delivery") && !closed {
		quantity = deliveryNumber(order.Data["quantity"])
		if quantity < 1 {
			quantity = 1
		}
	}
	only := account.OnlySendCard || closed
	force := request.Mode == "pickup"
	if force {
		only = false
	}
	form := boolSetting(card, "use_no_logistics_form") && !only && !boolSetting(order.Data, "is_bargain")
	if form && typ == "image" {
		return DeliveryResult{Error: "无需邮寄表单不支持图片卡券"}
	}
	confirm := !only && (account.AutoConfirm || force)
	confirmFirst := confirm && (!account.SendBeforeConfirm || form || force)
	confirmed := false
	if confirmFirst && !form {
		already, err := m.confirmDeliveryOrder(ctx, account, order, "", force)
		if err != nil && (account.ConfirmBeforeSend || force) {
			return DeliveryResult{Error: err.Error()}
		}
		if err == nil {
			confirmed = true
		}
		if already {
			_, err := m.db.ExecContext(ctx, `UPDATE xy_orders SET status='shipped',updated_at=CURRENT_TIMESTAMP WHERE id=?`, order.ID)
			if err != nil {
				return DeliveryResult{Error: err.Error()}
			}
			return DeliveryResult{Success: true, Skipped: true, Already: true, Confirmed: true}
		}
		if err != nil {
			reason = err.Error()
		}
	}
	pieces, prepareErr := m.reserveDelivery(ctx, account, order, cardID, typ, cardRaw, quantity, confirmed, request.Mode)
	if len(pieces) == 0 {
		return DeliveryResult{Error: firstNonempty(errorText(prepareErr), "卡券内容为空")}
	}
	result.Quantity, result.Content = len(pieces), deliveryStoredContent(typ, card, pieces)
	if prepareErr != nil {
		reason = prepareErr.Error()
	}
	if form {
		already, err := m.confirmDeliveryOrder(ctx, account, order, result.Content, force)
		if err != nil {
			return DeliveryResult{Error: "卡券已取出，但表单发货未完成，请人工核对: " + err.Error(), Incomplete: true, Content: result.Content, Quantity: result.Quantity}
		}
		confirmed = true
		if already {
			reason = "平台已发货，请核对表单内容是否提交"
		}
	} else {
		for _, piece := range pieces {
			if typ == "image" {
				for _, imageURL := range deliveryImages(card) {
					imageURL, err = m.deliveryImageURL(ctx, account.Account, imageURL)
					if err != nil {
						break
					}
					if m.deliveryImage != nil {
						_, err = m.deliveryImage(ctx, order.AccountID, chat, order.Buyer, imageURL, 0, 0)
					} else {
						_, err = m.SendImage(ctx, order.AccountID, chat, order.Buyer, imageURL, 0, 0)
					}
					if err != nil {
						break
					}
				}
				if err == nil && piece != "" {
					_, err = m.deliveryText(ctx, order.AccountID, chat, order.Buyer, piece)
				}
			} else {
				for _, segment := range replySegments(piece) {
					_, err = m.deliveryText(ctx, order.AccountID, chat, order.Buyer, segment)
					if err != nil {
						break
					}
				}
			}
			if err != nil {
				break
			}
		}
		if err != nil {
			return DeliveryResult{Error: "卡券已取出，发送失败或结果待核对: " + err.Error(), Incomplete: true, Content: result.Content, Quantity: result.Quantity, Confirmed: confirmed}
		}
	}
	if err := m.markDeliveryCardSent(ctx, account.Account, order.No, deliveryCard{ID: cardID}); err != nil {
		return DeliveryResult{Error: "卡券已发送，保存发送状态失败: " + err.Error(), Content: result.Content, Quantity: result.Quantity, Confirmed: confirmed, Incomplete: true}
	}
	latest, loadErr := m.loadDeliveryAccount(ctx, order.OwnerID, order.AccountID)
	if loadErr != nil {
		reason = loadErr.Error()
	} else if !force && latest.OnlySendCard {
		only, confirm = true, false
	}
	if confirm && !confirmFirst && prepareErr == nil && loadErr == nil {
		_, err = m.confirmDeliveryOrder(ctx, account, order, "", force)
		if err != nil {
			reason = "卡券已发送，但确认发货失败: " + err.Error()
		} else {
			latest, loadErr := m.loadDeliveryAccount(ctx, order.OwnerID, order.AccountID)
			if loadErr != nil {
				reason = loadErr.Error()
			} else {
				confirmed = !latest.OnlySendCard && latest.AutoConfirm
			}
		}
	}
	if !confirmed && !only && reason == "" {
		reason = "卡券已发送，请手动确认平台发货"
	}
	status := order.Status
	if confirmed && !closed && !isDeliveryTerminal(status) {
		status = "shipped"
	}
	snapshot, _ := json.Marshal(map[string]any{"delivery_incomplete": reason != "", "delivery_configuration_changed": prepareErr != nil, "platform_shipping_confirmed": confirmed, "quantity_requested": quantity, "quantity_sent": len(pieces), "message": reason})
	_, err = m.db.ExecContext(ctx, `UPDATE xy_orders SET status=?,data=json_set(data,'$.auto_delivered',json(?),'$.card_only_delivered',json(?),'$.agree_deliver_agreed',json(?),'$.agree_deliver_waiting',json('false'),'$.delivery_result',json(?),'$.delivery_fail_reason',?),updated_at=CURRENT_TIMESTAMP WHERE id=?`, status, fmt.Sprint(reason == ""), fmt.Sprint(!confirmed || closed), fmt.Sprint(request.Mode == "pickup"), string(snapshot), reason, order.ID)
	if err != nil {
		return DeliveryResult{Error: err.Error(), Content: result.Content, Quantity: result.Quantity, Confirmed: confirmed, Incomplete: true}
	}
	result.Success, result.Confirmed, result.Incomplete, result.Error = reason == "", confirmed, reason != "", reason
	return result
}

func isDeliveryTerminal(status string) bool {
	switch strings.ToLower(status) {
	case "shipped", "completed", "cancelled", "closed", "refunded", "refunding":
		return true
	}
	return false
}
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
func deliverySessionExpired(message string) bool {
	for _, word := range []string{"SESSION_EXPIRED", "TOKEN_EMPTY", "令牌为空", "已掉线", "请重新登录"} {
		if strings.Contains(message, word) {
			return true
		}
	}
	return false
}
func deliveryPause(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
