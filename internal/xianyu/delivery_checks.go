package xianyu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

func (m *Manager) deliveryCall(ctx context.Context, options MTOPOptions) MTOPResult {
	if m.deliveryMTOPCall != nil {
		return m.deliveryMTOPCall(ctx, options)
	}
	return MTOPCall(ctx, options)
}

func (m *Manager) saveDeliveryCookie(ctx context.Context, account Account, cookie string) {
	if cookie != "" && cookie != account.Cookie {
		_, _ = m.db.ExecContext(ctx, `UPDATE xy_accounts SET cookie=?,last_refresh_at=CURRENT_TIMESTAMP,updated_at=CURRENT_TIMESTAMP WHERE owner_id=? AND account_id=? AND cookie=?`, cookie, account.OwnerID, account.AccountID, account.Cookie)
	}
}

func (m *Manager) confirmDeliveryOrder(ctx context.Context, account deliveryAccount, order deliveryOrder, content string, force bool) (bool, error) {
	current, err := m.loadDeliveryAccount(ctx, account.OwnerID, account.AccountID)
	if err != nil {
		return false, err
	}
	if !force && current.OnlySendCard {
		return false, errors.New("只发卡券已开启，已跳过平台确认发货")
	}
	if !force && boolSetting(current.Agree, "enabled") && stringSetting(current.Agree, "pickup_url") != "" {
		return false, errors.New("同意后发货已开启，已跳过平台确认发货")
	}
	if !force && !current.AutoConfirm {
		return false, errors.New("自动确认发货已关闭")
	}
	api := "mtop.taobao.idle.logistic.consign.dummy"
	payload := map[string]any{"orderId": order.No, "tradeText": content, "picList": []any{}, "newUnconsign": true}
	if boolSetting(order.Data, "is_bargain") {
		api = "mtop.idle.groupon.activity.seller.freeshipping"
		payload = map[string]any{"bizOrderId": order.No, "itemId": json.Number(order.Item), "buyerId": json.Number(order.Buyer)}
	}
	response := m.deliveryCall(ctx, MTOPOptions{API: api, Version: "1.0", Cookie: current.Cookie, Proxy: proxyURLString(current.Account), Data: payload})
	m.saveDeliveryCookie(ctx, current.Account, response.Cookie)
	already := strings.Contains(response.Error, "ORDER_ALREADY_DELIVERY") || strings.Contains(response.Error, "已发货成功")
	if !response.Success && !already {
		return false, errors.New(firstNonempty(response.Error, "确认发货失败"))
	}
	if _, err := m.db.ExecContext(ctx, `UPDATE xy_orders SET status=CASE WHEN status IN ('completed','cancelled','closed','refunded','refunding') THEN status ELSE 'shipped' END,data=json_set(data,'$.delivery_result.platform_shipping_confirmed',json('true')),updated_at=CURRENT_TIMESTAMP WHERE id=?`, order.ID); err != nil {
		return already, fmt.Errorf("平台已确认发货，但本地状态保存失败: %w", err)
	}
	return already, nil
}

func ShippingEligibility(response map[string]any) (bool, string, string) {
	data := object(response["data"])
	components, _ := data["components"].([]any)
	for _, raw := range components {
		component := object(raw)
		if stringSetting(component, "render") != "orderStatusVO" {
			continue
		}
		nodes, _ := object(component["data"])["orderStatusNodeList"].([]any)
		status := map[string]bool{}
		for _, raw := range nodes {
			node := object(raw)
			status[stringSetting(node, "title")] = boolSetting(node, "completed")
		}
		for _, key := range []string{"交易关闭", "已关闭", "已取消", "退款成功", "已退款"} {
			if status[key] {
				return false, "cancelled", "订单已关闭或退款"
			}
		}
		if status["已发货"] || status["交易成功"] {
			return false, "shipped", "订单已发货或交易成功"
		}
		if !status["已付款"] {
			return false, "", "订单未付款"
		}
		if pending, exists := status["待刀成"]; exists && !pending {
			return false, "", "小刀订单等待刀成"
		}
		_, pendingShip := status["待发货"]
		_, bargain := status["已刀成"]
		if (pendingShip || bargain) && !status["待收货"] && !status["待发货"] {
			return true, "", ""
		}
		return false, "", "订单状态不满足发货条件"
	}
	return false, "", "无法获取订单状态"
}

func (m *Manager) checkShipping(ctx context.Context, account Account, order deliveryOrder) (bool, string, string) {
	response := m.deliveryCall(ctx, MTOPOptions{API: "mtop.idle.web.trade.order.detail", Version: "1.0", Cookie: account.Cookie, Proxy: proxyURLString(account), Data: map[string]any{"tid": order.No}, ExtraParams: map[string]string{"spm_cnt": "a21ybx.order-detail.0.0"}})
	m.saveDeliveryCookie(ctx, account, response.Cookie)
	if !response.Success {
		return false, "", firstNonempty(response.Error, "无法获取订单状态")
	}
	return ShippingEligibility(response.Response)
}

func (m *Manager) refreshDeliveryDetail(ctx context.Context, account Account, order *deliveryOrder) error {
	response := m.deliveryCall(ctx, MTOPOptions{API: "mtop.idle.web.trade.order.detail", Version: "1.0", Cookie: account.Cookie, Proxy: proxyURLString(account), Data: map[string]any{"tid": order.No}})
	m.saveDeliveryCookie(ctx, account, response.Cookie)
	if !response.Success {
		return errors.New(firstNonempty(response.Error, "订单详情获取失败"))
	}
	patch, err := parseOrderSpec(response.Response, order.Item, order.Buyer)
	if err != nil {
		return err
	}
	components, _ := object(response.Response["data"])["components"].([]any)
	for _, raw := range components {
		component := object(raw)
		if stringSetting(component, "render") != "orderInfoVO" {
			continue
		}
		item := object(object(component["data"])["itemInfo"])
		if amount, exists := item["price"]; exists {
			patch["amount"] = amount
		}
		if quantity := deliveryNumber(item["buyAmount"]); quantity > 0 {
			patch["quantity"] = quantity
		}
	}
	encoded, _ := json.Marshal(patch)
	if _, err = m.db.ExecContext(ctx, `UPDATE xy_orders SET data=json_patch(data,?),updated_at=CURRENT_TIMESTAMP WHERE id=?`, string(encoded), order.ID); err != nil {
		return err
	}
	for key, value := range patch {
		order.Data[key] = value
	}
	return nil
}

func containsDeliveryItem(values any, item string) bool {
	if raw, ok := values.(string); ok {
		if raw == item {
			return true
		}
		var decoded any
		if json.Unmarshal([]byte(raw), &decoded) == nil {
			return containsDeliveryItem(decoded, item)
		}
	}
	switch list := values.(type) {
	case []string:
		for _, value := range list {
			if value == item {
				return true
			}
		}
	case []any:
		for _, value := range list {
			if fmt.Sprint(value) == item {
				return true
			}
		}
	}
	return false
}

func (m *Manager) deliveryPrecheck(ctx context.Context, account deliveryAccount, order deliveryOrder, chat string) (bool, string, error) {
	var rule map[string]any
	if account.DeliveryDisabled && !containsDeliveryItem(account.Excluded, order.Item) {
		rule = map[string]any{"block_reason": firstNonempty(account.DisabledReason, "账号已禁止发货"), "auto_close_order": account.AutoClose, "only_card_after_close": account.CardAfterClose}
	}
	rows, err := m.db.QueryContext(ctx, `SELECT data FROM resource_records WHERE owner_id=? AND account_id=? AND kind='delivery_block_rule' AND enabled=1 ORDER BY id`, account.OwnerID, account.AccountID)
	if err != nil {
		return false, "", err
	}
	var rules []map[string]any
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			break
		}
		data := map[string]any{}
		if err = json.Unmarshal([]byte(raw), &data); err != nil {
			break
		}
		if boolSetting(data, "enabled") {
			rules = append(rules, data)
		}
	}
	rowErr := rows.Err()
	rows.Close()
	if err != nil {
		return false, "", err
	}
	if rowErr != nil {
		return false, "", rowErr
	}
	sort.SliceStable(rules, func(left, right int) bool {
		return deliveryNumber(rules[left]["priority"]) < deliveryNumber(rules[right]["priority"])
	})
	for _, candidate := range rules {
		if rule != nil {
			break
		}
		if containsDeliveryItem(candidate["excluded_item_ids"], order.Item) {
			continue
		}
		hit, err := m.deliveryRuleHit(ctx, account.Account, order, candidate)
		if err != nil {
			m.log.Warn("delivery rule check failed", "rule", stringSetting(candidate, "rule_code"), "error", err)
			continue
		}
		if hit {
			rule = candidate
		}
	}
	if rule == nil {
		return false, "", nil
	}
	reason := firstNonempty(stringSetting(rule, "block_reason"), "命中禁止发货规则: "+stringSetting(rule, "rule_code"))
	if message := stringSetting(rule, "block_reason"); message != "" {
		_, _ = m.deliveryText(ctx, account.AccountID, chat, order.Buyer, message)
	}
	if !boolSetting(rule, "auto_close_order") {
		return false, reason, nil
	}
	response := m.deliveryCall(ctx, MTOPOptions{API: "mtop.taobao.idle.trade.merchant.close.by.seller", Version: "2.0", Cookie: account.Cookie, Proxy: proxyURLString(account.Account), Origin: "https://seller.goofish.com", Referer: "https://seller.goofish.com/?site=COMMONPRO", Data: map[string]any{"tid": order.No, "bizOrderId": order.No, "closeReason": "其他原因"}})
	m.saveDeliveryCookie(ctx, account.Account, response.Cookie)
	if !response.Success {
		return false, reason, nil
	}
	if _, err := m.db.ExecContext(ctx, `UPDATE xy_orders SET status='cancelled',data=json_set(data,'$.delivery_fail_reason',?),updated_at=CURRENT_TIMESTAMP WHERE id=?`, reason, order.ID); err != nil {
		return false, "", err
	}
	return boolSetting(rule, "only_card_after_close"), reason, nil
}

func (m *Manager) deliveryRuleHit(ctx context.Context, account Account, order deliveryOrder, rule map[string]any) (bool, error) {
	config, _ := rule["config"].(map[string]any)
	code := stringSetting(rule, "rule_code")
	if code == "personal_blacklist" {
		var count int
		err := m.db.QueryRowContext(ctx, `SELECT count(*) FROM resource_records WHERE owner_id=? AND kind='personal_blacklist' AND enabled=1 AND (COALESCE(account_id,'')='' OR account_id=?) AND json_extract(data,'$.buyer_id')=? AND (COALESCE(json_extract(data,'$.item_id'),'')='' OR json_extract(data,'$.item_id')=?)`, account.OwnerID, account.AccountID, order.Buyer, order.Item).Scan(&count)
		return count > 0, err
	}
	if code == "buyer_credit_zero" {
		response := m.deliveryCall(ctx, MTOPOptions{API: "mtop.idle.web.trade.rate.list", Version: "1.0", Cookie: account.Cookie, Proxy: proxyURLString(account), Data: map[string]any{"rateType": 0, "ratedUid": order.Buyer, "raterType": 0, "rowsPerPage": 20, "pageNumber": 1, "foldFlag": 0, "fishAdCode": "330110", "extraTag": ""}})
		m.saveDeliveryCookie(ctx, account, response.Cookie)
		if !response.Success {
			return false, errors.New(response.Error)
		}
		value, exists := object(response.Response["data"])["totalCount"]
		if !exists {
			return false, errors.New("买家评价数无法确认")
		}
		return deliveryNumber(value) <= deliveryNumber(config["threshold"]), nil
	}
	query := `SELECT count(*) FROM xy_orders WHERE owner_id=? AND buyer_id=? AND order_no<>?`
	args := []any{account.OwnerID, order.Buyer, order.No}
	if code != "buyer_has_order_global" {
		query += " AND account_id=?"
		args = append(args, account.AccountID)
	}
	if boolSetting(config, "same_item_only") {
		query += " AND item_id=?"
		args = append(args, order.Item)
	}
	minimum := 1
	if code == "buyer_unconfirmed" {
		query += " AND status='shipped'"
		minimum = deliveryNumber(config["min_count"])
		if minimum < 1 {
			minimum = 1
		}
	} else if code != "buyer_has_order" && code != "buyer_has_order_global" {
		return false, fmt.Errorf("未知禁止发货规则: %s", code)
	}
	var count int
	err := m.db.QueryRowContext(ctx, query, args...).Scan(&count)
	return count >= minimum, err
}

func (m *Manager) sendPickupLink(ctx context.Context, account deliveryAccount, order deliveryOrder, chat string) DeliveryResult {
	target, err := url.Parse(stringSetting(account.Agree, "pickup_url"))
	if err != nil || target.Host == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return DeliveryResult{Error: "提货URL无效"}
	}
	query := target.Query()
	query.Set("orderNo", order.No)
	query.Set("orderId", strconv.FormatInt(order.ID, 10))
	target.RawQuery = query.Encode()
	message := target.String()
	if notice := stringSetting(account.Agree, "notify_message"); notice != "" {
		message = notice + "\n" + message
	}
	for _, segment := range replySegments(message) {
		if _, err := m.deliveryText(ctx, order.AccountID, chat, order.Buyer, segment); err != nil {
			return DeliveryResult{Error: err.Error()}
		}
	}
	_, err = m.db.ExecContext(ctx, `UPDATE xy_orders SET data=json_set(data,'$.agree_deliver_waiting',json('true'),'$.card_only_delivered',json('true'),'$.delivery_content',?),updated_at=CURRENT_TIMESTAMP WHERE id=?`, message, order.ID)
	if err != nil {
		return DeliveryResult{Error: err.Error()}
	}
	return DeliveryResult{Success: true, Content: message}
}
