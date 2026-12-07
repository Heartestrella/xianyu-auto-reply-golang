package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/zhinianboke/xianyu-auto-go/internal/xianyu"
)

type pickupOrder struct {
	ID, OwnerID                                       int64
	OrderNo, AccountID, ItemID, BuyerID, Status, Data string
}

func (s *Server) loadPickupOrder(r *http.Request, orderNo, orderID string) (pickupOrder, string) {
	orderNo = strings.TrimSpace(orderNo)
	id, e := strconv.ParseInt(strings.TrimSpace(orderID), 10, 64)
	if e != nil || id <= 0 || orderNo == "" {
		return pickupOrder{}, "链接无效，缺少订单参数"
	}
	var o pickupOrder
	e = s.db.QueryRowContext(r.Context(), `SELECT id,owner_id,order_no,COALESCE(account_id,''),COALESCE(item_id,''),COALESCE(buyer_id,''),COALESCE(status,''),data FROM xy_orders WHERE id=?`, id).Scan(&o.ID, &o.OwnerID, &o.OrderNo, &o.AccountID, &o.ItemID, &o.BuyerID, &o.Status, &o.Data)
	if e == sql.ErrNoRows {
		return o, "订单不存在"
	}
	if e != nil {
		return o, "系统繁忙，请稍后再试"
	}
	if strings.TrimSpace(o.OrderNo) != orderNo {
		return o, "订单号与订单id不匹配"
	}
	return o, ""
}

func pickupData(o pickupOrder) map[string]any {
	m := map[string]any{}
	_ = json.Unmarshal([]byte(o.Data), &m)
	agreed := truthy(m["agree_deliver_agreed"])
	title := firstText(m["item_title"], m["title"])
	content := any(nil)
	if agreed {
		content = m["delivery_content"]
	}
	return map[string]any{"order_no": o.OrderNo, "amount": m["amount"], "quantity": m["quantity"], "spec_name": m["spec_name"], "spec_value": m["spec_value"], "item_id": nilIfEmpty(o.ItemID), "item_title": nilIfEmpty(title), "item_url": map[bool]any{true: "https://www.goofish.com/item?id=" + o.ItemID, false: nil}[o.ItemID != ""], "already_agreed": agreed, "content": content}
}

func (s *Server) agreePickupOrder(w http.ResponseWriter, r *http.Request) {
	o, msg := s.loadPickupOrder(r, r.URL.Query().Get("orderNo"), r.URL.Query().Get("orderId"))
	if msg != "" {
		write(w, 200, response{Success: false, Message: msg})
		return
	}
	data := pickupData(o)
	if data["item_title"] == nil && o.ItemID != "" {
		var title string
		_ = s.db.QueryRowContext(r.Context(), `SELECT COALESCE(title,'') FROM xy_catalog_items WHERE owner_id=? AND item_id=? LIMIT 1`, o.OwnerID, o.ItemID).Scan(&title)
		data["item_title"] = nilIfEmpty(title)
	}
	ok(w, "查询成功", data)
}

func (s *Server) agreePickupAgree(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		OrderNo string `json:"order_no"`
		OrderID string `json:"order_id"`
	}
	if decode(r, &payload) != nil {
		write(w, 200, response{Success: false, Message: "链接无效，缺少订单参数"})
		return
	}
	order, message := s.loadPickupOrder(r, payload.OrderNo, payload.OrderID)
	if message != "" {
		write(w, 200, response{Success: false, Message: message})
		return
	}
	result := s.executeOrderDelivery(r.Context(), xianyu.DeliveryRequest{OwnerID: order.OwnerID, AccountID: order.AccountID, OrderNo: order.OrderNo, Mode: "pickup"})
	if !result.Success {
		write(w, 200, response{Success: false, Message: firstNonemptyAPI(result.Error, "发货未完成，请联系卖家")})
		return
	}
	ok(w, "发货成功", map[string]any{"order_no": order.OrderNo, "content": result.Content, "already_agreed": result.Already, "quantity_sent": result.Quantity})
}
