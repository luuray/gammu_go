package notifier

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/store"
	"github.com/luuray/gammu_go/internal/worker"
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
		{ID: 1, EventType: "sms", PhoneID: "main", SIMNumber: "13800000000", ReceivingTime: now, Content: "later <&>"},
		{ID: 2, EventType: "sms", PhoneID: "old", SIMNumber: "13800000000", ReceivingTime: now.Add(-time.Minute), Content: "first"},
		{ID: 3, EventType: "device_alert", Content: "offline", ReceivingTime: now},
		{ID: 4, EventType: "device_alert", Content: "offline", ReceivingTime: now},
	}
	var calls []string
	c := quietTestClient(t, func(req sendMessageReq) int {
		calls = append(calls, req.ChatID)
		if strings.Index(req.Text, "first") < 0 || strings.Index(req.Text, "first") >= strings.Index(req.Text, "later &lt;&amp;&gt;") ||
			!strings.Contains(req.Text, "共 2 次") || !strings.Contains(req.Text, "main · 2 条") || !strings.Contains(req.Text, "在线：1/2") {
			t.Fatalf("unexpected digest: %s", req.Text)
		}
		if len(calls) == 2 {
			return 503
		}
		return 200
	})
	drain := func() {
		d := NewDispatcher(db, c, nil, 3, time.Second)
		q, err := d.EnableQuietHours(config.DNDConfig{Enabled: true}, db, func() []worker.DeviceStatusSnapshot {
			return []worker.DeviceStatusSnapshot{{State: worker.StateOnline}, {}}
		})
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
	q, err := d.EnableQuietHours(config.DNDConfig{Enabled: true, SMS: "silent", System: "defer"}, db, nil)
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

func TestDNDWakesAtExpiryWithoutNewTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		db := &quietDB{}
		db.settings.Until = time.Now().Add(2 * time.Minute)
		db.tasks = []store.NotificationTask{{ID: 1, EventType: store.EventTypeSMS, ReceivingTime: time.Now(), Content: "night"}}
		var deliveries int
		c := quietTestClient(t, func(req sendMessageReq) int {
			if !time.Now().Equal(db.settings.Until) {
				t.Errorf("delivered at %v, expected %v", time.Now(), db.settings.Until)
			}
			if !strings.Contains(req.Text, "免打扰消息汇总") {
				t.Errorf("expected digest, got %s", req.Text)
			}
			deliveries++
			return 200
		})
		d := NewDispatcher(db, c, nil, 3, time.Hour)
		if _, err := d.EnableQuietHours(config.DNDConfig{}, db, nil); err != nil {
			t.Fatal(err)
		}
		d.Start(ctx)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		cancel()
		d.Wait()
		if deliveries != 2 || len(db.held) != 0 {
			t.Fatal("timer did not release digest for both chats")
		}
	})
}

func TestDNDCommands(t *testing.T) {
	ctx := t.Context()
	db := &quietDB{}
	var replies, pushes []string
	c := quietTestClient(t, func(req sendMessageReq) int {
		if req.ReplyToMessageID == 7 {
			replies = append(replies, req.Text)
		} else {
			pushes = append(pushes, req.Text)
		}
		return 200
	})
	now := time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC)
	d := NewDispatcher(db, c, nil, 3, time.Second)
	q, err := d.EnableQuietHours(config.DNDConfig{}, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	q.now = func() time.Time { return now }
	h := NewCommandHandler(config.TelegramConfig{ChatIDs: []string{"-1"}, AllowedUserIDs: []int64{42}}, c, nil, nil)
	h.SetQuietHours(q)
	msg := &IncomingMessage{MessageID: 7, Chat: MessageChat{ID: -1}, From: &MessageUser{ID: 13}, Text: "/dnd on"}
	h.HandleMessage(ctx, msg)
	if len(replies) != 0 || db.settings.Config != nil {
		t.Fatal("unauthorized DND command accepted")
	}
	msg.From.ID = 42
	check := func(cmd, want string) {
		t.Helper()
		msg.Text = "/dnd " + cmd
		before := len(replies)
		h.HandleMessage(ctx, msg)
		if len(replies) != before+1 || !strings.Contains(replies[before], want) {
			t.Fatalf("%s: want %q, got %v", cmd, want, replies[before:])
		}
	}
	check("now 2h", "14:00:00")
	if db.settings.Config != nil || !db.settings.Until.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("temporary DND pinned YAML or lost expiration: %+v", db.settings)
	}
	check("off", "定时未启用")
	check("add 12:00 13:30", "2. 12:00")
	check("on", "预计恢复：12-14 13:30:00")
	check("system ignore", "系统：ignore")
	db.tasks = []store.NotificationTask{{ID: 9, EventType: store.EventTypeDeviceAlert}}
	d.drain(ctx)
	if db.ignored != 1 || len(pushes) != 0 {
		t.Fatal("ignore policy was not applied")
	}
	db.tasks = []store.NotificationTask{{ID: 10, EventType: store.EventTypeSMS, Content: "deferred SMS", ReceivingTime: now}}
	d.drain(ctx)
	check("", "待补推：短信 1 条")
	check("flush", "已请求")
	d.drain(ctx)
	if !q.state.Load().active(now) || len(pushes) != 2 || !strings.Contains(pushes[0], "deferred SMS") {
		t.Fatalf("flush did not deliver during DND: %v", pushes)
	}
	check("del 2", "当前不在免打扰时段")
	check("timezone UTC", "时区：UTC")
	check("sms silent", "短信：silent")
	check("add 01:00 23:00", "不能覆盖全天")
	check("sms unknown", "策略")
	db.saveErr = errors.New("unavailable")
	check("off", "无法保存")
	if !q.state.Load().cfg.Enabled || len(q.state.Load().cfg.Periods) != 1 {
		t.Fatal("failed update changed live settings")
	}
	db.saveErr = nil
	check("reset", "config.yaml")
	if db.settings.Config != nil || q.state.Load().cfg.SMS != "digest" || q.state.Load().active(now) {
		t.Fatal("reset failed to restore YAML")
	}
}
