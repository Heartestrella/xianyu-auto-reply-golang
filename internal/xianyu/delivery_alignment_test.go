package xianyu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeliveryModesFollowCurrentSettings(t *testing.T) {
	for _, test := range []struct {
		name                                string
		auto, only, sendFirst, confirmFirst int
		want                                []string
		shipped                             bool
	}{
		{"disabled", 0, 0, 0, 0, nil, false},
		{"only card", 0, 1, 0, 0, []string{"send"}, false},
		{"default", 1, 0, 0, 0, []string{"confirm", "send"}, true},
		{"send before confirm", 1, 0, 1, 0, []string{"send", "confirm"}, true},
		{"confirm before send", 1, 0, 0, 1, []string{"confirm", "send"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, manager, _, _ := deliveryFixture(t)
			_, err := db.Exec(`UPDATE xy_accounts SET auto_confirm=?,only_send_card=?,send_before_confirm=?,confirm_before_send=?`, test.auto, test.only, test.sendFirst, test.confirmFirst)
			if err != nil {
				t.Fatal(err)
			}
			var steps []string
			manager.deliverySend = func(context.Context, string, string, string, string) (string, error) {
				steps = append(steps, "send")
				return "sent", nil
			}
			manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult {
				steps = append(steps, "confirm")
				return MTOPResult{Success: true}
			}
			result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "auto"})
			if fmt.Sprint(steps) != fmt.Sprint(test.want) {
				t.Fatal(steps, result)
			}
			status, _, stock, _ := deliveryState(t, db)
			if (status == "shipped") != test.shipped {
				t.Fatal(status, result)
			}
			if len(test.want) == 0 && stock != "first\nsecond\nthird" {
				t.Fatal("disabled mode consumed stock")
			}
		})
	}
}

func TestDeliveryRejectionPreventsPlatformConfirmation(t *testing.T) {
	db, manager, _, _ := deliveryFixture(t)
	confirmations := 0
	manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult { confirmations++; return MTOPResult{Success: true} }
	manager.writers["a"].send = func(_ int, payload []byte) error {
		var frame map[string]any
		if err := json.Unmarshal(payload, &frame); err != nil {
			t.Fatal(err)
		}
		writer := manager.writers["a"]
		writer.pendingMu.Lock()
		receipt := writer.pending[responseMID(frame)]
		writer.pendingMu.Unlock()
		if receipt == nil {
			t.Fatal("delivery has no receipt waiter")
		}
		receipt <- map[string]any{"code": 200, "body": map[string]any{"reason": "risk control"}}
		return nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "auto"})
		if !result.Incomplete {
			t.Fatal(result)
		}
	}
	_, state, stock, _ := deliveryState(t, db)
	if confirmations != 0 || stock != "second\nthird" || !HasDeliveryAttempt(state) {
		t.Fatal("rejected send confirmed or retried", confirmations, stock)
	}
	if len(manager.writers["a"].pending) != 0 {
		t.Fatal("pending receipt leaked")
	}
}

func TestDeliveryAllEntrypointsShareOrderLock(t *testing.T) {
	db, manager, _, _ := deliveryFixture(t)
	_, err := db.Exec(`UPDATE xy_accounts SET auto_confirm=0,only_send_card=1; INSERT INTO resource_records(owner_id,account_id,kind,data) VALUES(1,'a','agree_deliver','{"enabled":true,"pickup_url":"https://example.test/pickup"}')`)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`UPDATE resource_records SET enabled=0`)
	var sends atomic.Int32
	manager.deliverySend = func(context.Context, string, string, string, string) (string, error) {
		sends.Add(1)
		time.Sleep(10 * time.Millisecond)
		return "sent", nil
	}
	manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult { return MTOPResult{Success: true} }
	var group sync.WaitGroup
	for index := 0; index < 18; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			mode := []string{"auto", "manual", "scheduled"}[index%3]
			manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: mode})
		}(index)
	}
	group.Wait()
	_, _, stock, count := deliveryState(t, db)
	if sends.Load() != 1 || stock != "second\nthird" || count != 1 {
		t.Fatal("cross-entry duplicate delivery", sends.Load(), stock, count)
	}
}

func TestDeliveryMultiQuantityAndPartialStock(t *testing.T) {
	for _, quantity := range []int{2, 5} {
		t.Run(fmt.Sprint(quantity), func(t *testing.T) {
			db, manager, _, _ := deliveryFixture(t)
			_, err := db.Exec(`UPDATE xy_orders SET data=json_set(data,'$.quantity',?); UPDATE xy_catalog_items SET data='{"multi_quantity_delivery":true}'`, quantity)
			if err != nil {
				t.Fatal(err)
			}
			var contents []string
			confirmations := 0
			manager.deliverySend = func(_ context.Context, _, _, _, content string) (string, error) {
				contents = append(contents, content)
				return "sent", nil
			}
			manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult { confirmations++; return MTOPResult{Success: true} }
			result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "manual"})
			_, _, stock, count := deliveryState(t, db)
			if quantity == 2 {
				if !result.Success || result.Quantity != 2 || count != 2 || stock != "third" || confirmations != 1 {
					t.Fatal(result, count, stock, confirmations)
				}
			} else {
				if !result.Incomplete || result.Quantity != 3 || count != 3 || stock != "" || confirmations != 0 {
					t.Fatal(result, count, stock, confirmations)
				}
				manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "auto"})
				if len(contents) != 3 {
					t.Fatal("partial delivery resent")
				}
			}
		})
	}
}

func TestDeliveryOnlyCardSwitchDuringSend(t *testing.T) {
	db, manager, _, _ := deliveryFixture(t)
	confirmations := 0
	manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult { confirmations++; return MTOPResult{Success: true} }
	manager.deliverySend = func(context.Context, string, string, string, string) (string, error) {
		_, err := db.Exec(`UPDATE xy_accounts SET only_send_card=1`)
		return "sent", err
	}
	result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "auto"})
	status, state, _, _ := deliveryState(t, db)
	if !result.Success || confirmations != 0 || status != "pending_ship" || !HasDeliveryAttempt(state) {
		t.Fatal(result, confirmations, status)
	}
}

func TestDeliveryRuleAndAmbiguousCards(t *testing.T) {
	for _, test := range []string{"blacklist", "unconfirmed", "ambiguous", "foreign item"} {
		t.Run(test, func(t *testing.T) {
			db, manager, _, _ := deliveryFixture(t)
			var err error
			switch test {
			case "blacklist":
				_, err = db.Exec(`INSERT INTO resource_records(owner_id,account_id,kind,data) VALUES(1,'a','delivery_block_rule','{"rule_code":"personal_blacklist","enabled":true}'),(1,'a','personal_blacklist','{"buyer_id":"buyer"}')`)
			case "unconfirmed":
				_, err = db.Exec(`INSERT INTO resource_records(owner_id,account_id,kind,data) VALUES(1,'a','delivery_block_rule','{"rule_code":"buyer_unconfirmed","enabled":true,"config":{"min_count":1}}');INSERT INTO xy_orders(owner_id,account_id,order_no,buyer_id,status) VALUES(1,'a','other','buyer','shipped')`)
			case "ambiguous":
				_, err = db.Exec(`INSERT INTO cards(id,user_id,name,type,data) VALUES(2,1,'other','text','{"text_content":"do not send"}');INSERT INTO card_item_relations(card_id,item_id) VALUES(2,'item')`)
			case "foreign item":
				_, err = db.Exec(`UPDATE xy_catalog_items SET account_id='other'`)
			}
			if err != nil {
				t.Fatal(err)
			}
			manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult {
				t.Fatal("blocked delivery confirmed")
				return MTOPResult{}
			}
			manager.deliverySend = func(context.Context, string, string, string, string) (string, error) {
				t.Fatal("blocked delivery sent")
				return "", nil
			}
			result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "auto"})
			_, _, stock, count := deliveryState(t, db)
			if result.Success || stock != "first\nsecond\nthird" || count != 0 {
				t.Fatal(result, stock, count)
			}
		})
	}
}

func TestAgreeDeliveryLinkThenPickup(t *testing.T) {
	db, manager, _, _ := deliveryFixture(t)
	_, err := db.Exec(`UPDATE xy_accounts SET auto_confirm=0,only_send_card=1;INSERT INTO resource_records(owner_id,account_id,kind,data) VALUES(1,'a','agree_deliver','{"enabled":true,"notify_message":"请确认","pickup_url":"https://example.test/pickup?src=xy#details"}')`)
	if err != nil {
		t.Fatal(err)
	}
	var contents []string
	confirmations := 0
	manager.deliverySend = func(_ context.Context, _, _, _, content string) (string, error) {
		contents = append(contents, content)
		return "sent", nil
	}
	manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult { confirmations++; return MTOPResult{Success: true} }
	link := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "auto"})
	if !link.Success || confirmations != 0 || !strings.Contains(link.Content, "orderNo=order") || !strings.Contains(link.Content, "src=xy") {
		t.Fatal(link, confirmations)
	}
	_, _, stock, _ := deliveryState(t, db)
	if stock != "first\nsecond\nthird" {
		t.Fatal("link consumed inventory")
	}
	result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "pickup"})
	if !result.Success || confirmations != 1 || result.Content != "first" {
		t.Fatal(result, confirmations)
	}
	replay := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "pickup"})
	if !replay.Already || replay.Content != "first" || len(contents) != 2 {
		t.Fatal(replay, len(contents))
	}
}

func TestDeliveryAPIBodyAndForm(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || body[0]["order"] != "order" {
			t.Error("bad rendered API body", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"code":"fixture-code"}}`))
	}))
	defer server.Close()
	db, manager, _, _ := deliveryFixture(t)
	config := map[string]any{"api_config": map[string]any{"url": server.URL, "method": "POST", "body": []any{map[string]string{"order": "{order_id}"}}, "response_field": "data.code"}, "description": "订单{order_id}: {DELIVERY_CONTENT}", "use_no_logistics_form": true}
	raw, _ := json.Marshal(config)
	if _, err := db.Exec(`UPDATE cards SET type='api',data=?`, string(raw)); err != nil {
		t.Fatal(err)
	}
	manager.deliverySend = func(context.Context, string, string, string, string) (string, error) {
		t.Fatal("form must not send a chat")
		return "", nil
	}
	calls := 0
	manager.deliveryMTOPCall = func(_ context.Context, options MTOPOptions) MTOPResult {
		calls++
		if options.Data["tradeText"] != "订单order: fixture-code" {
			t.Fatal("form content missing")
		}
		return MTOPResult{Success: true}
	}
	result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "auto"})
	if !result.Success || !result.Confirmed || calls != 1 {
		t.Fatal(result, calls)
	}
}

func TestShippingEligibilityMatchesBaseline(t *testing.T) {
	for _, test := range []struct {
		nodes    []map[string]any
		eligible bool
		terminal string
	}{
		{[]map[string]any{{"title": "已付款", "completed": true}, {"title": "待发货", "completed": false}}, true, ""},
		{[]map[string]any{{"title": "已付款", "completed": true}, {"title": "已发货", "completed": true}}, false, "shipped"},
		{[]map[string]any{{"title": "交易关闭", "completed": true}}, false, "cancelled"},
		{[]map[string]any{{"title": "已付款", "completed": false}, {"title": "待发货", "completed": false}}, false, ""},
	} {
		nodes := make([]any, len(test.nodes))
		for index, node := range test.nodes {
			nodes[index] = node
		}
		eligible, terminal, _ := ShippingEligibility(map[string]any{"data": map[string]any{"components": []any{map[string]any{"render": "orderStatusVO", "data": map[string]any{"orderStatusNodeList": nodes}}}}})
		if eligible != test.eligible || terminal != test.terminal {
			t.Fatal(eligible, terminal)
		}
	}
}

func TestDeliveryConfigurationChangeAfterConfirmation(t *testing.T) {
	for _, mode := range []string{"disabled", "unbound"} {
		t.Run(mode, func(t *testing.T) {
			db, manager, _, _ := deliveryFixture(t)
			_, _ = db.Exec(`UPDATE xy_accounts SET send_before_confirm=0,confirm_before_send=1`)
			manager.deliverySend = func(context.Context, string, string, string, string) (string, error) {
				t.Fatal("configuration change sent card")
				return "", nil
			}
			manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult {
				var err error
				if mode == "disabled" {
					_, err = db.Exec(`UPDATE cards SET enabled=0`)
				} else {
					_, err = db.Exec(`DELETE FROM card_item_relations`)
				}
				if err != nil {
					t.Fatal(err)
				}
				return MTOPResult{Success: true}
			}
			result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "auto"})
			status, _, stock, count := deliveryState(t, db)
			if result.Success || stock != "first\nsecond\nthird" || count != 0 || status != "shipped" {
				t.Fatal(result, status, stock, count)
			}
		})
	}
}

func TestDeliveryAPIValidationBeforeConfirmation(t *testing.T) {
	for _, config := range []string{`{"url":"file:///wrong"}`, `{"url":"https://example.test","method":"PATCH"}`, `{"url":"https://example.test","headers":"invalid"}`, `{"url":"https://example.test","timeout":-1}`} {
		t.Run(config, func(t *testing.T) {
			db, manager, _, _ := deliveryFixture(t)
			_, _ = db.Exec(`UPDATE xy_accounts SET send_before_confirm=0;UPDATE cards SET type='api',data=json_object('api_config',json(?))`, config)
			manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult {
				t.Fatal("invalid API configuration confirmed")
				return MTOPResult{}
			}
			result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "auto"})
			if result.Success || result.Error == "" {
				t.Fatal(result)
			}
		})
	}
}

func TestDeliveryImagesAndFixedTextDoNotRepeatQuantity(t *testing.T) {
	for _, typ := range []string{"text", "image"} {
		t.Run(typ, func(t *testing.T) {
			db, manager, _, _ := deliveryFixture(t)
			_, err := db.Exec(`UPDATE xy_accounts SET only_send_card=1; UPDATE xy_orders SET data=json_set(data,'$.quantity',5); UPDATE xy_catalog_items SET data='{"multi_quantity_delivery":true}'; UPDATE cards SET type=?,data='{"text_content":"fixed","image_urls":["https://example.test/a.jpg","https://example.test/b.jpg"]}'`, typ)
			if err != nil {
				t.Fatal(err)
			}
			messages, images := 0, 0
			manager.deliverySend = func(context.Context, string, string, string, string) (string, error) { messages++; return "sent", nil }
			manager.deliveryImage = func(context.Context, string, string, string, string, int, int) (string, error) {
				images++
				return "image", nil
			}
			manager.deliveryMTOPCall = func(context.Context, MTOPOptions) MTOPResult { t.Fatal("only-card confirmed"); return MTOPResult{} }
			result := manager.DeliverOrder(context.Background(), DeliveryRequest{OwnerID: 1, AccountID: "a", OrderNo: "order", Mode: "manual"})
			if !result.Success || result.Quantity != 1 {
				t.Fatal(result)
			}
			if typ == "text" && (messages != 1 || images != 0) {
				t.Fatal(messages, images)
			}
			if typ == "image" && (messages != 0 || images != 2) {
				t.Fatal(messages, images)
			}
		})
	}
}
