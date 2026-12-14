package notifier

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/store"
)

type quietDB struct {
	fakeNotifyStore
	settings store.DNDOverride
	saveErr  error
	held     []store.NotificationTask
	ignored  int
}

func (db *quietDB) LoadDND(context.Context) (store.DNDOverride, error) { return db.settings, nil }
func (db *quietDB) SaveDND(_ context.Context, v store.DNDOverride) error {
	if db.saveErr == nil {
		db.settings = v
	}
	return db.saveErr
}
func (db *quietDB) DNDCounts(context.Context) (int, int, error) {
	sms := 0
	for _, task := range db.held {
		if task.EventType == store.EventTypeSMS {
			sms++
		}
	}
	return sms, len(db.held) - sms, nil
}
func (db *quietDB) HoldNotification(_ context.Context, id int64, mode string, now time.Time) error {
	for i, task := range db.tasks {
		if task.ID == id {
			task.HoldMode, task.HeldAt = mode, now.Unix()
			db.held = append(db.held, task)
			db.tasks = append(db.tasks[:i], db.tasks[i+1:]...)
			return nil
		}
	}
	return errors.New("unknown notification")
}
func (db *quietDB) IgnoreNotification(_ context.Context, id int64) error {
	db.ignored++
	db.tasks = nil
	return nil
}
func (db *quietDB) FetchHeldNotifications(context.Context, int) ([]store.NotificationTask, error) {
	return db.held, nil
}
func (db *quietDB) FreezeDigest(_ context.Context, ids []int64, summary string) error {
	if len(ids) != len(db.held) {
		return errors.New("incomplete batch")
	}
	db.held = db.held[:1]
	db.held[0].Summary = summary
	return nil
}
func (db *quietDB) RecordNotificationProgress(ctx context.Context, id int64, chat string, n int) error {
	for i := range db.held {
		if db.held[i].ID == id {
			if db.held[i].Delivered == nil {
				db.held[i].Delivered = map[string]int{}
			}
			db.held[i].Delivered[chat] = n
			return nil
		}
	}
	return db.fakeNotifyStore.RecordNotificationProgress(ctx, id, chat, n)
}
func (db *quietDB) FinishHeld(_ context.Context, id int64, failure string) error {
	db.held = nil
	return nil
}

func quietTestClient(t *testing.T, send func(sendMessageReq) int) *TelegramClient {
	t.Helper()
	c, err := NewTelegramClient(config.TelegramConfig{BotToken: "TOK", ChatIDs: []string{"A", "B"}, APIBaseURL: "https://example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	c.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var req sendMessageReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		return jsonResponse(send(req), `{"ok":true}`), nil
	})
	return c
}

func TestQuietDigestResumesAfterRestart(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	db := &quietDB{}
	db.tasks = []store.NotificationTask{
		{ID: 1, EventType: "sms", PhoneID: "main", ReceivingTime: now, Content: "later <&>"},
		{ID: 2, EventType: "sms", PhoneID: "main", ReceivingTime: now.Add(-time.Minute), Content: "first"},
		{ID: 3, EventType: "device_alert", Content: "offline", ReceivingTime: now},
		{ID: 4, EventType: "device_alert", Content: "offline", ReceivingTime: now},
	}
	var calls []string
	c := quietTestClient(t, func(req sendMessageReq) int {
		calls = append(calls, req.ChatID)
		if strings.Index(req.Text, "first") < 0 || strings.Index(req.Text, "first") >= strings.Index(req.Text, "later &lt;&amp;&gt;") ||
			!strings.Contains(req.Text, "共 2 次") || !strings.Contains(req.Text, "短信 2 条") {
			t.Fatalf("unexpected digest: %s", req.Text)
		}
		if len(calls) == 2 {
			return 503
		}
		return 200
	})
	drain := func() {
		d := NewDispatcher(db, c, nil, 3, time.Second)
		q, err := d.EnableQuietHours(config.DNDConfig{Enabled: true}, db)
		if err != nil {
			t.Fatal(err)
		}
		q.now = func() time.Time { return now }
		d.drain(ctx)
	}
	drain()
	if len(db.held) != 4 || db.retryUpdates != 0 || len(calls) != 0 {
		t.Fatalf("held=%d retries=%d calls=%v", len(db.held), db.retryUpdates, calls)
	}
	now = now.Add(8 * time.Hour)
	drain()
	drain()
	if strings.Join(calls, "") != "ABB" || len(db.held) != 0 || db.retryUpdates != 1 {
		t.Fatalf("delivery: %v, held=%d retries=%d", calls, len(db.held), db.retryUpdates)
	}
}

func TestQuietPoliciesAndDirectAlerts(t *testing.T) {
	ctx := t.Context()
	db := &quietDB{}
	var sent []sendMessageReq
	c := quietTestClient(t, func(req sendMessageReq) int {
		sent = append(sent, req)
		return 200
	})
	d := NewDispatcher(db, c, nil, 3, time.Second)
	q, err := d.EnableQuietHours(config.DNDConfig{Enabled: true, SMS: "silent", System: "defer"}, db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	q.now = func() time.Time { return now }
	db.tasks = []store.NotificationTask{{ID: 1, EventType: "sms", Content: "test"}}
	d.DatabaseAlert(ctx, "database offline")
	d.drain(ctx)
	if len(sent) != 2 || !sent[0].DisableNotification || !sent[1].DisableNotification {
		t.Fatalf("silent SMS: %+v", sent)
	}
	if err := c.SendReplyHTML(ctx, "A", 7, "command reply"); err != nil || sent[2].DisableNotification {
		t.Fatalf("command reply failed: %v", err)
	}
	db.tasks = []store.NotificationTask{{ID: 2, EventType: "device_alert", Content: "tty offline"}}
	d.drain(ctx)
	if len(sent) != 3 || len(db.held) != 1 {
		t.Fatal("alert leaked before quiet hours ended")
	}
	now = now.Add(8 * time.Hour)
	d.drain(ctx)
	if len(sent) != 7 || sent[3].Text != "database offline" || !strings.Contains(sent[5].Text, "tty offline") {
		t.Fatalf("deferred alerts: %+v", sent)
	}
}

func TestDigestChunkLimits(t *testing.T) {
	raw := strings.Repeat("📱<&", 5000)
	chunks := formatTaskChunks(store.NotificationTask{Summary: raw})
	for _, chunk := range chunks {
		if utf8.RuneCountInString(chunk) > maxTelegramRunes {
			t.Fatal("oversized chunk")
		}
	}
	if strings.Join(chunks, "") != strings.Repeat("📱&lt;&amp;", 5000) {
		t.Fatal("lost content while splitting")
	}
}
