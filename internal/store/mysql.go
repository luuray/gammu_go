package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/luuray/gammu_go/internal/config"
)

const (
	EventTypeSMS         = "sms"
	EventTypeDeviceAlert = "device_alert"
	EventTypeDBAlert     = "database_alert"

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
	SIMKey        string
	PartKeys      []PartKey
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
	Delivered     map[string]int // Number of acknowledged chunks by Telegram chat ID
	HoldMode      string
	HeldAt        int64 // Unix seconds, independent of MySQL session time zone
	Summary       string
	Silent        bool
	Force         bool // Explicit /dnd flush, for this delivery attempt only.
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

// DBHealthSnapshot reports the current MySQL connection and reconnect state.
type DBHealthSnapshot struct {
	Online         bool
	Migrated       bool
	ConnectedSince time.Time
	LastError      string
	ReconnectCount int
}

// Store defines the persistence operations required by TTY workers and the controller.
type Store interface {
	SaveIncomingSMS(ctx context.Context, rec IncomingSMSRecord) (inboxID int64, queueID int64, err error)
	ListSMSReceipts(ctx context.Context, simKey string) (map[PartKey]bool, error)
	ForgetSMSReceipts(ctx context.Context, simKey string, keys []PartKey) error
	RecordSentSMS(ctx context.Context, rec SentSMSRecord) error
	UpsertPhoneOnline(ctx context.Context, st PhoneStatus) error
	MarkPhoneOffline(ctx context.Context, phoneID, imei string) error
	EnqueueDeviceAlert(ctx context.Context, alert DeviceAlertRecord) (int64, error)
	GetQueueStats(ctx context.Context) (QueueStats, error)
	UpsertSIMAlias(ctx context.Context, rec SIMAliasRecord) error
	ListSIMAliases(ctx context.Context) ([]SIMAliasRecord, error)
	DBHealth() DBHealthSnapshot
	Close() error
}

// MySQLStore implements Store backed by a Gammu-compatible MySQL database with
// socket liveness checks, dead-pool eviction, per-operation transient retry,
// degraded startup tolerance, and background automatic reconnection.
type MySQLStore struct {
	db                       *sql.DB
	inboxStorageMode         string
	markInboxProcessedOnPush bool
	maxIdleConns             int
	opRetries                int
	opRetryBaseDelay         time.Duration
	healthInterval           time.Duration
	autoMigrate              bool

	logger *slog.Logger

	mu            sync.RWMutex
	health        DBHealthSnapshot
	onReconnected func(ctx context.Context)
	onStateChange func(online bool, reason string)
	evictIdleFn   func()

	reconnectWakeCh chan struct{}
	monitorWG       sync.WaitGroup
}

// normalizeMySQLDSN injects safe default TCP dial/read/write timeouts and CheckConnLiveness
// into a go-sql-driver/mysql DSN when the caller has not explicitly specified them,
// preventing dead half-open sockets from hanging queries indefinitely.
func normalizeMySQLDSN(raw string) string {
	parsed, err := mysqldriver.ParseDSN(raw)
	if err != nil {
		return raw
	}
	if parsed.Timeout == 0 {
		parsed.Timeout = 5 * time.Second
	}
	if parsed.ReadTimeout == 0 {
		parsed.ReadTimeout = 15 * time.Second
	}
	if parsed.WriteTimeout == 0 {
		parsed.WriteTimeout = 15 * time.Second
	}
	parsed.CheckConnLiveness = true
	// The notification queue scans DATETIME directly into time.Time.
	parsed.ParseTime = true
	return parsed.FormatDSN()
}

// PingMySQL checks credentials and connectivity without running schema migrations.
func PingMySQL(ctx context.Context, dsn string) error {
	db, err := sql.Open("mysql", normalizeMySQLDSN(dsn))
	if err != nil {
		return err
	}
	defer db.Close()
	return db.PingContext(ctx)
}

// OpenMySQL initializes the MySQL connection pool and probes connectivity.
// If MySQL is unreachable at startup, OpenMySQL does NOT fail hard: it returns a degraded
// MySQLStore that will automatically reconnect and run lazy AutoMigrate via StartMonitor(ctx),
// while TTY workers safely keep incoming SMS on SIM cards until MySQL recovers.
func OpenMySQL(ctx context.Context, cfg config.MySQLConfig) (*MySQLStore, error) {
	dsn := normalizeMySQLDSN(cfg.DSN)
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	if cfg.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	} else {
		db.SetConnMaxLifetime(5 * time.Minute)
	}
	if cfg.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	} else {
		db.SetConnMaxIdleTime(2 * time.Minute)
	}

	st := NewMySQLStore(db, cfg.InboxStorageMode, cfg.MarkInboxProcessedOnPush)
	st.maxIdleConns = cfg.MaxIdleConns
	if cfg.OpRetries > 0 {
		st.opRetries = cfg.OpRetries
	}
	if cfg.HealthCheckInterval > 0 {
		st.healthInterval = cfg.HealthCheckInterval
	}
	st.autoMigrate = cfg.AutoMigrateEnabled()

	var lastPingErr error
	attempts := cfg.ConnectRetries
	if attempts <= 0 {
		attempts = 1
	}
	retryWait := cfg.ConnectRetryInterval
	if retryWait <= 0 {
		retryWait = 3 * time.Second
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
			case <-time.After(retryWait):
			}
		}
	}

	if lastPingErr != nil {
		// Enter degraded boot mode instead of crashing the daemon; background monitor will reconnect.
		st.mu.Lock()
		st.health = DBHealthSnapshot{
			Online:    false,
			Migrated:  !st.autoMigrate,
			LastError: lastPingErr.Error(),
		}
		st.mu.Unlock()
		return st, nil
	}

	if st.autoMigrate {
		if err := AutoMigrate(ctx, db); err != nil {
			if isRetriableDBError(err) {
				st.mu.Lock()
				st.health = DBHealthSnapshot{
					Online:    false,
					Migrated:  false,
					LastError: err.Error(),
				}
				st.mu.Unlock()
				return st, nil
			}
			// Non-retriable schema/privilege error while MySQL is reachable should surface immediately.
			_ = db.Close()
			return nil, err
		}
	}

	st.mu.Lock()
	st.health = DBHealthSnapshot{
		Online:         true,
		Migrated:       true,
		ConnectedSince: time.Now(),
	}
	st.mu.Unlock()
	return st, nil
}

// NewMySQLStore constructs a MySQLStore around an existing *sql.DB (useful for testing).
func NewMySQLStore(db *sql.DB, inboxStorageMode string, markInboxProcessedOnPush bool) *MySQLStore {
	if inboxStorageMode == "" {
		inboxStorageMode = config.InboxModeMerged
	}
	st := &MySQLStore{
		db:                       db,
		inboxStorageMode:         inboxStorageMode,
		markInboxProcessedOnPush: markInboxProcessedOnPush,
		maxIdleConns:             5,
		opRetries:                3,
		opRetryBaseDelay:         150 * time.Millisecond,
		healthInterval:           15 * time.Second,
		logger:                   slog.Default(),
		health: DBHealthSnapshot{
			Online:         true,
			Migrated:       true,
			ConnectedSince: time.Now(),
		},
		reconnectWakeCh: make(chan struct{}, 1),
	}
	st.evictIdleFn = st.defaultEvictIdleConns
	return st
}

// SetLogger configures the structured logger used by retry and background reconnect logs.
func (s *MySQLStore) SetLogger(l *slog.Logger) {
	if l == nil {
		return
	}
	s.mu.Lock()
	s.logger = l
	s.mu.Unlock()
}

// SetHooks registers optional callbacks invoked on MySQL reconnect recovery and online/offline transitions.
func (s *MySQLStore) SetHooks(onReconnected func(ctx context.Context), onStateChange func(online bool, reason string)) {
	s.mu.Lock()
	s.onReconnected = onReconnected
	s.onStateChange = onStateChange
	s.mu.Unlock()
}

// DBHealth returns a thread-safe snapshot of the current MySQL connection health.
func (s *MySQLStore) DBHealth() DBHealthSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.health
}

// StartMonitor launches a background goroutine that periodically verifies MySQL connectivity,
// evicts dead idle pool sockets on disconnect, runs lazy AutoMigrate if startup was degraded,
// and fires reconnect hooks as soon as MySQL comes back online.
func (s *MySQLStore) StartMonitor(ctx context.Context) {
	s.monitorWG.Add(1)
	go func() {
		defer s.monitorWG.Done()
		s.monitorLoop(ctx)
	}()
}

// Wait blocks until the background health monitor exits cleanly.
func (s *MySQLStore) Wait() {
	s.monitorWG.Wait()
}

func (s *MySQLStore) monitorLoop(ctx context.Context) {
	offlineBackoff := 2 * time.Second
	const maxOfflineBackoff = 30 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		wait := s.healthInterval
		if !s.DBHealth().Online {
			wait = offlineBackoff
		}
		if wait <= 0 {
			wait = 15 * time.Second
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.reconnectWakeCh:
			timer.Stop()
		case <-timer.C:
		}

		if ctx.Err() != nil {
			return
		}

		if s.probeAndHeal(ctx) {
			offlineBackoff = 2 * time.Second
		} else {
			offlineBackoff *= 2
			if offlineBackoff > maxOfflineBackoff {
				offlineBackoff = maxOfflineBackoff
			}
		}
	}
}

func (s *MySQLStore) probeAndHeal(ctx context.Context) bool {
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := s.db.PingContext(pingCtx)
	cancel()
	if err != nil {
		s.evictIdleConns()
		s.transitionOffline(err.Error())
		return false
	}

	// If startup occurred while MySQL was down, run AutoMigrate now before declaring online.
	s.mu.RLock()
	needMigrate := s.autoMigrate && !s.health.Migrated
	s.mu.RUnlock()

	if needMigrate {
		migCtx, migCancel := context.WithTimeout(ctx, 30*time.Second)
		migErr := AutoMigrate(migCtx, s.db)
		migCancel()
		if migErr != nil {
			s.evictIdleConns()
			s.transitionOffline(fmt.Sprintf("lazy auto-migrate failed: %v", migErr))
			return false
		}
		s.mu.Lock()
		s.health.Migrated = true
		s.mu.Unlock()
	}

	s.transitionOnline(ctx)
	return true
}

func (s *MySQLStore) transitionOffline(reason string) {
	s.mu.Lock()
	wasOnline := s.health.Online
	s.health.Online = false
	s.health.LastError = reason
	logger := s.logger
	onStateChange := s.onStateChange
	s.mu.Unlock()

	if wasOnline {
		logger.Error("MySQL connection lost; scheduling automatic background reconnect", "error", reason)
		if onStateChange != nil {
			go onStateChange(false, reason)
		}
	} else {
		logger.Warn("MySQL still unreachable, continuing reconnect attempts", "error", reason)
	}
}

func (s *MySQLStore) transitionOnline(ctx context.Context) {
	s.mu.Lock()
	wasOffline := !s.health.Online
	if wasOffline {
		s.health.Online = true
		s.health.ConnectedSince = time.Now()
		s.health.LastError = ""
		s.health.ReconnectCount++
	}
	reconnCount := s.health.ReconnectCount
	logger := s.logger
	onReconnected := s.onReconnected
	onStateChange := s.onStateChange
	s.mu.Unlock()

	if wasOffline {
		logger.Info("MySQL connection restored", "reconnect_count", reconnCount)
		if onReconnected != nil {
			onReconnected(ctx)
		}
		if onStateChange != nil {
			go onStateChange(true, "")
		}
	}
}

func (s *MySQLStore) wakeMonitor() {
	select {
	case s.reconnectWakeCh <- struct{}{}:
	default:
	}
}

// evictIdleConns synchronously closes all idle sockets in sql.DB's pool so subsequent
// operations dial fresh TCP connections instead of hitting multiple stale dead connections.
func (s *MySQLStore) evictIdleConns() {
	if s.evictIdleFn != nil {
		s.evictIdleFn()
	}
}

func (s *MySQLStore) defaultEvictIdleConns() {
	if s.db == nil {
		return
	}
	s.db.SetMaxIdleConns(0)
	s.db.SetMaxIdleConns(s.maxIdleConns)
}

func (s *MySQLStore) withRetry(ctx context.Context, op string, fn func() error) error {
	attempts := s.opRetries
	if attempts <= 0 {
		attempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		err := fn()
		if err == nil {
			// If a normal operation succeeded while marked offline (and already migrated), mark online immediately.
			s.mu.RLock()
			canRecover := !s.health.Online && s.health.Migrated
			s.mu.RUnlock()
			if canRecover {
				s.transitionOnline(ctx)
			}
			return nil
		}

		lastErr = err
		if ctx.Err() != nil || !isRetriableDBError(err) {
			return err
		}

		s.evictIdleConns()

		if attempt < attempts {
			delay := s.opRetryBaseDelay * time.Duration(attempt)
			s.mu.RLock()
			logger := s.logger
			s.mu.RUnlock()
			logger.Warn("transient MySQL error detected, evicted stale pool connections and retrying",
				"op", op,
				"attempt", attempt,
				"max_attempts", attempts,
				"retry_in", delay.String(),
				"error", err,
			)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}

	s.transitionOffline(lastErr.Error())
	s.wakeMonitor()
	return lastErr
}

// isRetriableDBError identifies transient network/connection/failover errors from MySQL
// where evicting idle connections and retrying the operation can recover seamlessly.
func isRetriableDBError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, mysqldriver.ErrInvalidConn) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var mysqlErr *mysqldriver.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case 1040, // ER_CON_COUNT_ERROR (too many connections)
			1042, // ER_BAD_HOST_ERROR
			1043, // ER_HANDSHAKE_ERROR
			1047, // ER_UNKNOWN_COM_ERROR / cluster not ready
			1053, // ER_SERVER_SHUTDOWN
			1158, // ER_NET_READ_ERROR
			1159, // ER_NET_READ_INTERRUPTED
			1160, // ER_NET_ERROR_ON_WRITE
			1161, // ER_NET_WRITE_INTERRUPTED
			1205, // ER_LOCK_WAIT_TIMEOUT
			1213, // ER_LOCK_DEADLOCK
			1290, // ER_OPTION_PREVENTS_STATEMENT (read-only failover)
			1836: // ER_READ_ONLY_MODE
			return true
		}
	}

	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"invalid connection",
		"bad connection",
		"broken pipe",
		"connection reset",
		"connection refused",
		"unexpected eof",
		"i/o timeout",
		"server has gone away",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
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
	var primaryInboxID, queueID int64
	err := s.withRetry(ctx, "save_incoming_sms", func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin tx: %w", err)
		}
		defer func() {
			_ = tx.Rollback()
		}()

		if err := claimParts(ctx, tx, rec.SIMKey, rec.PartKeys); err != nil {
			return err
		}

		const insertInboxSQL = `INSERT INTO inbox (ReceivingDateTime, Text, SenderNumber, Coding, SMSCNumber, UDH, Class, TextDecoded, RecipientID) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

		recvTime := rec.ReceivingTime
		if recvTime.IsZero() {
			recvTime = time.Now()
		}

		var localInboxID int64
		var additionalIDs []int64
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
					return fmt.Errorf("insert inbox part %d: %w", idx+1, err)
				}
				id, err := res.LastInsertId()
				if err != nil {
					return fmt.Errorf("get inbox last insert id: %w", err)
				}
				if idx == 0 {
					localInboxID = id
				} else {
					additionalIDs = append(additionalIDs, id)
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
				return fmt.Errorf("insert inbox merged: %w", err)
			}
			localInboxID, err = res.LastInsertId()
			if err != nil {
				return fmt.Errorf("get inbox last insert id: %w", err)
			}
		}

		if rec.IMEI != "" || rec.PhoneID != "" {
			phoneKey := PhoneKey(rec.PhoneID, rec.IMEI)
			if _, err := tx.ExecContext(ctx, `UPDATE phones SET Received = Received + 1, UpdatedInDB = NOW() WHERE IMEI = ?`, phoneKey); err != nil {
				return fmt.Errorf("increment phones.Received: %w", err)
			}
		}

		var localQueueID int64
		if rec.EnqueuePush {
			partInfo := rec.PartInfo
			if partInfo == "" {
				partInfo = "1/1"
			}
			const insertQueueSQL = `INSERT INTO telegram_notify_queue (event_type, inbox_id, phone_id, device_label, device_port, sim_iccid, sim_number, sender_number, smsc_number, receiving_time, content, part_info, status, retry_count, next_retry_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', 0, NOW())`
			qRes, err := tx.ExecContext(ctx, insertQueueSQL,
				EventTypeSMS,
				localInboxID,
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
				return fmt.Errorf("insert telegram_notify_queue: %w", err)
			}
			localQueueID, err = qRes.LastInsertId()
			if err != nil {
				return fmt.Errorf("get queue last insert id: %w", err)
			}
			for _, id := range additionalIDs {
				if _, err := tx.ExecContext(ctx, `INSERT INTO telegram_notify_parts (queue_id, inbox_id) VALUES (?, ?)`, localQueueID, id); err != nil {
					return fmt.Errorf("link inbox part: %w", err)
				}
			}
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit incoming sms tx: %w", err)
		}
		primaryInboxID = localInboxID
		queueID = localQueueID
		return nil
	})
	return primaryInboxID, queueID, err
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

	return s.withRetry(ctx, "upsert_phone_online", func() error {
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
	})
}

// MarkPhoneOffline updates Gammu's `phones` table to reflect a disconnected TTY modem.
func (s *MySQLStore) MarkPhoneOffline(ctx context.Context, phoneID, imei string) error {
	phoneKey := PhoneKey(phoneID, imei)
	return s.withRetry(ctx, "mark_phone_offline", func() error {
		_, err := s.db.ExecContext(ctx,
			`UPDATE phones SET Receive = 'no', `+"`Signal`"+` = -1, TimeOut = NOW(), UpdatedInDB = NOW() WHERE IMEI = ?`,
			phoneKey,
		)
		if err != nil {
			return fmt.Errorf("mark phone offline (%s): %w", phoneID, err)
		}
		return nil
	})
}

// EnqueueDeviceAlert persists a TTY operational alert (startup degraded / disconnect / recovery)
// into telegram_notify_queue so it is delivered reliably with retry support.
func (s *MySQLStore) EnqueueDeviceAlert(ctx context.Context, alert DeviceAlertRecord) (int64, error) {
	t := alert.AlertTime
	if t.IsZero() {
		t = time.Now()
	}
	const insertAlertSQL = `INSERT INTO telegram_notify_queue (event_type, inbox_id, phone_id, device_label, device_port, sender_number, smsc_number, receiving_time, content, part_info, status, retry_count, next_retry_at) VALUES (?, 0, ?, ?, ?, '', '', ?, ?, '', 'pending', 0, NOW())`

	var id int64
	err := s.withRetry(ctx, "enqueue_device_alert", func() error {
		res, err := s.db.ExecContext(ctx, insertAlertSQL,
			EventTypeDeviceAlert,
			truncateStr(alert.PhoneID, 64),
			truncateStr(alert.DeviceLabel, 128),
			truncateStr(alert.DevicePort, 128),
			t,
			alert.Content,
		)
		if err != nil {
			return fmt.Errorf("enqueue device alert: %w", err)
		}
		id, err = res.LastInsertId()
		if err != nil {
			return fmt.Errorf("get device alert id: %w", err)
		}
		return nil
	})
	return id, err
}

// FetchPendingNotifications retrieves due pending Telegram notification tasks ordered by ID.
func (s *MySQLStore) FetchPendingNotifications(ctx context.Context, limit int) ([]NotificationTask, error) {
	return s.fetchNotifications(ctx, limit, false)
}

func (s *MySQLStore) FetchHeldNotifications(ctx context.Context, limit int) ([]NotificationTask, error) {
	return s.fetchNotifications(ctx, limit, true)
}

func (s *MySQLStore) fetchNotifications(ctx context.Context, limit int, held bool) ([]NotificationTask, error) {
	if limit <= 0 {
		limit = 20
	}
	// Limit queue rows before joining so the final task always has all its checkpoints.
	// Exclude held rows before LIMIT so a full quiet batch cannot starve
	// categories still allowed through. Only a digest leader is deliverable.
	filter := "h.queue_id IS NULL"
	if held {
		filter = "(h.batch_id = 0 OR h.batch_id = n.id)"
	}
	querySQL := `
SELECT q.*, d.chat_id, d.delivered_chunks
FROM (
	SELECT n.id, event_type, inbox_id, phone_id, device_label, device_port, sim_iccid, sim_number, sender_number, smsc_number, receiving_time, content, part_info, retry_count,
	       COALESCE(h.mode,''), COALESCE(h.held_at,0), COALESCE(h.summary,'')
	FROM telegram_notify_queue n LEFT JOIN telegram_dnd_hold h ON h.queue_id = n.id
	WHERE status = 'pending' AND next_retry_at <= NOW() AND ` + filter + `
	ORDER BY n.id ASC LIMIT ?
) q LEFT JOIN telegram_notify_delivery d ON d.queue_id = q.id
ORDER BY q.id ASC`

	var tasks []NotificationTask
	err := s.withRetry(ctx, "fetch_pending_notifications", func() error {
		rows, err := s.db.QueryContext(ctx, querySQL, limit)
		if err != nil {
			return fmt.Errorf("query pending notifications: %w", err)
		}
		defer rows.Close()

		var local []NotificationTask
		for rows.Next() {
			var t NotificationTask
			var chat sql.NullString
			var count sql.NullInt64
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
				&t.HoldMode,
				&t.HeldAt,
				&t.Summary,
				&chat,
				&count,
			); err != nil {
				return fmt.Errorf("scan notification task: %w", err)
			}
			if len(local) == 0 || local[len(local)-1].ID != t.ID {
				t.Delivered = make(map[string]int)
				local = append(local, t)
			}
			if chat.Valid {
				local[len(local)-1].Delivered[chat.String] = int(count.Int64)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate notification tasks: %w", err)
		}
		tasks = local
		return nil
	})
	return tasks, err
}

func (s *MySQLStore) RecordNotificationProgress(ctx context.Context, queueID int64, chatID string, delivered int) error {
	return s.withRetry(ctx, "record_notification_progress", func() error {
		_, err := s.db.ExecContext(ctx, `INSERT INTO telegram_notify_delivery (queue_id, chat_id, delivered_chunks)
			VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE delivered_chunks = GREATEST(delivered_chunks, VALUES(delivered_chunks))`,
			queueID, chatID, delivered)
		return err
	})
}

// MarkNotificationSent marks a notification task as sent and optionally updates Gammu's inbox.Processed.
func (s *MySQLStore) MarkNotificationSent(ctx context.Context, queueID, inboxID int64) error {
	return s.withRetry(ctx, "mark_notification_sent", func() error {
		const markSent = `UPDATE telegram_notify_queue SET status = 'sent', last_error = NULL WHERE id = ?`
		if !s.markInboxProcessedOnPush || inboxID == 0 {
			_, err := s.db.ExecContext(ctx, markSent, queueID)
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, markSent, queueID); err != nil {
			return fmt.Errorf("mark notification %d sent: %w", queueID, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox SET Processed = 'true' WHERE ID = ? OR ID IN
			(SELECT inbox_id FROM telegram_notify_parts WHERE queue_id = ?)`, inboxID, queueID); err != nil {
			return fmt.Errorf("mark inbox %d processed: %w", inboxID, err)
		}
		return tx.Commit()
	})
}

// MarkNotificationRetry updates retry count and next retry time, or transitions status to 'failed'.
func (s *MySQLStore) MarkNotificationRetry(ctx context.Context, queueID int64, nextRetryAt time.Time, lastErr string, markFailed bool) error {
	status := NotifyStatusPending
	if markFailed {
		status = NotifyStatusFailed
	}
	return s.withRetry(ctx, "mark_notification_retry", func() error {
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
	})
}

// RecordSentSMS writes an outbound SMS into Gammu's `sentitems` table and increments `phones.Sent`.
func (s *MySQLStore) RecordSentSMS(ctx context.Context, rec SentSMSRecord) error {
	return s.withRetry(ctx, "record_sent_sms", func() error {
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
	})
}

// GetQueueStats returns counts of pending, sent, and failed rows in `telegram_notify_queue`.
func (s *MySQLStore) GetQueueStats(ctx context.Context) (QueueStats, error) {
	var stats QueueStats
	err := s.withRetry(ctx, "get_queue_stats", func() error {
		rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM telegram_notify_queue GROUP BY status`)
		if err != nil {
			return fmt.Errorf("query telegram queue stats: %w", err)
		}
		defer rows.Close()

		var local QueueStats
		for rows.Next() {
			var status string
			var cnt int
			if err := rows.Scan(&status, &cnt); err != nil {
				return fmt.Errorf("scan queue stats: %w", err)
			}
			switch status {
			case NotifyStatusPending:
				local.Pending = cnt
			case NotifyStatusSent:
				local.Sent = cnt
			case NotifyStatusFailed:
				local.Failed = cnt
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate queue stats: %w", err)
		}
		stats = local
		return nil
	})
	return stats, err
}

// UpsertSIMAlias stores or updates a runtime alias bound to a physical SIM card key.
// Any prior binding using the same alias (case-insensitively) on another SIM is replaced atomically.
func (s *MySQLStore) UpsertSIMAlias(ctx context.Context, rec SIMAliasRecord) error {
	return s.withRetry(ctx, "upsert_sim_alias", func() error {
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
	})
}

// ListSIMAliases loads all runtime SIM aliases persisted in MySQL.
func (s *MySQLStore) ListSIMAliases(ctx context.Context) ([]SIMAliasRecord, error) {
	var out []SIMAliasRecord
	err := s.withRetry(ctx, "list_sim_aliases", func() error {
		rows, err := s.db.QueryContext(ctx, `SELECT sim_key, alias, label, iccid, phone_number FROM telegram_sim_aliases ORDER BY sim_key ASC`)
		if err != nil {
			return fmt.Errorf("list sim aliases: %w", err)
		}
		defer rows.Close()

		var local []SIMAliasRecord
		for rows.Next() {
			var r SIMAliasRecord
			if err := rows.Scan(&r.SIMKey, &r.Alias, &r.Label, &r.ICCID, &r.PhoneNumber); err != nil {
				return fmt.Errorf("scan sim alias: %w", err)
			}
			local = append(local, r)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate sim aliases: %w", err)
		}
		out = local
		return nil
	})
	return out, err
}
