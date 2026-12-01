package xianyu

import (
	"context"
	"encoding/json"
	"errors"
)

// HasDeliveryAttempt separates consumed/sent cards from platform shipment.
// Like the original application's record_card_only_delivery, an incomplete
// attempt must block fresh card consumption, including after a process restart.
func HasDeliveryAttempt(data map[string]any) bool {
	for _, key := range []string{"auto_delivered", "card_only_delivered", "delivery_send_in_progress", "delivery_card_sent"} {
		if boolSetting(data, key) {
			return true
		}
	}
	result, _ := data["delivery_result"].(map[string]any)
	return boolSetting(result, "delivery_incomplete")
}

func deliveryAttemptError(data map[string]any) error {
	result, _ := data["delivery_result"].(map[string]any)
	if boolSetting(data, "delivery_send_in_progress") || boolSetting(result, "delivery_incomplete") {
		return errors.New(firstNonempty(stringSetting(data, "delivery_fail_reason"), "订单已有取卡记录，发送或平台确认未完成，请人工核对；本次未重复耗卡"))
	}
	return nil
}

func (m *Manager) prepareDeliverySend(ctx context.Context, a Account, order string, card deliveryCard, confirmed bool) error {
	snapshot, _ := json.Marshal(map[string]any{"delivery_incomplete": true, "delivery_configuration_changed": false, "platform_shipping_confirmed": confirmed, "message": "卡券已取出，发送结果待核对"})
	res, err := m.db.ExecContext(ctx, `UPDATE xy_orders SET delivery_method='auto',data=json_set(COALESCE(data,'{}'),
	 '$.delivery_content',?,'$.delivery_card_id',?,'$.card_only_delivered',json('true'),
	 '$.delivery_send_in_progress',json('true'),'$.delivery_result',json(?)),updated_at=CURRENT_TIMESTAMP
	 WHERE owner_id=? AND account_id=? AND order_no=?
	 AND COALESCE(json_extract(data,'$.auto_delivered'),0)=0
	 AND COALESCE(json_extract(data,'$.card_only_delivered'),0)=0
	 AND COALESCE(json_extract(data,'$.delivery_card_sent'),0)=0
	 AND COALESCE(json_extract(data,'$.delivery_send_in_progress'),0)=0`, card.Content, card.ID, string(snapshot), a.OwnerID, a.AccountID, order)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("订单发货状态已变化，本次未重复发送")
	}
	return nil
}

func (m *Manager) markDeliveryCardSent(ctx context.Context, a Account, order string, card deliveryCard) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE xy_orders SET data=json_set(data,'$.delivery_send_in_progress',json('false'),
	 '$.delivery_card_sent',json('true')),updated_at=CURRENT_TIMESTAMP WHERE owner_id=? AND account_id=? AND order_no=?
	 AND json_extract(data,'$.delivery_send_in_progress')=1`, a.OwnerID, a.AccountID, order)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("卡券发送状态保存失败，请人工核对")
	}
	if _, err = tx.ExecContext(ctx, `UPDATE cards SET data=json_set(data,'$.delivery_count',COALESCE(json_extract(data,'$.delivery_count'),0)+1),updated_at=CURRENT_TIMESTAMP WHERE id=? AND user_id=?`, card.ID, a.OwnerID); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *Manager) finishDelivery(ctx context.Context, a Account, order, previousStatus string) error {
	confirmed := a.AutoConfirm && !a.OnlySendCard
	status := previousStatus
	if confirmed {
		status = "shipped"
	}
	message := ""
	if !confirmed && !a.OnlySendCard {
		message = "卡券已发送，请手动确认平台发货"
	}
	snapshot, _ := json.Marshal(map[string]any{"delivery_incomplete": message != "", "delivery_configuration_changed": false, "platform_shipping_confirmed": confirmed, "message": message})
	only, _ := json.Marshal(a.OnlySendCard)
	_, err := m.db.ExecContext(ctx, `UPDATE xy_orders SET status=?,delivery_method='auto',data=json_set(data,
	 '$.delivery_fail_reason',?,'$.auto_delivered',json('true'),'$.card_only_delivered',json(?),
	 '$.delivery_result',json(?)),updated_at=CURRENT_TIMESTAMP WHERE owner_id=? AND account_id=? AND order_no=?`, status, message, string(only), string(snapshot), a.OwnerID, a.AccountID, order)
	return err
}
