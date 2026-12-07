package xianyu

import (
	"context"
	"errors"
	"github.com/gorilla/websocket"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (m *Manager) SetDeliveryDataDir(directory string) { m.deliveryDataDir = directory }
func (m *Manager) SetDeliverySessionRecovery(recover func(context.Context, int64, string)) {
	m.deliveryRecover = recover
}

func (m *Manager) deliveryImageURL(ctx context.Context, account Account, value string) (string, error) {
	if !strings.HasPrefix(value, "/uploads/") {
		return value, nil
	}
	if m.deliveryDataDir == "" {
		return "", errors.New("图片文件目录未配置")
	}
	relative := strings.TrimPrefix(value, "/")
	path := filepath.Join(m.deliveryDataDir, filepath.FromSlash(relative))
	root, err := filepath.Abs(filepath.Join(m.deliveryDataDir, "uploads"))
	if err != nil {
		return "", err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, absolute)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("图片文件路径无效")
	}
	content, err := os.ReadFile(absolute)
	if err != nil {
		return "", err
	}
	return UploadChatImage(ctx, account.Cookie, proxyURLString(account), filepath.Base(absolute), content)
}

func (m *Manager) SetDeliveryMTOPCaller(call func(context.Context, MTOPOptions) MTOPResult) {
	m.deliveryMTOPCall = call
}

func (m *Manager) SetDeliveryTransport(send func(context.Context, string, string, string, string) (string, error), create func(context.Context, string, string, string) (string, error), image func(context.Context, string, string, string, string, int, int) (string, error)) {
	m.deliverySend, m.deliveryCreate, m.deliveryImage = send, create, image
}

func (m *Manager) deliveryText(ctx context.Context, account, chat, buyer, content string) (string, error) {
	if m.deliverySend != nil {
		return m.deliverySend(ctx, account, chat, buyer, content)
	}
	var cookie string
	if err := m.db.QueryRowContext(ctx, `SELECT cookie FROM xy_accounts WHERE account_id=?`, account).Scan(&cookie); err != nil {
		return "", err
	}
	if ParseCookies(cookie)["unb"] == "" {
		return "", errors.New("账号Cookie缺少unb")
	}
	payload, mid := TextMessage(chat, buyer, ParseCookies(cookie)["unb"], content)
	m.mu.Lock()
	writer := m.writers[account]
	m.mu.Unlock()
	if writer == nil {
		return "", errors.New("账号IM未连接")
	}
	receipt := make(chan map[string]any, 1)
	writer.pendingMu.Lock()
	if writer.pending == nil {
		writer.pending = map[string]chan map[string]any{}
	}
	writer.pending[mid] = receipt
	writer.pendingMu.Unlock()
	defer func() { writer.pendingMu.Lock(); delete(writer.pending, mid); writer.pendingMu.Unlock() }()
	if err := writer.send(websocket.TextMessage, payload); err != nil {
		return mid, err
	}
	wait := 10 * time.Second
	if m.deliveryWait > 0 {
		wait = m.deliveryWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case response := <-receipt:
		if reason := replySendRejection(response); reason != "" {
			return mid, errors.New("平台拦截发货消息: " + reason)
		}
		return mid, nil
	case <-timer.C:
		return mid, nil
	case <-ctx.Done():
		return mid, ctx.Err()
	}
}

func (m *Manager) deliveryChat(ctx context.Context, account, buyer, item string) (string, error) {
	if m.deliveryCreate != nil {
		return m.deliveryCreate(ctx, account, buyer, item)
	}
	return m.CreateChat(ctx, account, buyer, item)
}
