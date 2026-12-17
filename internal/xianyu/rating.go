package xianyu

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/zhinianboke/xianyu-auto-go/internal/proxy"
)

type RatingResult struct {
	Success, Skipped bool
	Error, Cookie    string
}

// RatingService coordinates the existing automatic/scheduled rating paths and
// their shared post-rating message flag. Manual batch selection stays in API.
type RatingService struct {
	db       *sql.DB
	log      *slog.Logger
	call     func(context.Context, MTOPOptions) MTOPResult
	mu       sync.Mutex
	running  map[string]bool
	cooldown map[string]time.Time
	create   func(context.Context, string, string, string) (string, error)
	send     func(context.Context, string, string, string, string) (string, error)
	now      func() time.Time
}

func NewRatingService(db *sql.DB, log *slog.Logger, call func(context.Context, MTOPOptions) MTOPResult) *RatingService {
	if call == nil {
		call = MTOPCall
	}
	return &RatingService{db: db, log: log, call: call, running: map[string]bool{}, cooldown: map[string]time.Time{}, now: time.Now}
}

func (s *RatingService) SetChatTransport(create func(context.Context, string, string, string) (string, error), send func(context.Context, string, string, string, string) (string, error)) {
	s.create, s.send = create, send
}

func (s *RatingService) Config(ctx context.Context, a Account) (map[string]any, bool) {
	var raw string
	if s.db.QueryRowContext(ctx, `SELECT data FROM resource_records WHERE owner_id=? AND account_id=? AND kind='auto_rate' AND enabled=1 ORDER BY id DESC LIMIT 1`, a.OwnerID, a.AccountID).Scan(&raw) != nil {
		return nil, false
	}
	settings := map[string]any{}
	if json.Unmarshal([]byte(raw), &settings) != nil || !boolSetting(settings, "enabled") {
		return nil, false
	}
	return settings, true
}

func (s *RatingService) ItemBelongs(ctx context.Context, a Account, item string) bool {
	if item == "" {
		return true
	}
	var count int
	return s.db.QueryRowContext(ctx, `SELECT count(*) FROM xy_catalog_items WHERE owner_id=? AND account_id=? AND item_id=?`, a.OwnerID, a.AccountID, item).Scan(&count) == nil && count > 0
}

func (s *RatingService) claim(key, account string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, until := range s.cooldown {
		if !now.Before(until) {
			delete(s.cooldown, k)
		}
	}
	if s.running[key] || now.Before(s.cooldown[key]) || now.Before(s.cooldown[account]) {
		return false
	}
	s.running[key] = true
	return true
}

// Automatic matches the baseline: check state for scheduled catch-up; IM
// evaluation requests directly rate their order. Both honor enabled settings.
func (s *RatingService) Automatic(ctx context.Context, a Account, order, item, chat string, checkState bool) RatingResult {
	settings, enabled := s.Config(ctx, a)
	if !enabled || order == "" || !s.ItemBelongs(ctx, a, item) {
		return RatingResult{Skipped: true}
	}
	accountKey := fmt.Sprintf("%d:%s", a.OwnerID, a.AccountID)
	key := accountKey + ":" + order
	if !s.claim(key, accountKey) {
		return RatingResult{Skipped: true}
	}
	defer func() { s.mu.Lock(); delete(s.running, key); s.mu.Unlock() }()
	var owner int64
	var account, raw string
	err := s.db.QueryRowContext(ctx, `SELECT owner_id,COALESCE(account_id,''),data FROM xy_orders WHERE order_no=?`, order).Scan(&owner, &account, &raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return RatingResult{Error: err.Error()}
	}
	if err == nil {
		if owner != a.OwnerID || account != a.AccountID {
			return RatingResult{Skipped: true}
		}
		state := map[string]any{}
		_ = json.Unmarshal([]byte(raw), &state)
		if boolSetting(state, "is_rated") {
			return RatingResult{Skipped: true, Success: true}
		}
	}
	result := MTOPResult{Success: true}
	createRating := true
	if checkState {
		result = s.call(ctx, MTOPOptions{API: "mtop.idle.web.trade.order.detail", Version: "1.0", Cookie: a.Cookie, Proxy: proxyURLString(a), Data: map[string]any{"tid": order}, ExtraParams: map[string]string{"spm_cnt": "a21ybx.order-detail.0.0"}})
		s.saveCookie(ctx, &a, result.Cookie)
		canRate, alreadyRated := RatingEligibility(result.Response)
		if result.Success && alreadyRated {
			createRating = false
		} else if result.Success && !canRate {
			result.Success, result.Error = false, "订单状态不满足评价条件"
		}
	}
	if result.Success && createRating {
		feedback := ratingFeedback(ctx, settings)
		if feedback == "" {
			result.Success, result.Error = false, "获取评价内容失败或自动评价未启用"
		} else {
			result = s.call(ctx, MTOPOptions{API: "mtop.taobao.idle.rate.create", Version: "4.0", Cookie: a.Cookie, Proxy: proxyURLString(a), Data: map[string]any{"tradeId": order, "rate": 1, "feedback": feedback, "createOrAppend": 0}})
			s.saveCookie(ctx, &a, result.Cookie)
		}
	}
	terminal := strings.Contains(result.Error, "不允许评价") || strings.Contains(result.Error, "超出")
	if result.Success || terminal {
		if _, err := s.db.ExecContext(ctx, `UPDATE xy_orders SET data=json_set(COALESCE(data,'{}'),'$.is_rated',json('true')),updated_at=CURRENT_TIMESTAMP WHERE owner_id=? AND account_id=? AND order_no=?`, a.OwnerID, a.AccountID, order); err != nil {
			return RatingResult{Error: err.Error()}
		}
	} else {
		s.mu.Lock()
		s.cooldown[key] = s.now().Add(10 * time.Minute)
		if strings.Contains(result.Error, "SESSION_EXPIRED") || strings.Contains(result.Error, "Session过期") {
			s.cooldown[accountKey] = s.now().Add(5 * time.Minute)
		}
		s.mu.Unlock()
	}
	if result.Success && createRating {
		if err := s.SendThanks(ctx, a, order, chat); err != nil {
			s.log.Warn("post-rating message failed", "order", order, "error", err)
		}
	}
	return RatingResult{Success: result.Success, Error: result.Error, Cookie: a.Cookie}
}

func (s *RatingService) saveCookie(ctx context.Context, a *Account, cookie string) {
	if cookie != "" && cookie != a.Cookie {
		a.Cookie = cookie
		_, _ = s.db.ExecContext(ctx, `UPDATE xy_accounts SET cookie=?,last_refresh_at=CURRENT_TIMESTAMP,updated_at=CURRENT_TIMESTAMP WHERE owner_id=? AND account_id=?`, cookie, a.OwnerID, a.AccountID)
	}
}

func proxyURLString(a Account) string {
	if p := proxyURL(a); p != nil {
		return p.String()
	}
	return ""
}

func ratingFeedback(ctx context.Context, settings map[string]any) string {
	typ := stringSetting(settings, "rate_type")
	if typ == "text" || typ == "" {
		return firstNonempty(stringSetting(settings, "text_content"), "不错的买家")
	}
	if typ != "api" {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stringSetting(settings, "api_url"), nil)
	if err != nil {
		return ""
	}
	response, err := proxy.Client(30 * time.Second).Do(req)
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ""
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(content))
}

// RatingEligibility follows the original orderStatusNodeList interpretation;
// a generic "交易成功" title alone is insufficient proof of pending evaluation.
func RatingEligibility(response map[string]any) (canRate, alreadyRated bool) {
	components, _ := object(response["data"])["components"].([]any)
	for _, raw := range components {
		component := object(raw)
		if text(component["render"]) != "orderStatusVO" {
			continue
		}
		statuses := map[string]bool{}
		nodes, _ := object(component["data"])["orderStatusNodeList"].([]any)
		for _, raw := range nodes {
			node := object(raw)
			statuses[text(node["title"])], _ = node["completed"].(bool)
		}
		pendingDone, pendingExists := statuses["待评价"]
		return statuses["交易成功"] && pendingExists && !pendingDone && !statuses["已评价"], statuses["交易成功"] && statuses["已评价"]
	}
	return false, false
}

func IsRatingRequest(message string) bool {
	message = strings.TrimSpace(message)
	return message == "快给ta一个评价吧~" || message == "快给ta一个评价吧～"
}

func (s *RatingService) SendThanks(ctx context.Context, a Account, order, chat string) error {
	settings, enabled := s.Config(ctx, a)
	content := stringSetting(settings, "thanks_content")
	if !enabled || !boolSetting(settings, "thanks_enabled") || content == "" {
		return nil
	}
	key := fmt.Sprintf("thanks:%d:%s:%s", a.OwnerID, a.AccountID, order)
	if !s.claim(key, "") {
		return nil
	}
	defer func() { s.mu.Lock(); delete(s.running, key); s.mu.Unlock() }()
	var buyer, raw string
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(buyer_id,''),data FROM xy_orders WHERE owner_id=? AND account_id=? AND order_no=?`, a.OwnerID, a.AccountID, order).Scan(&buyer, &raw); err != nil {
		return err
	}
	state := map[string]any{}
	_ = json.Unmarshal([]byte(raw), &state)
	if boolSetting(state, "is_thanks_sent") {
		return nil
	}
	if buyer == "" || s.send == nil {
		return errors.New("评价后消息缺少买家或IM连接")
	}
	if !usableOrderChat(chat) {
		var err error
		chat, err = EnsureOrderChat(ctx, s.db, a.OwnerID, a.AccountID, order, s.create)
		if err != nil {
			return err
		}
	}
	if _, err := s.send(ctx, a.AccountID, chat, buyer, content); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE xy_orders SET data=json_set(COALESCE(data,'{}'),'$.is_thanks_sent',json('true')),updated_at=CURRENT_TIMESTAMP WHERE owner_id=? AND account_id=? AND order_no=?`, a.OwnerID, a.AccountID, order)
	return err
}
