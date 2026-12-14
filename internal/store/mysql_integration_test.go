package store

import (
	"database/sql"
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
	cfg := config.Config{MySQL: config.MySQLConfig{DSN: dsn}}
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
	if err := st.MarkNotificationSent(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
}
