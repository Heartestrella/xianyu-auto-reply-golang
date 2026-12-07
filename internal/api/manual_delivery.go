package api

import (
	"context"
	"encoding/json"
	"github.com/zhinianboke/xianyu-auto-go/internal/xianyu"
	"net/http"
	"strings"
)

func (s *Server) SetOrderDeliverer(deliver func(context.Context, xianyu.DeliveryRequest) xianyu.DeliveryResult) {
	s.deliverOrder = deliver
}
func (s *Server) executeOrderDelivery(ctx context.Context, request xianyu.DeliveryRequest) xianyu.DeliveryResult {
	if s.deliverOrder != nil {
		return s.deliverOrder(ctx, request)
	}
	manager := xianyu.NewManager(s.db, s.log, nil)
	manager.SetDeliveryDataDir(s.cfg.DataDir)
	manager.SetDeliveryTransport(s.chatSend, s.chatCreate, s.chatImage)
	manager.SetDeliveryMTOPCaller(s.callOrderMTOP)
	return manager.DeliverOrder(ctx, request)
}
func (s *Server) orderManualDelivery(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		OrderNo string `json:"order_no"`
	}
	if decode(r, &payload) != nil || strings.TrimSpace(payload.OrderNo) == "" {
		write(w, 200, response{Success: false, Message: "订单号不能为空"})
		return
	}
	order, message := s.loadActionableOrder(r, strings.TrimSpace(payload.OrderNo))
	if message != "" {
		write(w, 200, response{Success: false, Message: message})
		return
	}
	state := map[string]any{}
	_ = json.Unmarshal([]byte(order.Data), &state)
	if xianyu.HasDeliveryAttempt(state) {
		write(w, 200, response{Success: false, Message: "该订单已有发卡记录或发送结果待核对，本次未重复耗卡；请核对后使用无物流发货确认平台状态"})
		return
	}
	if s.online == nil || !s.online(order.AccountID) || s.chatSend == nil {
		write(w, 200, response{Success: false, Message: "账号IM未连接，请先启动账号"})
		return
	}
	result := s.executeOrderDelivery(r.Context(), xianyu.DeliveryRequest{OwnerID: order.OwnerID, AccountID: order.AccountID, OrderNo: order.OrderNo, Mode: "manual"})
	if !result.Success || result.Already {
		write(w, 200, response{Success: false, Message: firstNonemptyAPI(result.Error, "该订单已处理，本次未重复发送卡券")})
		return
	}
	ok(w, "发货成功", map[string]any{"order_no": order.OrderNo, "content": result.Content, "quantity_sent": result.Quantity, "platform_shipping_confirmed": result.Confirmed, "delivery_incomplete": result.Incomplete})
}
