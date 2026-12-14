package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/store"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}
}

func TestTelegramClientHTMLEscapingMultiChatAndChunking(t *testing.T) {
	var mu sync.Mutex
	var received []sendMessageReq

	client, err := NewTelegramClient(config.TelegramConfig{
		BotToken:   "TEST_TOKEN",
		ChatIDs:    []string{"-1001", "-1002"},
		APIBaseURL: "https://api.telegram.test",
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewTelegramClient: %v", err)
	}
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/botTEST_TOKEN/sendMessage" {
			t.Errorf("unexpected path %q", r.URL.Path)
			return jsonResponse(http.StatusNotFound, `{"ok":false}`), nil
		}
		var req sendMessageReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode body: %v", err)
			return jsonResponse(http.StatusBadRequest, `{"ok":false}`), nil
		}
		mu.Lock()
		received = append(received, req)
		mu.Unlock()
		return jsonResponse(http.StatusOK, `{"ok":true,"result":{"message_id":1}}`), nil
	})

	task := store.NotificationTask{
		ID:            1,
		EventType:     store.EventTypeSMS,
		PhoneID:       "sim1",
		DeviceLabel:   "测试<主卡>&1",
		DevicePort:    "/dev/ttyUSB0",
		SIMICCID:      "89860011112222333344",
		SIMNumber:     "+8613800138000",
		SenderNumber:  "+8610086",
		ReceivingTime: time.Date(2026, 12, 9, 23, 0, 0, 0, time.Local),
		Content:       "验证码 <123456> & 请勿泄露",
		PartInfo:      "2/2",
	}

	if err := client.SendTask(context.Background(), task, nil); err != nil {
		t.Fatalf("SendTask: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("expected 2 requests (2 chats), got %d", len(received))
	}
	if !strings.Contains(received[0].Text, "&lt;123456&gt; &amp;") {
		t.Errorf("expected HTML-escaped content, got: %s", received[0].Text)
	}
	if !strings.Contains(received[0].Text, "测试&lt;主卡&gt;&amp;1 [sim1]") {
		t.Errorf("expected HTML-escaped device label, got: %s", received[0].Text)
	}
	if !strings.Contains(received[0].Text, "+8613800138000") || !strings.Contains(received[0].Text, "89860011112222333344") {
		t.Errorf("expected SIM number and ICCID in SMS push card, got: %s", received[0].Text)
	}

	// Test >4000 rune chunking
	longTask := task
	longTask.Content = strings.Repeat("长", 5000)
	chunks := formatTaskChunks(longTask)
	if len(chunks) < 2 {
		t.Fatalf("expected long SMS to split into >=2 chunks, got %d", len(chunks))
	}
	for i, ch := range chunks {
		if len([]rune(ch)) > 4096 {
			t.Errorf("chunk %d exceeds 4096 runes: %d", i, len([]rune(ch)))
		}
	}
}

func TestTelegramClientRateLimit429(t *testing.T) {
	client, err := NewTelegramClient(config.TelegramConfig{
		BotToken:   "TOK",
		ChatIDs:    []string{"123"},
		APIBaseURL: "https://api.telegram.test",
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewTelegramClient: %v", err)
	}
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(
			http.StatusTooManyRequests,
			`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 17","parameters":{"retry_after":17}}`,
		), nil
	})

	err = client.SendTask(context.Background(), store.NotificationTask{
		EventType:     store.EventTypeSMS,
		PhoneID:       "sim1",
		SenderNumber:  "10086",
		ReceivingTime: time.Now(),
		Content:       "hi",
	}, nil)
	ra, ok := ExtractRetryAfter(err)
	if !ok {
		t.Fatalf("expected RetryAfterError, got %v", err)
	}
	if ra != 17*time.Second {
		t.Fatalf("expected retry_after 17s, got %v", ra)
	}
}

func TestBotErrorsDoNotExposeToken(t *testing.T) {
	const token = "1234:TEST_SECRET"
	c, err := NewTelegramClient(config.TelegramConfig{
		APIBaseURL: "https://example.invalid", BotToken: token, ChatIDs: []string{"123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})
	c.pollClient.Transport = c.httpClient.Transport
	ctx := t.Context()
	_, meErr := c.GetMe(ctx)
	_, chatsErr := c.GetRecentChats(ctx)
	_, pollErr := c.GetUpdates(ctx, 0, 1)
	for _, err := range []error{meErr, chatsErr, pollErr, c.SetMyCommands(ctx, nil), c.SendReplyHTML(ctx, "123", 0, "test")} {
		if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("unexpected transport error: %v", err)
		}
	}
	c.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(429, `{"description":"1234%3ATEST_SECRET","parameters":{"retry_after":20}}`), nil
	})
	err = c.SendTask(ctx, store.NotificationTask{Content: "test"}, nil)
	if d, ok := ExtractRetryAfter(err); !ok || d != 20*time.Second || strings.Contains(err.Error(), "TEST_SECRET") {
		t.Fatalf("unsafe or missing retry information: %v", err)
	}
}

func TestTelegramClientProxyConfiguration(t *testing.T) {
	for _, proxyURL := range []string{
		"http://127.0.0.1:7890",
		"https://127.0.0.1:7890",
		"socks5://127.0.0.1:1080",
		"socks5h://user:pass@127.0.0.1:1080",
	} {
		if _, err := NewTelegramClient(config.TelegramConfig{
			BotToken:   "TOK",
			ChatIDs:    []string{"123"},
			ProxyURL:   proxyURL,
			APIBaseURL: "https://api.telegram.org",
			Timeout:    5 * time.Second,
		}); err != nil {
			t.Fatalf("NewTelegramClient(%s) failed: %v", proxyURL, err)
		}
	}
}

type fakeNotifyStore struct {
	mu           sync.Mutex
	tasks        []store.NotificationTask
	sentIDs      []int64
	retryUpdates int
	failedIDs    []int64
}

func (f *fakeNotifyStore) RecordNotificationProgress(_ context.Context, queueID int64, chatID string, delivered int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.tasks {
		task := &f.tasks[i]
		if task.ID == queueID {
			if task.Delivered == nil {
				task.Delivered = map[string]int{}
			}
			task.Delivered[chatID] = delivered
			return nil
		}
	}
	return errors.New("task not found")
}

func (f *fakeNotifyStore) FetchPendingNotifications(_ context.Context, limit int) ([]store.NotificationTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.tasks) == 0 {
		return nil, nil
	}
	out := make([]store.NotificationTask, len(f.tasks))
	copy(out, f.tasks)
	return out, nil
}

func (f *fakeNotifyStore) MarkNotificationSent(_ context.Context, queueID, _ int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentIDs = append(f.sentIDs, queueID)
	f.tasks = nil
	return nil
}

func (f *fakeNotifyStore) MarkNotificationRetry(_ context.Context, queueID int64, _ time.Time, _ string, markFailed bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retryUpdates++
	if markFailed {
		f.failedIDs = append(f.failedIDs, queueID)
		f.tasks = nil
	} else if len(f.tasks) > 0 {
		f.tasks[0].RetryCount++
	}
	return nil
}

func TestDispatcherRetryAndSuccess(t *testing.T) {
	var attempts atomic.Int32
	client, err := NewTelegramClient(config.TelegramConfig{
		BotToken:   "TOK",
		ChatIDs:    []string{"123"},
		APIBaseURL: "https://api.telegram.test",
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewTelegramClient: %v", err)
	}
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := attempts.Add(1)
		if n == 1 {
			return jsonResponse(http.StatusInternalServerError, `{"ok":false,"description":"temporary failure"}`), nil
		}
		return jsonResponse(http.StatusOK, `{"ok":true}`), nil
	})

	st := &fakeNotifyStore{
		tasks: []store.NotificationTask{
			{
				ID:            99,
				InboxID:       10,
				EventType:     store.EventTypeSMS,
				PhoneID:       "sim1",
				SenderNumber:  "10086",
				ReceivingTime: time.Now(),
				Content:       "hello",
			},
		},
	}

	disp := NewDispatcher(st, client, nil, 5, 30*time.Millisecond)
	disp.baseBackoff = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	disp.Start(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		done := len(st.sentIDs) == 1
		st.mu.Unlock()
		if done {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	cancel()
	disp.Wait()

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.sentIDs) != 1 || st.sentIDs[0] != 99 {
		t.Fatalf("expected queue_id 99 to be delivered after retry, got sentIDs=%v retries=%d", st.sentIDs, st.retryUpdates)
	}
	if st.retryUpdates < 1 {
		t.Fatalf("expected at least 1 retry recorded before success")
	}
}

func TestDispatcherResumesEachChatAfterRestart(t *testing.T) {
	task := store.NotificationTask{ID: 1, Content: strings.Repeat("长", 5000)}
	st := &fakeNotifyStore{tasks: []store.NotificationTask{task}}
	var calls []string
	attempt := func(fail bool) {
		t.Helper()
		c, err := NewTelegramClient(config.TelegramConfig{
			APIBaseURL: "https://example.invalid", BotToken: "test", ChatIDs: []string{"A", "B", "C", " A "},
		})
		if err != nil {
			t.Fatal(err)
		}
		c.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req sendMessageReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			chunk := "1"
			if strings.HasPrefix(req.Text, "<b>[续 ") {
				chunk = "2"
			}
			calls = append(calls, req.ChatID+chunk)
			if fail && req.ChatID == "B" && chunk == "2" {
				return jsonResponse(503, `{"ok":false}`), nil
			}
			return jsonResponse(200, `{"ok":true}`), nil
		})
		NewDispatcher(st, c, nil, 3, time.Second).drain(t.Context())
	}
	attempt(true)
	attempt(false)
	if got := strings.Join(calls, " "); got != "A1 A2 B1 B2 C1 C2 B2" {
		t.Fatalf("unexpected delivery sequence: %s", got)
	}
	if len(st.sentIDs) != 1 || st.retryUpdates != 1 {
		t.Fatalf("sent=%v retries=%d", st.sentIDs, st.retryUpdates)
	}
}

func TestTelegramClientGetMeAndGetRecentChats(t *testing.T) {
	client, err := NewTelegramClient(config.TelegramConfig{
		BotToken:   "123:ABC",
		APIBaseURL: "https://api.telegram.test",
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewTelegramClient: %v", err)
	}

	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			return jsonResponse(http.StatusOK, `{"ok":true,"result":{"id":777,"username":"sms_gw_bot","first_name":"SMS Bot"}}`), nil
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			return jsonResponse(http.StatusOK, `{"ok":true,"result":[
				{"update_id":1,"message":{"message_id":10,"chat":{"id":10001,"type":"private","username":"alice","first_name":"Alice"},"text":"/start"}},
				{"update_id":2,"message":{"message_id":11,"chat":{"id":-10099887766,"type":"supergroup","title":"SMS Alerts"},"text":"hi"}},
				{"update_id":3,"message":{"message_id":12,"chat":{"id":10001,"type":"private","username":"alice","first_name":"Alice"},"text":"again"}}
			]}`), nil
		default:
			return jsonResponse(http.StatusNotFound, `{"ok":false}`), nil
		}
	})

	me, err := client.GetMe(context.Background())
	if err != nil {
		t.Fatalf("GetMe failed: %v", err)
	}
	if me.Username != "sms_gw_bot" || me.ID != 777 {
		t.Fatalf("unexpected BotIdentity: %+v", me)
	}

	chats, err := client.GetRecentChats(context.Background())
	if err != nil {
		t.Fatalf("GetRecentChats failed: %v", err)
	}
	if len(chats) != 2 {
		t.Fatalf("expected 2 deduplicated chats, got %d: %+v", len(chats), chats)
	}
	if chats[0].ID != 10001 || chats[1].ID != -10099887766 || chats[1].Title != "SMS Alerts" {
		t.Fatalf("unexpected chats: %+v", chats)
	}
}
