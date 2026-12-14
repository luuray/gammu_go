package store

import (
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/luuray/gammu_go/internal/config"
)

// GAMMU_TEST_DSN must point to an empty, disposable database. Leave parseTime
// out of the DSN to exercise the same path as a manually supplied wizard DSN.
func TestMySQLIntegration(t *testing.T) {
	dsn := os.Getenv("GAMMU_TEST_DSN")
	if dsn == "" {
		t.Skip("set GAMMU_TEST_DSN to an empty test database")
	}
	ctx := t.Context()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkEmpty := func() {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("expected empty test database, found %d tables", count)
		}
	}
	checkEmpty()
	if err := PingMySQL(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	checkEmpty()
	cfg := config.Config{MySQL: config.MySQLConfig{
		DSN: dsn, InboxStorageMode: config.InboxModeRawParts, MarkInboxProcessedOnPush: true,
	}}
	cfg.ApplyDefaults()
	st, err := OpenMySQL(ctx, cfg.MySQL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if !st.DBHealth().Online {
		t.Fatal(st.DBHealth().LastError)
	}
	if err := AutoMigrate(ctx, db); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	id, err := st.EnqueueDeviceAlert(ctx, DeviceAlertRecord{AlertTime: at, Content: "test"})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := st.FetchPendingNotifications(ctx, 10)
	if err != nil || len(tasks) != 1 || tasks[0].ID != id || !tasks[0].ReceivingTime.Equal(at) {
		t.Fatalf("queue round-trip: %+v, err=%v", tasks, err)
	}
	for _, chat := range []string{"A", "B"} {
		if err := st.RecordNotificationProgress(ctx, id, chat, 2); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RecordNotificationProgress(ctx, id, "A", 1); err != nil {
		t.Fatal(err)
	}
	// A limit of one must not truncate the joined per-chat checkpoints.
	tasks, err = st.FetchPendingNotifications(ctx, 1)
	if err != nil || len(tasks) != 1 || tasks[0].Delivered["A"] != 2 || tasks[0].Delivered["B"] != 2 {
		t.Fatalf("lost checkpoints: %+v, err=%v", tasks, err)
	}
	if err := st.MarkNotificationSent(ctx, id, 0); err != nil {
		t.Fatal(err)
	}

	rec := IncomingSMSRecord{
		SIMKey: "iccid:test", PhoneID: "test", ReceivingTime: at, FullText: "AB", EnqueuePush: true,
		Parts: []SMSPartRecord{{TextDecoded: "A"}, {TextDecoded: "B"}}, PartKeys: []PartKey{{1}, {2}},
	}
	first, queue, err := st.SaveIncomingSMS(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	// Replay the group as if the connection had dropped after COMMIT.
	if _, _, err := st.SaveIncomingSMS(ctx, rec); !errors.Is(err, ErrAlreadyStored) {
		t.Fatalf("retry returned %v", err)
	}
	if receipts, err := st.ListSMSReceipts(ctx, rec.SIMKey); err != nil || len(receipts) != 2 {
		t.Fatalf("receipts: %v, err=%v", receipts, err)
	}
	if tasks, err := st.FetchPendingNotifications(ctx, 10); err != nil || len(tasks) != 1 {
		t.Fatalf("expected one push: %+v, err=%v", tasks, err)
	}
	if err := st.MarkNotificationSent(ctx, queue, first); err != nil {
		t.Fatal(err)
	}
	var total, processed int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), SUM(Processed='true') FROM inbox`).Scan(&total, &processed); err != nil {
		t.Fatal(err)
	}
	if total != 2 || processed != 2 {
		t.Fatalf("got %d inbox rows, %d processed", total, processed)
	}
	if err := st.ForgetSMSReceipts(ctx, rec.SIMKey, rec.PartKeys); err != nil {
		t.Fatal(err)
	}
	if receipts, err := st.ListSMSReceipts(ctx, rec.SIMKey); err != nil || len(receipts) != 0 {
		t.Fatalf("receipts after delete: %v, err=%v", receipts, err)
	}

	override := DNDOverride{Config: &cfg.Telegram.DND, Until: at.Add(time.Hour)}
	if err := st.SaveDND(ctx, override); err != nil {
		t.Fatal(err)
	}
	if loaded, err := st.LoadDND(ctx); err != nil || loaded.Config == nil || !loaded.Until.Equal(override.Until) || loaded.Config.System != "digest" {
		t.Fatalf("DND settings: %+v, %v", loaded, err)
	}
	if err := st.SaveDND(ctx, DNDOverride{}); err != nil {
		t.Fatal(err)
	}
	_, smsID, err := st.SaveIncomingSMS(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	alertID, err := st.EnqueueDeviceAlert(ctx, DeviceAlertRecord{AlertTime: at, Content: "offline"})
	if err != nil {
		t.Fatal(err)
	}
	ids := []int64{smsID, alertID}
	for _, id := range ids {
		if err := st.HoldNotification(ctx, id, "digest", at); err != nil {
			t.Fatal(err)
		}
	}
	if tasks, err := st.FetchPendingNotifications(ctx, 1); err != nil || len(tasks) != 0 {
		t.Fatalf("leaked held tasks: %+v err=%v", tasks, err)
	}
	if sms, system, err := st.DNDCounts(ctx); err != nil || sms != 1 || system != 1 {
		t.Fatalf("held: %d/%d, %v", sms, system, err)
	}
	if err := st.FreezeDigest(ctx, ids, "summary"); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordNotificationProgress(ctx, smsID, "A", 1); err != nil {
		t.Fatal(err)
	}
	held, err := st.FetchHeldNotifications(ctx, 10)
	if err != nil || len(held) != 1 || held[0].Summary != "summary" || held[0].Delivered["A"] != 1 || held[0].RetryCount != 0 {
		t.Fatalf("resume digest: %+v, %v", held, err)
	}
	if err := st.FinishHeld(ctx, smsID, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox WHERE Processed='true'`).Scan(&processed); err != nil || processed != 4 {
		t.Fatalf("processed after digest: %d, %v", processed, err)
	}
	if stats, err := st.GetQueueStats(ctx); err != nil || stats.Sent != 4 || stats.Pending != 0 {
		t.Fatalf("queue after digest: %+v, %v", stats, err)
	}

	rec.SIMKey = "iccid:ignored"
	_, ignored, err := st.SaveIncomingSMS(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordNotificationProgress(ctx, ignored, "A", 1); err != nil {
		t.Fatal(err)
	}
	if err := st.IgnoreNotification(ctx, ignored); err != nil {
		t.Fatal(err)
	}
	if receipts, err := st.ListSMSReceipts(ctx, rec.SIMKey); err != nil || len(receipts) != 2 {
		t.Fatalf("ignore lost deduplication receipts: %v, %v", receipts, err)
	}
	for _, table := range []string{"telegram_notify_parts", "telegram_notify_delivery"} {
		var count int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE queue_id=?", ignored).Scan(&count); err != nil || count != 0 {
			t.Fatalf("orphaned %s rows: %d, %v", table, count, err)
		}
	}
	rec.SIMKey = "iccid:failed"
	_, failed, err := st.SaveIncomingSMS(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.HoldNotification(ctx, failed, "defer", at); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishHeld(ctx, failed, "delivery failed"); err != nil {
		t.Fatal(err)
	}
	if stats, err := st.GetQueueStats(ctx); err != nil || stats.Failed != 1 || stats.Pending != 0 || stats.Sent != 4 {
		t.Fatalf("queue after ignore and failure: %+v, %v", stats, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), SUM(Processed='true') FROM inbox`).Scan(&total, &processed); err != nil || total != 8 || processed != 4 {
		t.Fatalf("ignore and failure must keep unprocessed SMS: %d/%d, %v", processed, total, err)
	}
}
