package xianyu

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// SelectDeliveryCard requires exact specification matches when either the item
// or a linked card is multi-spec. Missing details must never select the first SKU.
func SelectDeliveryCard(ctx context.Context, db *sql.DB, owner int64, account, item, orderData string) (int64, string, string, error) {
	order := map[string]any{}
	_ = json.Unmarshal([]byte(orderData), &order)
	name, value := stringSetting(order, "spec_name"), stringSetting(order, "spec_value")
	var itemData string
	if err := db.QueryRowContext(ctx, `SELECT data FROM xy_catalog_items WHERE owner_id=? AND account_id=? AND item_id=?`, owner, account, item).Scan(&itemData); err != nil {
		return 0, "", "", errors.New("商品不属于当前账号或尚未同步")
	}
	itemConfig := map[string]any{}
	_ = json.Unmarshal([]byte(itemData), &itemConfig)
	multi := boolSetting(itemConfig, "is_multi_spec")
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT c.id,c.type,c.data FROM cards c JOIN card_item_relations r ON r.card_id=c.id WHERE c.user_id=? AND c.enabled=1 AND r.item_id=? AND COALESCE(r.source,'own')='own' AND COALESCE(r.dock_record_id,0)=0 AND COALESCE(json_extract(c.data,'$.is_deleted'),0)=0 ORDER BY c.id`, owner, item)
	if err != nil {
		return 0, "", "", err
	}
	defer rows.Close()
	type candidate struct {
		id                    int64
		typ, raw, name, value string
		multi                 bool
	}
	cards := []candidate{}
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.id, &c.typ, &c.raw); err != nil {
			return 0, "", "", err
		}
		data := map[string]any{}
		if err = json.Unmarshal([]byte(c.raw), &data); err != nil {
			return 0, "", "", err
		}
		c.multi = boolSetting(data, "is_multi_spec")
		c.name = stringSetting(data, "spec_name")
		c.value = stringSetting(data, "spec_value")
		multi = multi || c.multi
		cards = append(cards, c)
	}
	if err = rows.Err(); err != nil {
		return 0, "", "", err
	}
	if multi && (name == "" || value == "") {
		return 0, "", "", errors.New("多规格订单缺少规格信息，请先同步订单详情")
	}
	var matches []candidate
	for _, c := range cards {
		hasSpec := name != "" && value != ""
		if c.multi != hasSpec || (hasSpec && (!strings.EqualFold(strings.TrimSpace(c.name), strings.TrimSpace(name)) || !strings.EqualFold(strings.TrimSpace(c.value), strings.TrimSpace(value)))) {
			continue
		}
		matches = append(matches, c)
	}
	if len(matches) != 1 {
		return 0, "", "", errors.New("未唯一匹配到可用自有卡券，请检查商品关联与订单规格")
	}
	return matches[0].id, matches[0].typ, matches[0].raw, nil
}
