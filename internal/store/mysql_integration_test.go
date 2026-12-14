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
}
