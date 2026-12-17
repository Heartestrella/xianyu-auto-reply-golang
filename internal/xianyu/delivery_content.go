package xianyu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zhinianboke/xianyu-auto-go/internal/proxy"
)

func deliveryNumber(value any) int {
	number, _ := strconv.ParseFloat(fmt.Sprint(value), 64)
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return 0
	}
	return int(number)
}
func deliveryAmount(value any) float64 {
	number, _ := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(fmt.Sprint(value), "￥"), "¥")), 64)
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return 0
	}
	return number
}

func deliveryImages(card map[string]any) []string {
	var images []string
	values := card["image_urls"]
	if encoded, ok := values.(string); ok {
		_ = json.Unmarshal([]byte(encoded), &values)
	}
	if list, ok := values.([]any); ok {
		for _, value := range list {
			if text, ok := value.(string); ok && text != "" {
				images = append(images, text)
			}
		}
	}
	if len(images) == 0 && stringSetting(card, "image_url") != "" {
		images = append(images, stringSetting(card, "image_url"))
	}
	return images
}

func validateDeliveryCard(typ string, card map[string]any) error {
	switch typ {
	case "text":
		if stringSetting(card, "text_content", "content") == "" {
			return errors.New("文本卡券内容为空")
		}
	case "data":
		if len(nonemptyDeliveryLines(stringSetting(card, "data_content", "content"))) == 0 {
			return errors.New("卡密库存不足")
		}
	case "image":
		if len(deliveryImages(card)) == 0 {
			return errors.New("图片卡券内容为空")
		}
	case "api":
		_, err := deliveryAPIConfig(card)
		return err
	default:
		return errors.New("不支持的卡券类型")
	}
	return nil
}

func deliveryAPIConfig(card map[string]any) (map[string]any, error) {
	value := card["api_config"]
	if raw, ok := value.(string); ok {
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return nil, errors.New("API卡券配置不是有效JSON")
		}
	}
	config, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("API卡券配置为空")
	}
	target, err := url.Parse(strings.TrimSpace(stringSetting(config, "url")))
	if err != nil || target.Host == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return nil, errors.New("API卡券地址无效")
	}
	method := strings.ToUpper(firstNonempty(stringSetting(config, "method"), "GET"))
	if method != "GET" && method != "POST" {
		return nil, errors.New("API卡券仅支持GET或POST")
	}
	if value, exists := config["timeout"]; exists && fmt.Sprint(value) != "" {
		number, err := strconv.ParseFloat(fmt.Sprint(value), 64)
		if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number <= 0 {
			return nil, errors.New("API卡券超时时间必须为有限正数")
		}
	}
	for _, key := range []string{"headers", "params", "body"} {
		if raw, ok := config[key].(string); ok {
			if strings.TrimSpace(raw) == "" {
				delete(config, key)
			} else {
				var decoded any
				if err := json.Unmarshal([]byte(raw), &decoded); err != nil || decoded == nil {
					return nil, fmt.Errorf("API卡券%s配置无效", key)
				}
				config[key] = decoded
			}
		}
	}
	if headers := config["headers"]; headers != nil {
		switch values := headers.(type) {
		case map[string]any:
			for key, value := range values {
				if err := validateAPIHeader(key, value); err != nil {
					return nil, err
				}
			}
		case []any:
			for _, entry := range values {
				pair, ok := entry.([]any)
				if !ok || len(pair) != 2 {
					return nil, errors.New("API卡券请求头数组无效")
				}
				key, ok := pair[0].(string)
				if !ok {
					return nil, errors.New("API卡券请求头名称无效")
				}
				if err := validateAPIHeader(key, pair[1]); err != nil {
					return nil, err
				}
			}
		default:
			return nil, errors.New("API卡券请求头配置无效")
		}
	}
	if method == "GET" && config["params"] != nil {
		if _, ok := config["params"].(map[string]any); !ok {
			return nil, errors.New("GET参数必须为对象")
		}
	}
	if method == "POST" {
		body := config["body"]
		if body == nil {
			body = config["params"]
		}
		if body != nil {
			switch body.(type) {
			case map[string]any, []any:
			default:
				return nil, errors.New("POST请求体必须为对象或数组")
			}
		}
	}
	config["method"] = method
	return config, nil
}

var apiHeaderName = regexp.MustCompile("^[!#$%&'*+.^_" + string(rune(96)) + "|~0-9A-Za-z-]+$")

func validateAPIHeader(key string, value any) error {
	text, ok := value.(string)
	if !ok || !apiHeaderName.MatchString(key) || strings.ContainsAny(text, "\r\n\x00") {
		return errors.New("API卡券请求头无效")
	}
	return nil
}

func renderDelivery(value string, order deliveryOrder) string {
	values := map[string]string{"order_id": order.No, "order_no": order.No, "item_id": order.Item, "buyer_id": order.Buyer, "spec_name": stringSetting(order.Data, "spec_name"), "spec_value": stringSetting(order.Data, "spec_value"), "amount": stringSetting(order.Data, "amount"), "quantity": fmt.Sprint(order.Data["quantity"]), "buyer_fish_nick": stringSetting(order.Data, "buyer_fish_nick", "buyer_name")}
	values["buyer_name"] = values["buyer_fish_nick"]
	values["item_title"] = stringSetting(order.Data, "item_title", "title")
	values["seller_name"] = stringSetting(order.Data, "seller_name")
	pattern := regexp.MustCompile(`\{([a-zA-Z_]+)\}`)
	return pattern.ReplaceAllStringFunc(value, func(match string) string {
		if value, ok := values[match[1:len(match)-1]]; ok {
			return value
		}
		return match
	})
}

func deliveryDescription(content string, card map[string]any, order deliveryOrder) string {
	description := stringSetting(card, "description")
	if strings.Contains(description, "{DELIVERY_CONTENT}") {
		return renderDelivery(strings.ReplaceAll(description, "{DELIVERY_CONTENT}", content), order)
	}
	if strings.Contains(description, "{卡券内容}") {
		return renderDelivery(strings.ReplaceAll(description, "{卡券内容}", content), order)
	}
	if description != "" && content != "" {
		rendered := renderDelivery(description, order)
		if rendered != description {
			return rendered
		}
		return rendered + "\n\n" + content
	}
	return renderDelivery(description+content, order)
}

func renderDeliveryBody(value any, order deliveryOrder) any {
	switch current := value.(type) {
	case string:
		return renderDelivery(current, order)
	case map[string]any:
		result := map[string]any{}
		for key, child := range current {
			result[key] = renderDeliveryBody(child, order)
		}
		return result
	case []any:
		result := make([]any, len(current))
		for index, child := range current {
			result[index] = renderDeliveryBody(child, order)
		}
		return result
	}
	return value
}

func requestDeliveryAPI(ctx context.Context, card map[string]any, order deliveryOrder) (string, error) {
	config, err := deliveryAPIConfig(card)
	if err != nil {
		return "", err
	}
	timeout := 10 * time.Second
	if value := config["timeout"]; value != nil {
		number, _ := strconv.ParseFloat(fmt.Sprint(value), 64)
		if number > 0 {
			timeout = time.Duration(number * float64(time.Second))
		}
	}
	target, _ := url.Parse(strings.TrimSpace(stringSetting(config, "url")))
	method := stringSetting(config, "method")
	var payload []byte
	if method == "GET" {
		query := target.Query()
		params, _ := config["params"].(map[string]any)
		for key, value := range params {
			values, ok := value.([]any)
			if !ok {
				values = []any{value}
			}
			for _, part := range values {
				if text, ok := part.(string); ok {
					query.Add(key, text)
				} else {
					encoded, _ := json.Marshal(part)
					query.Add(key, string(encoded))
				}
			}
		}
		target.RawQuery = query.Encode()
	} else {
		body := config["body"]
		if body == nil {
			body = config["params"]
		}
		if body == nil {
			body = map[string]any{}
		}
		payload, err = json.Marshal(renderDeliveryBody(body, order))
		if err != nil {
			return "", err
		}
	}
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(payload))
		if err != nil {
			return "", err
		}
		switch headers := config["headers"].(type) {
		case map[string]any:
			for key, value := range headers {
				req.Header.Add(key, value.(string))
			}
		case []any:
			for _, entry := range headers {
				pair := entry.([]any)
				req.Header.Add(pair[0].(string), pair[1].(string))
			}
		}
		if method == "POST" && req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}
		response, err := proxy.Client(timeout).Do(req)
		retry := err != nil
		if err == nil {
			raw, readErr := io.ReadAll(io.LimitReader(response.Body, 4<<20))
			response.Body.Close()
			if readErr != nil {
				last = readErr
				retry = true
			} else if response.StatusCode == 200 {
				field := stringSetting(config, "response_field", "responseField")
				if field == "" {
					if strings.TrimSpace(string(raw)) == "" {
						return "", errors.New("API卡券返回内容为空")
					}
					return strings.TrimSpace(string(raw)), nil
				}
				var value any
				if err := json.Unmarshal(raw, &value); err != nil {
					return "", errors.New("API响应无法按字段取值")
				}
				for _, key := range strings.Split(field, ".") {
					if values, ok := value.(map[string]any); ok {
						value = values[key]
					} else if values, ok := value.([]any); ok {
						index, err := strconv.Atoi(key)
						if err != nil || index < 0 || index >= len(values) {
							value = nil
						} else {
							value = values[index]
						}
					} else {
						value = nil
					}
				}
				if value == nil || fmt.Sprint(value) == "" {
					return "", errors.New("API响应指定字段为空")
				}
				if text, ok := value.(string); ok {
					return text, nil
				}
				encoded, _ := json.Marshal(value)
				return string(encoded), nil
			} else {
				last = fmt.Errorf("API卡券HTTP状态%d", response.StatusCode)
				retry = response.StatusCode >= 500 || response.StatusCode == 408
			}
		} else {
			last = err
		}
		if !retry || attempt == 3 {
			break
		}
		if err := deliveryPause(ctx, time.Duration(attempt+1)*2*time.Second); err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("API卡券取卡失败: %w", last)
}

func (m *Manager) reserveDelivery(ctx context.Context, account deliveryAccount, order deliveryOrder, cardID int64, typ, original string, quantity int, confirmed bool, mode string) ([]string, error) {
	var pieces []string
	var stop error
	card := map[string]any{}
	_ = json.Unmarshal([]byte(original), &card)
	if typ == "api" {
		for index := 0; index < quantity; index++ {
			content, err := requestDeliveryAPI(ctx, card, order)
			if err != nil {
				stop = err
				break
			}
			pieces = append(pieces, deliveryDescription(content, card, order))
		}
		if len(pieces) == 0 {
			return nil, stop
		}
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var current string
	if err := tx.QueryRowContext(ctx, `SELECT data FROM cards WHERE id=? AND user_id=? AND enabled=1 AND type=?`, cardID, account.OwnerID, typ).Scan(&current); err != nil {
		return nil, errors.New("卡券配置已变更，请人工核对")
	}
	if current != original {
		return nil, errors.New("卡券配置或库存已变更，请重试")
	}
	var linked int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM card_item_relations WHERE card_id=? AND item_id=? AND COALESCE(source,'own')='own' AND COALESCE(dock_record_id,0)=0`, cardID, order.Item).Scan(&linked); err != nil {
		return nil, err
	}
	if linked == 0 {
		return nil, errors.New("卡券已解除关联，已停止发货")
	}
	if typ == "data" {
		lines := nonemptyDeliveryLines(stringSetting(card, "data_content", "content"))
		available := quantity
		if len(lines) < quantity {
			available = len(lines)
			stop = fmt.Errorf("卡密库存不足，仅取到%d/%d张，请核对已发送内容后补发", available, quantity)
		}
		if available == 0 {
			return nil, errors.New("卡密库存不足")
		}
		for _, line := range lines[:available] {
			pieces = append(pieces, deliveryDescription(line, card, order))
		}
		card["data_content"] = strings.Join(lines[available:], "\n")
		remaining, _ := json.Marshal(card)
		if _, err = tx.ExecContext(ctx, `UPDATE cards SET data=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND data=?`, string(remaining), cardID, current); err != nil {
			return nil, err
		}
	} else if typ != "api" {
		content := stringSetting(card, "text_content", "content")
		if typ == "image" {
			content = ""
		}
		pieces = []string{deliveryDescription(content, card, order)}
	}
	snapshot, _ := json.Marshal(map[string]any{"delivery_incomplete": true, "platform_shipping_confirmed": confirmed, "quantity_requested": quantity, "quantity_prepared": len(pieces), "quantity_sent": 0, "message": "卡券已取出，发送结果待核对"})
	res, err := tx.ExecContext(ctx, `UPDATE xy_orders SET delivery_method=?,data=json_set(COALESCE(data,'{}'),'$.delivery_content',?,'$.delivery_card_id',?,'$.agree_deliver_waiting',json('false'),'$.card_only_delivered',json('true'),'$.delivery_send_in_progress',json('true'),'$.delivery_result',json(?)),updated_at=CURRENT_TIMESTAMP WHERE id=? AND COALESCE(json_extract(data,'$.auto_delivered'),0)=0 AND (COALESCE(json_extract(data,'$.card_only_delivered'),0)=0 OR json_extract(data,'$.agree_deliver_waiting')=1) AND COALESCE(json_extract(data,'$.delivery_send_in_progress'),0)=0 AND COALESCE(json_extract(data,'$.delivery_card_sent'),0)=0 AND COALESCE(json_extract(data,'$.agree_deliver_agreed'),0)=0`, mode, deliveryStoredContent(typ, card, pieces), cardID, string(snapshot), order.ID)
	if err != nil {
		return nil, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, errors.New("订单发货状态已变化，本次未重复耗卡")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return pieces, stop
}

func deliveryStoredContent(typ string, card map[string]any, pieces []string) string {
	content := strings.Join(pieces, "\n---\n")
	if typ == "image" {
		content = strings.TrimSpace(strings.Join(deliveryImages(card), "\n") + "\n" + content)
	}
	return content
}
