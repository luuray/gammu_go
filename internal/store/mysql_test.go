package store

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/luuray/gammu_go/internal/config"
)

func TestEncodeUCS2HexAndCoding(t *testing.T) {
	if got := EncodeUCS2Hex("AB"); got != "00410042" {
		t.Errorf("EncodeUCS2Hex(AB) = %q, want 00410042", got)
	}
	if got := EncodeUCS2Hex("你好"); got != "4F60597D" {
		t.Errorf("EncodeUCS2Hex(你好) = %q, want 4F60597D", got)
	}
	if got := EncodeUDHHex([]byte{0x05, 0x00, 0x03, 0xa4, 0x02, 0x01}); got != "050003A40201" {
		t.Errorf("EncodeUDHHex = %q, want 050003A40201", got)
	}
	if got := NormalizeGammuCoding("", "hello"); got != CodingDefaultNoCompression {
		t.Errorf("NormalizeGammuCoding ascii = %q", got)
	}
	if got := NormalizeGammuCoding("", "中文测试"); got != CodingUnicodeNoCompression {
		t.Errorf("NormalizeGammuCoding unicode = %q", got)
	}
	if got := NormalizeGammuCoding(Coding8Bit, "abc"); got != Coding8Bit {
		t.Errorf("NormalizeGammuCoding explicit 8bit = %q", got)
	}
}

func TestSaveIncomingSMSMergedTransaction(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	st := NewMySQLStore(db, config.InboxModeMerged, false)
	recvTime := time.Date(2026, 12, 9, 22, 50, 0, 0, time.Local)

	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO inbox \(ReceivingDateTime, Text, SenderNumber, Coding, SMSCNumber, UDH, Class, TextDecoded, RecipientID\)`).
		WithArgs(
			recvTime,
			"4F60597D",
			"10086",
			CodingUnicodeNoCompression,
			"+8613800100500",
			"",
			-1,
			"你好",
			"sim1",
		).
		WillReturnResult(sqlmock.NewResult(42, 1))

	mock.ExpectExec(`UPDATE phones SET Received = Received \+ 1, UpdatedInDB = NOW\(\) WHERE IMEI = \?`).
		WithArgs("861234567890123").
		WillReturnResult(sqlmock.NewResult(0, 1))

	mock.ExpectExec(`INSERT INTO telegram_notify_queue`).
		WithArgs(
			EventTypeSMS,
			int64(42),
			"sim1",
			"移动主卡",
			"/dev/ttyUSB0",
			"89860011112222333344",
			"+8613800138000",
			"10086",
			"+8613800100500",
			recvTime,
			"你好",
			"1/1",
		).
		WillReturnResult(sqlmock.NewResult(101, 1))
	mock.ExpectCommit()

	inboxID, queueID, err := st.SaveIncomingSMS(context.Background(), IncomingSMSRecord{
		PhoneID:       "sim1",
		DeviceLabel:   "移动主卡",
		DevicePort:    "/dev/ttyUSB0",
		SIMICCID:      "89860011112222333344",
		SIMNumber:     "+8613800138000",
		IMEI:          "861234567890123",
		SenderNumber:  "10086",
		SMSCNumber:    "+8613800100500",
		ReceivingTime: recvTime,
		Coding:        CodingUnicodeNoCompression,
		Class:         -1,
		FullText:      "你好",
		PartInfo:      "1/1",
		EnqueuePush:   true,
	})
	if err != nil {
		t.Fatalf("SaveIncomingSMS failed: %v", err)
	}
	if inboxID != 42 || queueID != 101 {
		t.Fatalf("unexpected IDs: inboxID=%d queueID=%d", inboxID, queueID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestSaveIncomingSMSRawPartsMode(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	st := NewMySQLStore(db, config.InboxModeRawParts, true)
	recvTime := time.Date(2026, 12, 9, 22, 55, 0, 0, time.Local)

	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO inbox`).
		WithArgs(recvTime, EncodeUCS2Hex("Part1"), "10010", CodingDefaultNoCompression, "+86130", "050003AA0201", -1, "Part1", "sim2").
		WillReturnResult(sqlmock.NewResult(70, 1))
	mock.ExpectExec(`INSERT INTO inbox`).
		WithArgs(recvTime, EncodeUCS2Hex("Part2"), "10010", CodingDefaultNoCompression, "+86130", "050003AA0202", -1, "Part2", "sim2").
		WillReturnResult(sqlmock.NewResult(71, 1))
	mock.ExpectExec(`UPDATE phones SET Received = Received \+ 1`).
		WithArgs("tty:sim2").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO telegram_notify_queue`).
		WithArgs(EventTypeSMS, int64(70), "sim2", "联通副卡", "/dev/ttyUSB2", "", "", "10010", "+86130", recvTime, "Part1Part2", "2/2").
		WillReturnResult(sqlmock.NewResult(201, 1))
	mock.ExpectCommit()

	inboxID, queueID, err := st.SaveIncomingSMS(context.Background(), IncomingSMSRecord{
		PhoneID:       "sim2",
		DeviceLabel:   "联通副卡",
		DevicePort:    "/dev/ttyUSB2",
		SenderNumber:  "10010",
		SMSCNumber:    "+86130",
		ReceivingTime: recvTime,
		Class:         -1,
		FullText:      "Part1Part2",
		PartInfo:      "2/2",
		EnqueuePush:   true,
		Parts: []SMSPartRecord{
			{ReceivingTime: recvTime, SenderNumber: "10010", SMSCNumber: "+86130", Coding: CodingDefaultNoCompression, UDH: []byte{0x05, 0x00, 0x03, 0xAA, 0x02, 0x01}, Class: -1, TextDecoded: "Part1"},
			{ReceivingTime: recvTime, SenderNumber: "10010", SMSCNumber: "+86130", Coding: CodingDefaultNoCompression, UDH: []byte{0x05, 0x00, 0x03, 0xAA, 0x02, 0x02}, Class: -1, TextDecoded: "Part2"},
		},
	})
	if err != nil {
		t.Fatalf("SaveIncomingSMS raw_parts failed: %v", err)
	}
	if inboxID != 70 || queueID != 201 {
		t.Fatalf("unexpected IDs: inboxID=%d queueID=%d", inboxID, queueID)
	}

	// MarkNotificationSent should also update inbox.Processed = 'true' when markInboxProcessedOnPush=true
	mock.ExpectExec(`UPDATE telegram_notify_queue SET status = 'sent', last_error = NULL WHERE id = \?`).
		WithArgs(int64(201)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE inbox SET Processed = 'true' WHERE ID = \?`).
		WithArgs(int64(70)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := st.MarkNotificationSent(context.Background(), 201, 70); err != nil {
		t.Fatalf("MarkNotificationSent failed: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestPhoneOnlineOfflineAndAlertQueue(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	st := NewMySQLStore(db, config.InboxModeMerged, false)

	mock.ExpectExec(`INSERT INTO phones`).
		WithArgs("sim1", 90, "861234", "46000", "460 00", "China Mobile", clientName, 100, 85).
		WillReturnResult(sqlmock.NewResult(1, 1))

	if err := st.UpsertPhoneOnline(context.Background(), PhoneStatus{
		PhoneID:        "sim1",
		IMEI:           "861234",
		IMSI:           "46000",
		NetCode:        "460 00",
		NetName:        "China Mobile",
		Battery:        100,
		Signal:         85,
		TimeoutSeconds: 90,
	}); err != nil {
		t.Fatalf("UpsertPhoneOnline: %v", err)
	}

	mock.ExpectExec("UPDATE phones SET Receive = 'no', `Signal` = -1, TimeOut = NOW\\(\\), UpdatedInDB = NOW\\(\\) WHERE IMEI = \\?").
		WithArgs("861234").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := st.MarkPhoneOffline(context.Background(), "sim1", "861234"); err != nil {
		t.Fatalf("MarkPhoneOffline: %v", err)
	}

	alertTime := time.Date(2026, 12, 9, 23, 0, 0, 0, time.Local)
	mock.ExpectExec(`INSERT INTO telegram_notify_queue`).
		WithArgs(EventTypeDeviceAlert, "sim1", "移动主卡", "/dev/ttyUSB0", alertTime, "TTY disconnected").
		WillReturnResult(sqlmock.NewResult(500, 1))

	id, err := st.EnqueueDeviceAlert(context.Background(), DeviceAlertRecord{
		PhoneID:     "sim1",
		DeviceLabel: "移动主卡",
		DevicePort:  "/dev/ttyUSB0",
		AlertTime:   alertTime,
		Content:     "TTY disconnected",
	})
	if err != nil || id != 500 {
		t.Fatalf("EnqueueDeviceAlert got id=%d err=%v", id, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestRecordSentSMSAndQueueStats(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	st := NewMySQLStore(db, config.InboxModeMerged, false)
	sentAt := time.Date(2026, 12, 9, 23, 20, 0, 0, time.Local)

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(MAX\(ID\), 0\) \+ 1 FROM sentitems FOR UPDATE`).
		WillReturnRows(sqlmock.NewRows([]string{"next_id"}).AddRow(12))
	mock.ExpectExec(`INSERT INTO sentitems`).
		WithArgs(
			sentAt,
			EncodeUCS2Hex("测试发送"),
			"+8613800138000",
			CodingUnicodeNoCompression,
			"",
			-1,
			"测试发送",
			int64(12),
			"sim1",
			"SendingOKNoReport",
			-1,
			42,
			"telegram:chat=100,user=200",
		).
		WillReturnResult(sqlmock.NewResult(12, 1))
	mock.ExpectExec(`UPDATE phones SET Sent = Sent \+ 1, UpdatedInDB = NOW\(\) WHERE IMEI = \?`).
		WithArgs("861234").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := st.RecordSentSMS(context.Background(), SentSMSRecord{
		PhoneID:           "sim1",
		IMEI:              "861234",
		DestinationNumber: "+8613800138000",
		Class:             -1,
		TextDecoded:       "测试发送",
		PartsCount:        1,
		TPMR:              42,
		Success:           true,
		StatusError:       -1,
		CreatorID:         "telegram:chat=100,user=200",
		SentAt:            sentAt,
	}); err != nil {
		t.Fatalf("RecordSentSMS: %v", err)
	}

	mock.ExpectQuery(`SELECT status, COUNT\(\*\) FROM telegram_notify_queue GROUP BY status`).
		WillReturnRows(sqlmock.NewRows([]string{"status", "cnt"}).
			AddRow("pending", 3).
			AddRow("sent", 120).
			AddRow("failed", 1))

	stats, err := st.GetQueueStats(context.Background())
	if err != nil {
		t.Fatalf("GetQueueStats: %v", err)
	}
	if stats.Pending != 3 || stats.Sent != 120 || stats.Failed != 1 {
		t.Fatalf("unexpected queue stats: %+v", stats)
	}

	mock.ExpectBegin()
	mock.ExpectExec(`DELETE FROM telegram_sim_aliases WHERE LOWER\(alias\) = LOWER\(\?\) AND sim_key <> \?`).
		WithArgs("yd1", "iccid:89860011112222333344").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`INSERT INTO telegram_sim_aliases`).
		WithArgs("iccid:89860011112222333344", "yd1", "移动主卡", "89860011112222333344", "+8613800138000").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	if err := st.UpsertSIMAlias(context.Background(), SIMAliasRecord{
		SIMKey:      "iccid:89860011112222333344",
		Alias:       "yd1",
		Label:       "移动主卡",
		ICCID:       "89860011112222333344",
		PhoneNumber: "+8613800138000",
	}); err != nil {
		t.Fatalf("UpsertSIMAlias: %v", err)
	}

	mock.ExpectQuery(`SELECT sim_key, alias, label, iccid, phone_number FROM telegram_sim_aliases`).
		WillReturnRows(sqlmock.NewRows([]string{"sim_key", "alias", "label", "iccid", "phone_number"}).
			AddRow("iccid:89860011112222333344", "yd1", "移动主卡", "89860011112222333344", "+8613800138000"))

	aliases, err := st.ListSIMAliases(context.Background())
	if err != nil || len(aliases) != 1 || aliases[0].Alias != "yd1" {
		t.Fatalf("ListSIMAliases got %+v err=%v", aliases, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}
