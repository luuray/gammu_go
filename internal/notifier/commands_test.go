package notifier

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/store"
	"github.com/luuray/gammu_go/internal/worker"
)

type fakeServiceController struct {
	startedAt time.Time
	version   string
	inboxMode string
	dbHealth  store.DBHealthSnapshot
	snaps     []worker.DeviceStatusSnapshot
	stats     store.QueueStats

	mu        sync.Mutex
	sendCalls []struct {
		phoneID   string
		recipient string
		text      string
		creatorID string
	}
	sendFn   func(ctx context.Context, phoneID, recipient, text, creatorID string) (worker.SendSMSOutcome, error)
	bindFn   func(ctx context.Context, selector, alias, label string) (worker.ResolvedSIM, string, error)
	rescanFn func(context.Context) ([]worker.USBBinding, error)
}

func (f *fakeServiceController) StartedAt() time.Time                     { return f.startedAt }
func (f *fakeServiceController) Version() string                          { return f.version }
func (f *fakeServiceController) InboxStorageMode() string                 { return f.inboxMode }
func (f *fakeServiceController) DBHealth() store.DBHealthSnapshot         { return f.dbHealth }
func (f *fakeServiceController) DeviceSnapshots() []worker.DeviceStatusSnapshot { return f.snaps }
func (f *fakeServiceController) RescanUSB(ctx context.Context) ([]worker.USBBinding, error) {
	return f.rescanFn(ctx)
}
func (f *fakeServiceController) QueueStats(context.Context) (store.QueueStats, error) {
	return f.stats, nil
}
func (f *fakeServiceController) BindSIMAlias(ctx context.Context, selector, alias, label string) (worker.ResolvedSIM, string, error) {
	if f.bindFn != nil {
		return f.bindFn(ctx, selector, alias, label)
	}
	return worker.ResolvedSIM{
		EffectiveID:  alias,
		Label:        label,
		PrimaryAlias: alias,
		ICCID:        "89860011112222333344",
		PhoneNumber:  "+8613800138000",
	}, "/dev/ttyUSB0", nil
}
func (f *fakeServiceController) SendSMS(ctx context.Context, phoneID, recipient, text, creatorID string) (worker.SendSMSOutcome, error) {
	f.mu.Lock()
	f.sendCalls = append(f.sendCalls, struct {
		phoneID   string
		recipient string
		text      string
		creatorID string
	}{phoneID, recipient, text, creatorID})
	fn := f.sendFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, phoneID, recipient, text, creatorID)
	}
	return worker.SendSMSOutcome{
		PhoneID:      phoneID,
		DeviceLabel:  "主卡",
		PrimaryAlias: "yd1",
		SIMICCID:     "89860011112222333344",
		SIMNumber:    "+8613800138000",
		Port:         "/dev/ttyUSB0",
		Recipient:    recipient,
		PartsCount:   2,
		MessageRef:   88,
		Duration:     420 * time.Millisecond,
	}, nil
}

func TestTelegramClientSetMyCommandsAndGetUpdates(t *testing.T) {
	var registered setMyCommandsReq
	var gotUpdates bool

	client, err := NewTelegramClient(config.TelegramConfig{
		BotToken:           "BOTTOK",
		ChatIDs:            []string{"-1001"},
		APIBaseURL:         "https://api.telegram.test",
		Timeout:            5 * time.Second,
		CommandPollTimeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewTelegramClient: %v", err)
	}

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/botBOTTOK/setMyCommands":
			if err := json.NewDecoder(r.Body).Decode(&registered); err != nil {
				t.Errorf("decode setMyCommands: %v", err)
			}
			return jsonResponse(http.StatusOK, `{"ok":true,"result":true}`), nil
		case "/botBOTTOK/getUpdates":
			gotUpdates = true
			return jsonResponse(http.StatusOK, `{"ok":true,"result":[{"update_id":10,"message":{"message_id":5,"from":{"id":42},"chat":{"id":-1001,"type":"supergroup"},"date":1700000000,"text":"/status"}}]}`), nil
		default:
			return jsonResponse(http.StatusNotFound, `{"ok":false}`), nil
		}
	})
	client.httpClient.Transport = rt
	client.pollClient.Transport = rt

	if err := client.SetMyCommands(context.Background(), DefaultBotCommands); err != nil {
		t.Fatalf("SetMyCommands failed: %v", err)
	}
	var names []string
	for _, cmd := range registered.Commands {
		names = append(names, cmd.Command)
	}
	if strings.Join(names, ",") != "status,devices,rescan,send,alias,dnd,setcommand,help" {
		t.Fatalf("unexpected registered commands: %v", names)
	}

	updates, err := client.GetUpdates(context.Background(), 1, 20)
	if err != nil {
		t.Fatalf("GetUpdates failed: %v", err)
	}
	if !gotUpdates || len(updates) != 1 || updates[0].UpdateID != 10 || updates[0].Message.Text != "/status" {
		t.Fatalf("unexpected updates: %+v", updates)
	}
}

func TestSetCommandRefresh(t *testing.T) {
	cfg := config.TelegramConfig{
		BotToken: "BOTTOK", ChatIDs: []string{"-1001"}, AllowedUserIDs: []int64{42},
		APIBaseURL: "https://api.telegram.test",
	}
	client, err := NewTelegramClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	lookups := 0
	var replies []sendMessageReq
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/botBOTTOK/getMe":
			lookups++
			if lookups == 1 || lookups == 3 {
				return jsonResponse(http.StatusBadGateway, `{"ok":false}`), nil
			}
			return jsonResponse(http.StatusOK, `{"ok":true,"result":{"id":1,"username":"Gammu_Bot"}}`), nil
		case "/botBOTTOK/setMyCommands":
			calls++
			var req setMyCommandsReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Commands) != len(DefaultBotCommands) {
				t.Fatalf("unexpected menu request: %+v, %v", req, err)
			}
			if calls > 1 {
				return jsonResponse(http.StatusTooManyRequests, `{"ok":false,"description":"rate limit"}`), nil
			}
		case "/botBOTTOK/sendMessage":
			var reply sendMessageReq
			if err := json.NewDecoder(r.Body).Decode(&reply); err != nil {
				t.Fatal(err)
			}
			replies = append(replies, reply)
		default:
			t.Fatalf("unexpected endpoint: %s", r.URL.Path)
		}
		return jsonResponse(http.StatusOK, `{"ok":true,"result":true}`), nil
	})
	h := NewCommandHandler(cfg, client, nil, nil)
	now := time.Now()
	h.now = func() time.Time { return now }
	msg := &IncomingMessage{MessageID: 7, Chat: MessageChat{ID: -1001}, From: &MessageUser{ID: 77}, Text: "/setcommand@gammu_bot"}
	h.HandleMessage(t.Context(), msg)
	if calls != 0 || len(replies) != 0 || lookups != 0 {
		t.Fatal("unauthorized user refreshed the menu")
	}
	msg.From.ID = 42
	for _, text := range []string{"/setcommand@gammu_bot", "/setcommand@other_bot", "/send@other_bot a 10086 test", "/alias@other_bot a b", "/setcommand@"} {
		msg.Text = text
		h.HandleMessage(t.Context(), msg)
	}
	if calls != 0 || len(replies) != 0 || lookups != 2 {
		t.Fatalf("unknown or foreign target dispatched: %d calls, %d lookups, %+v", calls, lookups, replies)
	}
	msg.Text = "/setcommand@gammu_bot"
	h.HandleMessage(t.Context(), msg)
	now = now.Add(6 * time.Minute)
	h.HandleMessage(t.Context(), msg)
	msg.Text = "/setcommands"
	h.HandleMessage(t.Context(), msg)
	if calls != 2 || lookups != 3 || len(replies) != 2 || replies[0].ReplyToMessageID != 7 ||
		!strings.Contains(replies[0].Text, "已刷新") || !strings.Contains(replies[1].Text, "刷新失败") {
		t.Fatalf("refresh requests: %d, replies: %+v", calls, replies)
	}
}

func TestCommandHandlerAuthStatusDevicesAndSend(t *testing.T) {
	now := time.Date(2026, 12, 9, 23, 30, 0, 0, time.Local)
	startedAt := now.Add(-2*time.Hour - 15*time.Minute)

	var mu sync.Mutex
	var replies []sendMessageReq

	client, err := NewTelegramClient(config.TelegramConfig{
		BotToken:   "BOTTOK",
		ChatIDs:    []string{"-100999"},
		APIBaseURL: "https://api.telegram.test",
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewTelegramClient: %v", err)
	}
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/botBOTTOK/getMe" {
			return jsonResponse(http.StatusOK, `{"ok":true,"result":{"id":1,"username":"gammu_bot"}}`), nil
		}
		if r.URL.Path == "/botBOTTOK/sendMessage" {
			var req sendMessageReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			replies = append(replies, req)
			mu.Unlock()
			return jsonResponse(http.StatusOK, `{"ok":true}`), nil
		}
		return jsonResponse(http.StatusOK, `{"ok":true}`), nil
	})

	ctrl := &fakeServiceController{
		startedAt: startedAt,
		version:   "v1.2.0",
		inboxMode: "merged",
		dbHealth:  store.DBHealthSnapshot{Online: true, Migrated: true, ReconnectCount: 2},
		stats:     store.QueueStats{Pending: 1, Sent: 50, Failed: 0},
		snaps: []worker.DeviceStatusSnapshot{
			{
				PhoneID:        "sim1",
				Label:          "移动主卡",
				PrimaryAlias:   "yd1",
				Aliases:        []string{"yd1", "main"},
				Port:           "/dev/ttyUSB0",
				State:          worker.StateOnline,
				ConnectedSince: now.Add(-1 * time.Hour),
				IMEI:           "860001111111111",
				ICCID:          "89860011112222333344",
				PhoneNumber:    "+8613800138000",
				Signal:         85,
				NetName:        "China Mobile",
			},
			{
				PhoneID:        "sim2",
				Label:          "联通副卡",
				Port:           "/dev/ttyUSB2",
				State:          worker.StateOffline,
				LastError:      "TTY device unavailable: file does not exist",
				ReconnectCount: 4,
			},
		},
	}

	h := NewCommandHandler(config.TelegramConfig{
		ChatIDs:        []string{"-100999"},
		AllowedUserIDs: []int64{10001},
	}, client, ctrl, nil)
	h.now = func() time.Time { return now }

	// 1. Unauthorized chat must be silently ignored.
	h.HandleMessage(context.Background(), &IncomingMessage{
		MessageID: 1,
		From:      &MessageUser{ID: 10001},
		Chat:      MessageChat{ID: -999999},
		Date:      now.Unix(),
		Text:      "/status",
	})
	// 2. Unauthorized user inside authorized chat must be silently ignored.
	h.HandleMessage(context.Background(), &IncomingMessage{
		MessageID: 2,
		From:      &MessageUser{ID: 77777},
		Chat:      MessageChat{ID: -100999},
		Date:      now.Unix(),
		Text:      "/send sim1 10086 hack",
	})
	if len(replies) != 0 {
		t.Fatalf("expected 0 replies for unauthorized callers, got %d", len(replies))
	}

	// 3. Authorized /status@gammu_bot
	h.HandleMessage(context.Background(), &IncomingMessage{
		MessageID: 3,
		From:      &MessageUser{ID: 10001},
		Chat:      MessageChat{ID: -100999},
		Date:      now.Unix(),
		Text:      "/status@gammu_bot",
	})

	// 4. Authorized /send with multiline body
	h.HandleMessage(context.Background(), &IncomingMessage{
		MessageID: 4,
		From:      &MessageUser{ID: 10001},
		Chat:      MessageChat{ID: -100999},
		Date:      now.Unix(),
		Text:      "/send sim1 +8613800138000 第一行内容\n第二行 带空格",
	})

	// 5. Stale /send sent before daemon start -> ignored with warning reply, NOT transmitted!
	h.HandleMessage(context.Background(), &IncomingMessage{
		MessageID: 5,
		From:      &MessageUser{ID: 10001},
		Chat:      MessageChat{ID: -100999},
		Date:      startedAt.Add(-10 * time.Minute).Unix(),
		Text:      "/send sim1 10086 old message",
	})

	// 6. Send failure returns error details
	ctrl.sendFn = func(context.Context, string, string, string, string) (worker.SendSMSOutcome, error) {
		return worker.SendSMSOutcome{}, errors.New("设备 sim2 当前不在线")
	}
	h.HandleMessage(context.Background(), &IncomingMessage{
		MessageID: 6,
		From:      &MessageUser{ID: 10001},
		Chat:      MessageChat{ID: -100999},
		Date:      now.Unix(),
		Text:      "/send sim2 10010 test",
	})

	// 7. Authorized /alias binds a shortcut alias for a SIM card
	h.HandleMessage(context.Background(), &IncomingMessage{
		MessageID: 7,
		From:      &MessageUser{ID: 10001},
		Chat:      MessageChat{ID: -100999},
		Date:      now.Unix(),
		Text:      "/alias /dev/ttyUSB0 boss 老板卡",
	})

	scans := 0
	ctrl.rescanFn = func(context.Context) ([]worker.USBBinding, error) {
		scans++
		return []worker.USBBinding{{ICCID: "89860011112222333344", OldPort: "ttyUSB0", Port: "ttyUSB3&4", Saved: true}}, nil
	}
	msg := &IncomingMessage{MessageID: 8, From: &MessageUser{ID: 77777}, Chat: MessageChat{ID: -100999}, Text: "/rescan"}
	h.HandleMessage(t.Context(), msg)
	msg.From.ID = 10001
	h.HandleMessage(t.Context(), msg)

	mu.Lock()
	defer mu.Unlock()
	if scans != 1 || len(replies) != 6 || !strings.Contains(replies[5].Text, "ttyUSB0 → ttyUSB3&amp;4") || !strings.Contains(replies[5].Text, "已保存 1 项绑定") {
		t.Fatalf("unexpected /rescan calls or replies: %d %+v", scans, replies)
	}

	statusReply := replies[0].Text
	if !strings.Contains(statusReply, "在线 1 / 总计 2") ||
		!strings.Contains(statusReply, "🟢 在线（重连次数：2）") ||
		!strings.Contains(statusReply, "860001111111111") ||
		!strings.Contains(statusReply, "+8613800138000") ||
		!strings.Contains(statusReply, "89860011112222333344") ||
		!strings.Contains(statusReply, "yd1, main") ||
		!strings.Contains(statusReply, "待发 1 ｜ 已发 50 ｜ 失败 0") ||
		!strings.Contains(statusReply, "离线 (重连中)") {
		t.Fatalf("unexpected /status reply:\n%s", statusReply)
	}

	// Verify /status renders offline DB cleanly when MySQL is reconnecting.
	ctrl.dbHealth = store.DBHealthSnapshot{Online: false, LastError: "connection refused"}
	offlineStatus := h.buildStatusReply(context.Background())
	if !strings.Contains(offlineStatus, "🔴 离线重连中") || !strings.Contains(offlineStatus, "安全保留在 SIM 卡") {
		t.Fatalf("expected offline DB indicator in /status, got:\n%s", offlineStatus)
	}

	sendOKReply := replies[1].Text
	if !strings.Contains(sendOKReply, "短信发送成功") || !strings.Contains(sendOKReply, "2 条") || !strings.Contains(sendOKReply, "89860011112222333344") {
		t.Fatalf("unexpected /send success reply:\n%s", sendOKReply)
	}

	staleReply := replies[2].Text
	if !strings.Contains(staleReply, "启动之前") {
		t.Fatalf("expected stale command guard reply, got:\n%s", staleReply)
	}

	failReply := replies[3].Text
	if !strings.Contains(failReply, "短信发送失败") || !strings.Contains(failReply, "当前不在线") {
		t.Fatalf("expected /send failure reply, got:\n%s", failReply)
	}

	aliasReply := replies[4].Text
	if !strings.Contains(aliasReply, "SIM 卡别名绑定成功") || !strings.Contains(aliasReply, "/send boss 10086 CXLL") {
		t.Fatalf("expected /alias success reply, got:\n%s", aliasReply)
	}

	ctrl.mu.Lock()
	defer ctrl.mu.Unlock()
	if len(ctrl.sendCalls) != 2 {
		t.Fatalf("expected exactly 2 SendSMS calls (stale ignored), got %d", len(ctrl.sendCalls))
	}
	if ctrl.sendCalls[0].text != "第一行内容\n第二行 带空格" {
		t.Fatalf("expected multiline body preserved, got %q", ctrl.sendCalls[0].text)
	}
}
