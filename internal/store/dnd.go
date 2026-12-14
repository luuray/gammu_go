package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/luuray/gammu_go/internal/config"
)

// A temporary interval may coexist with the YAML defaults without pinning
// a copy of them as a permanent Telegram override.
type DNDOverride struct {
	Config *config.DNDConfig `json:"config,omitempty"`
	Until  time.Time         `json:"until"`
}

func (s *MySQLStore) LoadDND(ctx context.Context) (DNDOverride, error) {
	var v DNDOverride
	err := s.withRetry(ctx, "load_dnd", func() error {
		var raw []byte
		err := s.db.QueryRowContext(ctx, `SELECT settings FROM telegram_dnd_settings WHERE id=1`).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, &v)
	})
	return v, err
}

func (s *MySQLStore) SaveDND(ctx context.Context, v DNDOverride) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.withRetry(ctx, "save_dnd", func() error {
		if v.Config == nil && v.Until.IsZero() {
			_, err := s.db.ExecContext(ctx, `DELETE FROM telegram_dnd_settings WHERE id=1`)
			return err
		}
		_, err := s.db.ExecContext(ctx, `INSERT INTO telegram_dnd_settings (id, settings) VALUES (1, ?)
			ON DUPLICATE KEY UPDATE settings=VALUES(settings)`, raw)
		return err
	})
}

func (s *MySQLStore) HoldNotification(ctx context.Context, id int64, mode string, now time.Time) error {
	return s.withRetry(ctx, "hold_notification", func() error {
		_, err := s.db.ExecContext(ctx, `INSERT INTO telegram_dnd_hold (queue_id, mode, held_at)
			VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE queue_id=VALUES(queue_id)`, id, mode, now.Unix())
		return err
	})
}

// Drop only the notification, never its Gammu inbox rows or SMS receipts.
func (s *MySQLStore) IgnoreNotification(ctx context.Context, id int64) error {
	return s.withRetry(ctx, "ignore_notification", func() error {
		_, err := s.db.ExecContext(ctx, `DELETE q, p, d FROM telegram_notify_queue q
			LEFT JOIN telegram_notify_parts p ON p.queue_id=q.id
			LEFT JOIN telegram_notify_delivery d ON d.queue_id=q.id
			WHERE q.id=? AND q.status='pending'`, id)
		return err
	})
}

func (s *MySQLStore) DNDCounts(ctx context.Context) (sms, system int, err error) {
	err = s.withRetry(ctx, "dnd_counts", func() error {
		return s.db.QueryRowContext(ctx, `SELECT COUNT(IF(q.event_type='sms',1,NULL)), COUNT(IF(q.event_type<>'sms',1,NULL))
			FROM telegram_dnd_hold h JOIN telegram_notify_queue q ON q.id=h.queue_id`).Scan(&sms, &system)
	})
	return
}

// Freeze membership and the exact plain-text payload before the first send.
// The first original queue ID owns the normal per-chat chunk checkpoints.
func (s *MySQLStore) FreezeDigest(ctx context.Context, ids []int64, summary string) error {
	if len(ids) == 0 || summary == "" {
		return fmt.Errorf("empty digest")
	}
	args := []any{ids[0], ids[0], summary}
	for _, id := range ids {
		args = append(args, id)
	}
	query := `UPDATE telegram_dnd_hold SET batch_id=?, summary=IF(queue_id=?, ?, NULL)
		WHERE mode='digest' AND batch_id=0 AND queue_id IN (` + strings.Repeat("?,", len(ids)-1) + `?)`
	return s.withRetry(ctx, "freeze_digest", func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != int64(len(ids)) {
			return fmt.Errorf("digest membership changed; reload queue")
		}
		return tx.Commit()
	})
}

// FinishHeld completes a deferred task or every original in a frozen digest.
// A permanent failure never marks the underlying SMS as processed.
func (s *MySQLStore) FinishHeld(ctx context.Context, id int64, failure string) error {
	return s.withRetry(ctx, "finish_held", func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		const members = ` JOIN telegram_dnd_hold h ON h.queue_id=q.id `
		const where = ` WHERE h.queue_id=? OR h.batch_id=?`
		if failure == "" && s.markInboxProcessedOnPush {
			_, err = tx.ExecContext(ctx, `UPDATE inbox SET Processed='true' WHERE ID IN (
				SELECT q.inbox_id FROM telegram_notify_queue q`+members+where+`
				UNION SELECT p.inbox_id FROM telegram_notify_parts p JOIN telegram_dnd_hold h ON h.queue_id=p.queue_id`+where+`)`,
				id, id, id, id)
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE telegram_notify_queue q`+members+`
			SET q.status=IF(?='', 'sent','failed'), q.last_error=NULLIF(?,''), q.retry_count=q.retry_count+IF(?='',0,1)`+where,
			failure, failure, failure, id, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_dnd_hold WHERE queue_id=? OR batch_id=?`, id, id); err != nil {
			return err
		}
		return tx.Commit()
	})
}
