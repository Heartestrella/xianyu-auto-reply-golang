package xianyu

import (
	"context"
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
	if _, err = tx.ExecContext(ctx, `UPDATE cards SET data=json_set(data,'$.delivery_count',COALESCE(json_extract(data,'$.delivery_count'),0)+COALESCE((SELECT json_extract(data,'$.delivery_result.quantity_prepared') FROM xy_orders WHERE owner_id=? AND account_id=? AND order_no=?),1)),updated_at=CURRENT_TIMESTAMP WHERE id=? AND user_id=?`, a.OwnerID, a.AccountID, order, card.ID, a.OwnerID); err != nil {
		return err
	}
	return tx.Commit()
}
