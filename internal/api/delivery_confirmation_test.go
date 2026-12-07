package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinianboke/xianyu-auto-go/internal/database"
	"github.com/zhinianboke/xianyu-auto-go/internal/xianyu"
)

func TestPlatformConfirmationDoesNotResendCards(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sent, already bool
	}{
		{"sent", true, false}, {"already confirmed", true, true}, {"uncertain send", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := database.Open(filepath.Join(t.TempDir(), "confirmation.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			raw, _ := json.Marshal(map[string]any{"delivery_content": "first", "card_only_delivered": true, "delivery_card_sent": tc.sent, "delivery_send_in_progress": !tc.sent, "delivery_result": map[string]any{"delivery_incomplete": true, "platform_shipping_confirmed": false}})
			_, err = db.Exec(`INSERT INTO xy_accounts(owner_id,account_id,cookie) VALUES(1,'a','unb=123');
			 INSERT INTO xy_orders(owner_id,account_id,order_no,item_id,buyer_id,status,data) VALUES(1,'a','order','item','buyer','pending_ship',?);
			 INSERT INTO cards(id,user_id,name,type,data) VALUES(1,1,'stock','data','{"data_content":"second"}')`, string(raw))
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			s := &Server{db: db}
			s.orderMTOPCall = func(_ context.Context, o xianyu.MTOPOptions) xianyu.MTOPResult {
				calls++
				if o.API != "mtop.taobao.idle.logistic.consign.dummy" || o.Data["orderId"] != "order" {
					t.Fatal("wrong shipment request")
				}
				if tc.already {
					return xianyu.MTOPResult{Error: "ORDER_ALREADY_DELIVERY"}
				}
				return xianyu.MTOPResult{Success: true}
			}
			s.chatSend = func(context.Context, string, string, string, string) (string, error) {
				t.Fatal("confirmation resent a card")
				return "", nil
			}
			r := httptest.NewRequest("POST", "/", strings.NewReader(`{"order_no":"order"}`))
			r = r.WithContext(context.WithValue(r.Context(), userKey{}, User{ID: 1, Role: "MEMBER"}))
			w := httptest.NewRecorder()
			s.orderNoLogisticsDelivery(w, r)
			if calls != 1 || !strings.Contains(w.Body.String(), `"success":true`) {
				t.Fatal("confirmation failed", calls, w.Body.String())
			}
			var status, stored, stock string
			if err = db.QueryRow(`SELECT status,data FROM xy_orders WHERE order_no='order'`).Scan(&status, &stored); err != nil {
				t.Fatal(err)
			}
			state := map[string]any{}
			if err = json.Unmarshal([]byte(stored), &state); err != nil {
				t.Fatal(err)
			}
			result := state["delivery_result"].(map[string]any)
			if status != "shipped" || state["delivery_content"] != "first" || result["delivery_incomplete"] != !tc.sent {
				t.Fatal("incorrect final state", state)
			}
			if tc.sent && (state["auto_delivered"] != true || state["card_only_delivered"] != false || result["platform_shipping_confirmed"] != true) {
				t.Fatal("known sent card was not finalized", state)
			}
			if err = db.QueryRow(`SELECT json_extract(data,'$.data_content') FROM cards WHERE id=1`).Scan(&stock); err != nil || stock != "second" {
				t.Fatal("confirmation consumed stock", stock, err)
			}
		})
	}
}
