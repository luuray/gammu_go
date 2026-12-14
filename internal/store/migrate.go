package store

import (
	"context"
	"database/sql"
	"fmt"
)

var migrationStatements = []string{
	`CREATE TABLE IF NOT EXISTS gammu (
		Version integer NOT NULL default '0' PRIMARY KEY
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	`INSERT INTO gammu (Version)
	 SELECT 17 WHERE NOT EXISTS (SELECT 1 FROM gammu)`,

	`CREATE TABLE IF NOT EXISTS inbox (
		UpdatedInDB timestamp NOT NULL default CURRENT_TIMESTAMP on update CURRENT_TIMESTAMP,
		ReceivingDateTime timestamp NOT NULL default CURRENT_TIMESTAMP,
		Text text NOT NULL,
		SenderNumber varchar(20) NOT NULL default '',
		Coding enum('Default_No_Compression','Unicode_No_Compression','8bit','Default_Compression','Unicode_Compression') NOT NULL default 'Default_No_Compression',
		UDH text NOT NULL,
		SMSCNumber varchar(20) NOT NULL default '',
		Class integer NOT NULL default '-1',
		TextDecoded text NOT NULL,
		ID integer unsigned NOT NULL auto_increment,
		RecipientID text NOT NULL,
		Processed enum('false','true') NOT NULL default 'false',
		Status integer NOT NULL default '-1',
		PRIMARY KEY (ID)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	`CREATE TABLE IF NOT EXISTS phones (
		ID text NOT NULL,
		UpdatedInDB timestamp NOT NULL default CURRENT_TIMESTAMP on update CURRENT_TIMESTAMP,
		InsertIntoDB timestamp NOT NULL default CURRENT_TIMESTAMP,
		TimeOut timestamp NOT NULL default CURRENT_TIMESTAMP,
		Send enum('yes','no') NOT NULL default 'no',
		Receive enum('yes','no') NOT NULL default 'no',
		IMEI varchar(35) NOT NULL,
		IMSI varchar(35) NOT NULL,
		NetCode varchar(10) default 'ERROR',
		NetName varchar(35) default 'ERROR',
		Client text NOT NULL,
		Battery integer NOT NULL DEFAULT -1,
		` + "`Signal`" + ` integer NOT NULL DEFAULT -1,
		Sent int NOT NULL DEFAULT 0,
		Received int NOT NULL DEFAULT 0,
		PRIMARY KEY (IMEI)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	`CREATE TABLE IF NOT EXISTS sentitems (
		UpdatedInDB timestamp NOT NULL default CURRENT_TIMESTAMP on update CURRENT_TIMESTAMP,
		InsertIntoDB timestamp NOT NULL default CURRENT_TIMESTAMP,
		SendingDateTime timestamp NOT NULL default CURRENT_TIMESTAMP,
		DeliveryDateTime timestamp NULL default NULL,
		Text text NOT NULL,
		DestinationNumber varchar(20) NOT NULL default '',
		Coding enum('Default_No_Compression','Unicode_No_Compression','8bit','Default_Compression','Unicode_Compression') NOT NULL default 'Default_No_Compression',
		UDH text NOT NULL,
		SMSCNumber varchar(20) NOT NULL default '',
		Class integer NOT NULL default '-1',
		TextDecoded text NOT NULL,
		ID integer unsigned NOT NULL default '0',
		SenderID varchar(255) NOT NULL,
		SequencePosition integer NOT NULL default '1',
		Status enum('SendingOK','SendingOKNoReport','SendingError','DeliveryOK','DeliveryFailed','DeliveryPending','DeliveryUnknown','Error') NOT NULL default 'SendingOK',
		StatusError integer NOT NULL default '-1',
		TPMR integer NOT NULL default '-1',
		RelativeValidity integer NOT NULL default '-1',
		CreatorID text NOT NULL,
		PRIMARY KEY (ID, SequencePosition)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	`CREATE TABLE IF NOT EXISTS telegram_notify_queue (
		id bigint unsigned NOT NULL AUTO_INCREMENT,
		event_type varchar(32) NOT NULL DEFAULT 'sms',
		inbox_id int unsigned NOT NULL DEFAULT 0,
		phone_id varchar(64) NOT NULL DEFAULT '',
		device_label varchar(128) NOT NULL DEFAULT '',
		device_port varchar(128) NOT NULL DEFAULT '',
		sim_iccid varchar(32) NOT NULL DEFAULT '',
		sim_number varchar(32) NOT NULL DEFAULT '',
		sender_number varchar(32) NOT NULL DEFAULT '',
		smsc_number varchar(32) NOT NULL DEFAULT '',
		receiving_time datetime NOT NULL,
		content mediumtext NOT NULL,
		part_info varchar(32) NOT NULL DEFAULT '1/1',
		status enum('pending','sent','failed') NOT NULL DEFAULT 'pending',
		retry_count int unsigned NOT NULL DEFAULT 0,
		next_retry_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
		last_error text NULL,
		created_at timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
		PRIMARY KEY (id),
		KEY idx_status_next_retry (status, next_retry_at),
		KEY idx_inbox_id (inbox_id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	`CREATE TABLE IF NOT EXISTS telegram_sim_aliases (
		sim_key varchar(64) NOT NULL,
		alias varchar(64) NOT NULL,
		label varchar(128) NOT NULL DEFAULT '',
		iccid varchar(32) NOT NULL DEFAULT '',
		phone_number varchar(32) NOT NULL DEFAULT '',
		updated_at timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
		PRIMARY KEY (sim_key),
		UNIQUE KEY uk_alias (alias)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	`CREATE TABLE IF NOT EXISTS sms_part_receipts (
		sim_key VARBINARY(255) NOT NULL,
		part_key BINARY(32) NOT NULL,
		PRIMARY KEY (sim_key, part_key)
	) ENGINE=InnoDB`,

	`CREATE TABLE IF NOT EXISTS telegram_notify_parts (
		queue_id BIGINT UNSIGNED NOT NULL,
		inbox_id INT UNSIGNED NOT NULL,
		PRIMARY KEY (queue_id, inbox_id)
	) ENGINE=InnoDB`,

	`CREATE TABLE IF NOT EXISTS telegram_notify_delivery (
		queue_id BIGINT UNSIGNED NOT NULL,
		chat_id VARBINARY(255) NOT NULL,
		delivered_chunks INT UNSIGNED NOT NULL,
		PRIMARY KEY (queue_id, chat_id)
	) ENGINE=InnoDB`,

	`CREATE TABLE IF NOT EXISTS telegram_dnd_settings (
		id TINYINT UNSIGNED NOT NULL PRIMARY KEY,
		settings TEXT NOT NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

	`CREATE TABLE IF NOT EXISTS telegram_dnd_hold (
		queue_id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
		mode VARCHAR(12) NOT NULL,
		held_at BIGINT NOT NULL,
		batch_id BIGINT UNSIGNED NOT NULL DEFAULT 0,
		summary MEDIUMTEXT NULL,
		KEY idx_dnd_batch (batch_id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
}

// AutoMigrate idempotently ensures Gammu-compatible tables, telegram_notify_queue, and
// telegram_sim_aliases exist. It never alters Gammu's native tables (`gammu`, `inbox`, `phones`, `sentitems`).
func AutoMigrate(ctx context.Context, db *sql.DB) error {
	for i, stmt := range migrationStatements {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("auto-migrate statement %d failed: %w", i+1, err)
		}
	}
	if err := ensureSidecarColumn(ctx, db, "telegram_notify_queue", "sim_iccid", "VARCHAR(32) NOT NULL DEFAULT '' AFTER device_port"); err != nil {
		return err
	}
	if err := ensureSidecarColumn(ctx, db, "telegram_notify_queue", "sim_number", "VARCHAR(32) NOT NULL DEFAULT '' AFTER sim_iccid"); err != nil {
		return err
	}
	return nil
}

func ensureSidecarColumn(ctx context.Context, db *sql.DB, tableName, columnName, columnDef string) error {
	var cnt int
	err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`,
		tableName, columnName,
	).Scan(&cnt)
	if err != nil {
		return fmt.Errorf("check column %s.%s: %w", tableName, columnName, err)
	}
	if cnt > 0 {
		return nil
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE `%s` ADD COLUMN `%s` %s", tableName, columnName, columnDef)); err != nil {
		return fmt.Errorf("add column %s.%s: %w", tableName, columnName, err)
	}
	return nil
}
