package scheduler

import (
	"context"
	"time"
)

const taskLogKinds = `'scheduled_rate','scheduled_polish','polish','scheduled_redelivery','redelivery','scheduled_red_flower','red_flower','scheduled_login_renew','login_renew','scheduled_api_cookie_renew','api_cookie_renew','listing_monitor_run'`

func (e *Engine) logRetention(ctx context.Context, _ map[string]any) error {
	cutoff := time.Now().UTC().AddDate(0, 0, -10).Format("2006-01-02 15:04:05")
	var total int64
	for {
		result, err := e.db.ExecContext(ctx, `DELETE FROM event_logs WHERE id IN (SELECT id FROM event_logs INDEXED BY idx_events_task_retention WHERE kind IN (`+taskLogKinds+`) AND created_at<? ORDER BY created_at,id LIMIT 500)`, cutoff)
		if err != nil {
			return err
		}
		deleted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		total += deleted
		if deleted < 500 {
			break
		}
		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	e.log.Info("task log retention completed", "deleted", total, "retention_days", 10)
	return nil
}
