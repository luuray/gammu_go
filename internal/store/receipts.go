package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"

	mysqldriver "github.com/go-sql-driver/mysql"
)

// PartKey identifies the contents of one physical SMS slot, not just its number.
type PartKey [sha256.Size]byte

// A previous attempt committed, possibly without sending us the COMMIT reply.
// Roll back the whole group and reconcile individual parts on the next poll.
var ErrAlreadyStored = errors.New("SMS part already committed")

func claimParts(ctx context.Context, tx *sql.Tx, simKey string, keys []PartKey) error {
	for _, key := range keys {
		_, err := tx.ExecContext(ctx, `INSERT INTO sms_part_receipts (sim_key, part_key) VALUES (?, ?)`, simKey, key[:])
		if err != nil {
			var dbErr *mysqldriver.MySQLError
			if errors.As(err, &dbErr) && dbErr.Number == 1062 {
				return ErrAlreadyStored
			}
			return fmt.Errorf("record SMS part: %w", err)
		}
	}
	return nil
}

func (s *MySQLStore) ListSMSReceipts(ctx context.Context, simKey string) (map[PartKey]bool, error) {
	var committed map[PartKey]bool
	err := s.withRetry(ctx, "list_sms_receipts", func() error {
		rows, err := s.db.QueryContext(ctx, `SELECT part_key FROM sms_part_receipts WHERE sim_key = ?`, simKey)
		if err != nil {
			return err
		}
		defer rows.Close()
		committed = make(map[PartKey]bool)
		for rows.Next() {
			var key []byte
			if err := rows.Scan(&key); err != nil {
				return err
			}
			if len(key) != sha256.Size {
				return fmt.Errorf("invalid SMS receipt length %d", len(key))
			}
			committed[PartKey(key)] = true
		}
		return rows.Err()
	})
	return committed, err
}

func (s *MySQLStore) ForgetSMSReceipts(ctx context.Context, simKey string, keys []PartKey) error {
	return s.withRetry(ctx, "forget_sms_receipts", func() error {
		for _, key := range keys {
			if _, err := s.db.ExecContext(ctx, `DELETE FROM sms_part_receipts WHERE sim_key = ? AND part_key = ?`, simKey, key[:]); err != nil {
				return err
			}
		}
		return nil
	})
}
