package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/luuray/gammu_go/internal/config"
)

const (
	EventTypeSMS         = "sms"
	EventTypeDeviceAlert = "device_alert"

	NotifyStatusPending = "pending"
	NotifyStatusSent    = "sent"
	NotifyStatusFailed  = "failed"

	clientName = "gammu-smsd-go"
)

// SMSPartRecord represents one raw PDU segment of an SMS message (used in raw_parts mode).
type SMSPartRecord struct {
	ReceivingTime time.Time
	SenderNumber  string
	SMSCNumber    string
	Coding        string
	UDH           []byte
	Class         int
	TextDecoded   string
}

// IncomingSMSRecord holds a complete (or timeout-flushed) SMS ready to persist into MySQL.
type IncomingSMSRecord struct {
	PhoneID       string
	DeviceLabel   string
	DevicePort    string
	SIMICCID      string
	SIMNumber     string
	IMEI          string
	SenderNumber  string
	SMSCNumber    string
	ReceivingTime time.Time
	Coding        string
	Class         int
	FullText      string
	PartInfo      string // e.g. "1/1", "3/3", "2/3 (incomplete timeout)"
	Parts         []SMSPartRecord
	EnqueuePush   bool
}

// PhoneStatus represents a modem heartbeat snapshot compatible with Gammu's `phones` table.
type PhoneStatus struct {
	PhoneID        string
	IMEI           string
	IMSI           string
	NetCode        string
	NetName        string
	Battery        int
	Signal         int
	TimeoutSeconds int
}

// DeviceAlertRecord represents a TTY lifecycle notification (startup missing / runtime disconnect / recovery).
type DeviceAlertRecord struct {
	PhoneID     string
	DeviceLabel string
	DevicePort  string
	AlertTime   time.Time
	Content     string
}

// NotificationTask is a queued row from `telegram_notify_queue`.
type NotificationTask struct {
	ID            int64
	EventType     string
	InboxID       int64
	PhoneID       string
	DeviceLabel   string
	DevicePort    string
	SIMICCID      string
	SIMNumber     string
	SenderNumber  string
	SMSCNumber    string
	ReceivingTime time.Time
	Content       string
	PartInfo      string
	RetryCount    int
}

// SIMAliasRecord persists a user-defined shortcut alias bound to a physical SIM card key.
type SIMAliasRecord struct {
	SIMKey      string
	Alias       string
	Label       string
	ICCID       string
	PhoneNumber string
}

// SentSMSRecord represents an outbound SMS archive entry for Gammu's `sentitems` table.
type SentSMSRecord struct {
	PhoneID           string
	IMEI              string
	DestinationNumber string
	SMSCNumber        string
	Coding            string
	Class             int
	TextDecoded       string
	PartsCount        int
	TPMR              int
	Success           bool
	StatusError       int
	CreatorID         string
	SentAt            time.Time
}

// QueueStats summarizes the current row counts in `telegram_notify_queue`.
type QueueStats struct {
	Pending int
	Sent    int
	Failed  int
}

// Store defines the persistence operations required by TTY workers and the Telegram dispatcher.
type Store interface {
	SaveIncomingSMS(ctx context.Context, rec IncomingSMSRecord) (inboxID int64, queueID int64, err error)
	RecordSentSMS(ctx context.Context, rec SentSMSRecord) error
	UpsertPhoneOnline(ctx context.Context, st PhoneStatus) error
	MarkPhoneOffline(ctx context.Context, phoneID, imei string) error
	EnqueueDeviceAlert(ctx context.Context, alert DeviceAlertRecord) (int64, error)
	FetchPendingNotifications(ctx context.Context, limit int) ([]NotificationTask, error)
	MarkNotificationSent(ctx context.Context, queueID, inboxID int64) error
	MarkNotificationRetry(ctx context.Context, queueID int64, nextRetryAt time.Time, lastErr string, markFailed bool) error
	GetQueueStats(ctx context.Context) (QueueStats, error)
	UpsertSIMAlias(ctx context.Context, rec SIMAliasRecord) error
	ListSIMAliases(ctx context.Context) ([]SIMAliasRecord, error)
	Close() error
}

// MySQLStore implements Store backed by a Gammu-compatible MySQL database.
type MySQLStore struct {
	db                       *sql.DB
	inboxStorageMode         string
	markInboxProcessedOnPush bool
}

// OpenMySQL connects to MySQL with retry support, configures pooling, and runs optional AutoMigrate.
func OpenMySQL(ctx context.Context, cfg config.MySQLConfig) (*MySQLStore, error) {
	db, err := sql.Open("mysql", cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(5 * time.Minute)

	var lastPingErr error
	attempts := cfg.ConnectRetries
	if attempts <= 0 {
		attempts = 1
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		lastPingErr = db.PingContext(pingCtx)
		cancel()
		if lastPingErr == nil {
			break
		}
		if attempt < attempts {
			select {
			case <-ctx.Done():
				_ = db.Close()
				return nil, fmt.Errorf("mysql connect canceled: %w", ctx.Err())
			case <-time.After(cfg.ConnectRetryInterval):
			}
		}
	}
	if lastPingErr != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping mysql after %d attempt(s): %w", attempts, lastPingErr)
	}

	if cfg.AutoMigrateEnabled() {
		if err := AutoMigrate(ctx, db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	return NewMySQLStore(db, cfg.InboxStorageMode, cfg.MarkInboxProcessedOnPush), nil
}

// NewMySQLStore constructs a MySQLStore around an existing *sql.DB (useful for testing).
func NewMySQLStore(db *sql.DB, inboxStorageMode string, markInboxProcessedOnPush bool) *MySQLStore {
	if inboxStorageMode == "" {
		inboxStorageMode = config.InboxModeMerged
	}
	return &MySQLStore{
		db:                       db,
		inboxStorageMode:         inboxStorageMode,
		markInboxProcessedOnPush: markInboxProcessedOnPush,
	}
}

// Close releases the underlying MySQL connection pool.
func (s *MySQLStore) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SaveIncomingSMS persists an SMS into Gammu's `inbox` table, increments `phones.Received`,
// and optionally inserts a `telegram_notify_queue` task inside a single atomic transaction.
func (s *MySQLStore) SaveIncomingSMS(ctx context.Context, rec IncomingSMSRecord) (int64, int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	const insertInboxSQL = `INSERT INTO inbox (ReceivingDateTime, Text, SenderNumber, Coding, SMSCNumber, UDH, Class, TextDecoded, RecipientID) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

	recvTime := rec.ReceivingTime
	if recvTime.IsZero() {
		recvTime = time.Now()
	}

	var primaryInboxID int64
	if s.inboxStorageMode == config.InboxModeRawParts && len(rec.Parts) > 0 {
		for idx, part := range rec.Parts {
			pTime := part.ReceivingTime
			if pTime.IsZero() {
				pTime = recvTime
			}
			coding := NormalizeGammuCoding(part.Coding, part.TextDecoded)
			res, err := tx.ExecContext(ctx, insertInboxSQL,
				pTime,
				EncodeUCS2Hex(part.TextDecoded),
				truncateStr(part.SenderNumber, 20),
				coding,
				truncateStr(part.SMSCNumber, 20),
				EncodeUDHHex(part.UDH),
				part.Class,
				part.TextDecoded,
				rec.PhoneID,
			)
			if err != nil {
				return 0, 0, fmt.Errorf("insert inbox part %d: %w", idx+1, err)
			}
			if idx == 0 {
				primaryInboxID, err = res.LastInsertId()
				if err != nil {
					return 0, 0, fmt.Errorf("get inbox last insert id: %w", err)
				}
			}
		}
	} else {
		coding := NormalizeGammuCoding(rec.Coding, rec.FullText)
		res, err := tx.ExecContext(ctx, insertInboxSQL,
			recvTime,
			EncodeUCS2Hex(rec.FullText),
			truncateStr(rec.SenderNumber, 20),
			coding,
			truncateStr(rec.SMSCNumber, 20),
			"",
			rec.Class,
			rec.FullText,
			rec.PhoneID,
		)
		if err != nil {
			return 0, 0, fmt.Errorf("insert inbox merged: %w", err)
		}
		primaryInboxID, err = res.LastInsertId()
		if err != nil {
			return 0, 0, fmt.Errorf("get inbox last insert id: %w", err)
		}
	}

	if rec.IMEI != "" || rec.PhoneID != "" {
		phoneKey := PhoneKey(rec.PhoneID, rec.IMEI)
		if _, err := tx.ExecContext(ctx, `UPDATE phones SET Received = Received + 1, UpdatedInDB = NOW() WHERE IMEI = ?`, phoneKey); err != nil {
			return 0, 0, fmt.Errorf("increment phones.Received: %w", err)
		}
	}

	var queueID int64
	if rec.EnqueuePush {
		partInfo := rec.PartInfo
		if partInfo == "" {
			partInfo = "1/1"
		}
		const insertQueueSQL = `INSERT INTO telegram_notify_queue (event_type, inbox_id, phone_id, device_label, device_port, sim_iccid, sim_number, sender_number, smsc_number, receiving_time, content, part_info, status, retry_count, next_retry_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', 0, NOW())`
		qRes, err := tx.ExecContext(ctx, insertQueueSQL,
			EventTypeSMS,
			primaryInboxID,
			truncateStr(rec.PhoneID, 64),
			truncateStr(rec.DeviceLabel, 128),
			truncateStr(rec.DevicePort, 128),
			truncateStr(rec.SIMICCID, 32),
			truncateStr(rec.SIMNumber, 32),
			truncateStr(rec.SenderNumber, 32),
			truncateStr(rec.SMSCNumber, 32),
			recvTime,
			rec.FullText,
			truncateStr(partInfo, 32),
		)
		if err != nil {
			return 0, 0, fmt.Errorf("insert telegram_notify_queue: %w", err)
		}
		queueID, err = qRes.LastInsertId()
		if err != nil {
			return 0, 0, fmt.Errorf("get queue last insert id: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit incoming sms tx: %w", err)
	}
	return primaryInboxID, queueID, nil
}

// UpsertPhoneOnline updates Gammu's `phones` table when a TTY modem connects or sends a heartbeat.
func (s *MySQLStore) UpsertPhoneOnline(ctx context.Context, st PhoneStatus) error {
	timeoutSec := st.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 90
	}
	netCode := st.NetCode
	if netCode == "" {
		netCode = "UNKNOWN"
	}
	netName := st.NetName
	if netName == "" {
		netName = "UNKNOWN"
	}
	phoneKey := PhoneKey(st.PhoneID, st.IMEI)

	const upsertPhoneSQL = `
INSERT INTO phones (ID, UpdatedInDB, InsertIntoDB, TimeOut, Send, Receive, IMEI, IMSI, NetCode, NetName, Client, Battery, ` + "`Signal`" + `, Sent, Received)
VALUES (?, NOW(), NOW(), DATE_ADD(NOW(), INTERVAL ? SECOND), 'no', 'yes', ?, ?, ?, ?, ?, ?, ?, 0, 0)
ON DUPLICATE KEY UPDATE
	ID = VALUES(ID),
	UpdatedInDB = NOW(),
	TimeOut = VALUES(TimeOut),
	Receive = 'yes',
	IMSI = VALUES(IMSI),
	NetCode = VALUES(NetCode),
	NetName = VALUES(NetName),
	Client = VALUES(Client),
	Battery = VALUES(Battery),
	` + "`Signal`" + ` = VALUES(` + "`Signal`" + `)`

	_, err := s.db.ExecContext(ctx, upsertPhoneSQL,
		st.PhoneID,
		timeoutSec,
		phoneKey,
		truncateStr(st.IMSI, 35),
		truncateStr(netCode, 10),
		truncateStr(netName, 35),
		clientName,
		st.Battery,
		st.Signal,
	)
	if err != nil {
		return fmt.Errorf("upsert phones online (%s): %w", st.PhoneID, err)
	}
	return nil
}

// MarkPhoneOffline updates Gammu's `phones` table to reflect a disconnected TTY modem.
func (s *MySQLStore) MarkPhoneOffline(ctx context.Context, phoneID, imei string) error {
	phoneKey := PhoneKey(phoneID, imei)
	_, err := s.db.ExecContext(ctx,
		`UPDATE phones SET Receive = 'no', `+"`Signal`"+` = -1, TimeOut = NOW(), UpdatedInDB = NOW() WHERE IMEI = ?`,
		phoneKey,
	)
	if err != nil {
		return fmt.Errorf("mark phone offline (%s): %w", phoneID, err)
	}
	return nil
}

// EnqueueDeviceAlert persists a TTY operational alert (startup degraded / disconnect / recovery)
// into telegram_notify_queue so it is delivered reliably with retry support.
func (s *MySQLStore) EnqueueDeviceAlert(ctx context.Context, alert DeviceAlertRecord) (int64, error) {
	t := alert.AlertTime
	if t.IsZero() {
		t = time.Now()
	}
	const insertAlertSQL = `INSERT INTO telegram_notify_queue (event_type, inbox_id, phone_id, device_label, device_port, sender_number, smsc_number, receiving_time, content, part_info, status, retry_count, next_retry_at) VALUES (?, 0, ?, ?, ?, '', '', ?, ?, '', 'pending', 0, NOW())`
	res, err := s.db.ExecContext(ctx, insertAlertSQL,
		EventTypeDeviceAlert,
		truncateStr(alert.PhoneID, 64),
		truncateStr(alert.DeviceLabel, 128),
		truncateStr(alert.DevicePort, 128),
		t,
		alert.Content,
	)
	if err != nil {
		return 0, fmt.Errorf("enqueue device alert: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("get device alert id: %w", err)
	}
	return id, nil
}

// FetchPendingNotifications retrieves due pending Telegram notification tasks ordered by ID.
func (s *MySQLStore) FetchPendingNotifications(ctx context.Context, limit int) ([]NotificationTask, error) {
	if limit <= 0 {
		limit = 20
	}
	const querySQL = `
SELECT id, event_type, inbox_id, phone_id, device_label, device_port, sim_iccid, sim_number, sender_number, smsc_number, receiving_time, content, part_info, retry_count
FROM telegram_notify_queue
WHERE status = 'pending' AND next_retry_at <= NOW()
ORDER BY id ASC
LIMIT ?`

	rows, err := s.db.QueryContext(ctx, querySQL, limit)
	if err != nil {
		return nil, fmt.Errorf("query pending notifications: %w", err)
	}
	defer rows.Close()

	var tasks []NotificationTask
	for rows.Next() {
		var t NotificationTask
		if err := rows.Scan(
			&t.ID,
			&t.EventType,
			&t.InboxID,
			&t.PhoneID,
			&t.DeviceLabel,
			&t.DevicePort,
			&t.SIMICCID,
			&t.SIMNumber,
			&t.SenderNumber,
			&t.SMSCNumber,
			&t.ReceivingTime,
			&t.Content,
			&t.PartInfo,
			&t.RetryCount,
		); err != nil {
			return nil, fmt.Errorf("scan notification task: %w", err)
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate notification tasks: %w", err)
	}
	return tasks, nil
}

// MarkNotificationSent marks a notification task as sent and optionally updates Gammu's inbox.Processed.
func (s *MySQLStore) MarkNotificationSent(ctx context.Context, queueID, inboxID int64) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE telegram_notify_queue SET status = 'sent', last_error = NULL WHERE id = ?`,
		queueID,
	); err != nil {
		return fmt.Errorf("mark notification %d sent: %w", queueID, err)
	}

	if s.markInboxProcessedOnPush && inboxID > 0 {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE inbox SET Processed = 'true' WHERE ID = ?`,
			inboxID,
		); err != nil {
			return fmt.Errorf("mark inbox %d processed: %w", inboxID, err)
		}
	}
	return nil
}

// MarkNotificationRetry updates retry count and next retry time, or transitions status to 'failed'.
func (s *MySQLStore) MarkNotificationRetry(ctx context.Context, queueID int64, nextRetryAt time.Time, lastErr string, markFailed bool) error {
	status := NotifyStatusPending
	if markFailed {
		status = NotifyStatusFailed
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE telegram_notify_queue SET status = ?, retry_count = retry_count + 1, next_retry_at = ?, last_error = ? WHERE id = ?`,
		status,
		nextRetryAt,
		lastErr,
		queueID,
	)
	if err != nil {
		return fmt.Errorf("update notification %d retry state: %w", queueID, err)
	}
	return nil
}

// RecordSentSMS writes an outbound SMS into Gammu's `sentitems` table and increments `phones.Sent`.
func (s *MySQLStore) RecordSentSMS(ctx context.Context, rec SentSMSRecord) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin sentitems tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var nextID int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(ID), 0) + 1 FROM sentitems FOR UPDATE`).Scan(&nextID); err != nil {
		return fmt.Errorf("allocate sentitems ID: %w", err)
	}

	sentAt := rec.SentAt
	if sentAt.IsZero() {
		sentAt = time.Now()
	}
	status := "SendingOKNoReport"
	if !rec.Success {
		status = "SendingError"
	}
	coding := NormalizeGammuCoding(rec.Coding, rec.TextDecoded)
	cls := rec.Class
	if cls == 0 {
		cls = -1
	}

	const insertSentSQL = `
INSERT INTO sentitems (SendingDateTime, Text, DestinationNumber, Coding, UDH, SMSCNumber, Class, TextDecoded, ID, SenderID, SequencePosition, Status, StatusError, TPMR, RelativeValidity, CreatorID)
VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, 1, ?, ?, ?, -1, ?)`

	if _, err := tx.ExecContext(ctx, insertSentSQL,
		sentAt,
		EncodeUCS2Hex(rec.TextDecoded),
		truncateStr(rec.DestinationNumber, 20),
		coding,
		truncateStr(rec.SMSCNumber, 20),
		cls,
		rec.TextDecoded,
		nextID,
		truncateStr(rec.PhoneID, 255),
		status,
		rec.StatusError,
		rec.TPMR,
		rec.CreatorID,
	); err != nil {
		return fmt.Errorf("insert sentitems: %w", err)
	}

	if rec.Success && (rec.IMEI != "" || rec.PhoneID != "") {
		phoneKey := PhoneKey(rec.PhoneID, rec.IMEI)
		if _, err := tx.ExecContext(ctx, `UPDATE phones SET Sent = Sent + 1, UpdatedInDB = NOW() WHERE IMEI = ?`, phoneKey); err != nil {
			return fmt.Errorf("increment phones.Sent: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit sentitems tx: %w", err)
	}
	return nil
}

// GetQueueStats returns counts of pending, sent, and failed rows in `telegram_notify_queue`.
func (s *MySQLStore) GetQueueStats(ctx context.Context) (QueueStats, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM telegram_notify_queue GROUP BY status`)
	if err != nil {
		return QueueStats{}, fmt.Errorf("query telegram queue stats: %w", err)
	}
	defer rows.Close()

	var stats QueueStats
	for rows.Next() {
		var status string
		var cnt int
		if err := rows.Scan(&status, &cnt); err != nil {
			return QueueStats{}, fmt.Errorf("scan queue stats: %w", err)
		}
		switch status {
		case NotifyStatusPending:
			stats.Pending = cnt
		case NotifyStatusSent:
			stats.Sent = cnt
		case NotifyStatusFailed:
			stats.Failed = cnt
		}
	}
	if err := rows.Err(); err != nil {
		return QueueStats{}, fmt.Errorf("iterate queue stats: %w", err)
	}
	return stats, nil
}

// UpsertSIMAlias stores or updates a runtime alias bound to a physical SIM card key.
// Any prior binding using the same alias (case-insensitively) on another SIM is replaced atomically.
func (s *MySQLStore) UpsertSIMAlias(ctx context.Context, rec SIMAliasRecord) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin sim alias tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_sim_aliases WHERE LOWER(alias) = LOWER(?) AND sim_key <> ?`, rec.Alias, rec.SIMKey); err != nil {
		return fmt.Errorf("clear conflicting sim alias: %w", err)
	}

	const upsertSQL = `
INSERT INTO telegram_sim_aliases (sim_key, alias, label, iccid, phone_number)
VALUES (?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
	alias = VALUES(alias),
	label = VALUES(label),
	iccid = VALUES(iccid),
	phone_number = VALUES(phone_number)`

	if _, err := tx.ExecContext(ctx, upsertSQL,
		truncateStr(rec.SIMKey, 64),
		truncateStr(rec.Alias, 64),
		truncateStr(rec.Label, 128),
		truncateStr(rec.ICCID, 32),
		truncateStr(rec.PhoneNumber, 32),
	); err != nil {
		return fmt.Errorf("upsert sim alias: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit sim alias tx: %w", err)
	}
	return nil
}

// ListSIMAliases loads all runtime SIM aliases persisted in MySQL.
func (s *MySQLStore) ListSIMAliases(ctx context.Context) ([]SIMAliasRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sim_key, alias, label, iccid, phone_number FROM telegram_sim_aliases ORDER BY sim_key ASC`)
	if err != nil {
		return nil, fmt.Errorf("list sim aliases: %w", err)
	}
	defer rows.Close()

	var out []SIMAliasRecord
	for rows.Next() {
		var r SIMAliasRecord
		if err := rows.Scan(&r.SIMKey, &r.Alias, &r.Label, &r.ICCID, &r.PhoneNumber); err != nil {
			return nil, fmt.Errorf("scan sim alias: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sim aliases: %w", err)
	}
	return out, nil
}
