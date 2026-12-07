package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinianboke/xianyu-auto-go/internal/database"
	"github.com/zhinianboke/xianyu-auto-go/internal/xianyu"
)

func TestManualRatingRetainsMerchantListAndPassesRefreshedCookie(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "rating.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO xy_accounts(id,owner_id,account_id,cookie,scheduled_rate) VALUES(1,1,'a','unb=seller',0);
	 INSERT INTO resource_records(owner_id,account_id,kind,data) VALUES(1,'a','auto_rate','{"enabled":true,"text_content":"好评","thanks_enabled":true,"thanks_content":"谢谢"}');
	 INSERT INTO xy_orders(owner_id,account_id,order_no,item_id,buyer_id,status,data) VALUES(1,'a','old-manual','item','buyer','completed','{"placed_at":"2026-10-01 00:00:00","chat_id":"123456","delivery_card_sent":true}')`)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Server{db: db, log: log}
	sends, calls := 0, 0
	ratings := xianyu.NewRatingService(db, log, nil)
	ratings.SetChatTransport(nil, func(_ context.Context, account, chat, buyer, message string) (string, error) {
		sends++
		if account != "a" || chat != "123456" || buyer != "buyer" || message != "谢谢" {
			t.Fatal("wrong post-rating message")
		}
		return "mid", nil
	})
	s.SetRatingService(ratings)
	s.orderMTOPCall = func(_ context.Context, o xianyu.MTOPOptions) xianyu.MTOPResult {
		calls++
		if calls == 1 {
			if o.API != "mtop.taobao.idle.merchant.rate.list" || o.Data["pageNumber"] != 1 || o.Data["rowsPerPage"] != 100 {
				t.Fatal("manual list semantics changed", o)
			}
			return xianyu.MTOPResult{Success: true, Cookie: "unb=seller; refreshed=1", Response: map[string]any{"data": map[string]any{"module": map[string]any{"items": []any{map[string]any{"merchantCommonData": map[string]any{"orderId": "old-manual"}}}}}}}
		}
		if o.API != "mtop.taobao.idle.rate.create" || o.Cookie != "unb=seller; refreshed=1" || o.Data["tradeId"] != "old-manual" {
			t.Fatal("manual submission lost refreshed cookie or was wrongly restricted to today", o)
		}
		return xianyu.MTOPResult{Success: true}
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"account_ids":["a","a"]}`))
	r = r.WithContext(context.WithValue(r.Context(), userKey{}, User{ID: 1, Role: "ADMIN"}))
	w := httptest.NewRecorder()
	s.autoRateBatch(w, r)
	var response map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != 200 || response["success"] != true {
		t.Fatal(w.Code, w.Body.String(), err)
	}
	if calls != 2 || sends != 1 {
		t.Fatal("duplicate accounts or missing thanks", calls, sends)
	}
	var rated, thanked, delivered int
	if err := db.QueryRow(`SELECT json_extract(data,'$.is_rated'),json_extract(data,'$.is_thanks_sent'),json_extract(data,'$.delivery_card_sent') FROM xy_orders`).Scan(&rated, &thanked, &delivered); err != nil || rated != 1 || thanked != 1 || delivered != 1 {
		t.Fatal("shared order state lost", err, rated, thanked, delivered)
	}
}
