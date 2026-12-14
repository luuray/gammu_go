package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/store"
)

const maxTelegramRunes = 4000

var errQuiet = errors.New("delivery suspended for quiet hours")

// RetryAfterError indicates Telegram rate-limited the request (HTTP 429)
// and specified how long to wait before retrying.
type RetryAfterError struct {
	Duration time.Duration
	Message  string
}

func (e *RetryAfterError) Error() string {
	return fmt.Sprintf("telegram rate limited (retry_after=%s): %s", e.Duration, e.Message)
}

// Sender abstracts message delivery to Telegram (used by Dispatcher and tests).
type Sender interface {
	SendTask(ctx context.Context, task store.NotificationTask, checkpoint func(string, int) error) error
}

// TelegramClient sends formatted HTML messages and handles Bot API command polling.
type TelegramClient struct {
	httpClient *http.Client
	pollClient *http.Client
	apiBaseURL string
	botToken   string
	chatIDs    []string
	quiet      *QuietHours
}

// net/http errors include the complete request URL, and proxies may echo it
// in an API error. Strip the secret before an error can reach logs or MySQL.
func (c *TelegramClient) redactError(out *error) {
	if *out == nil || c.botToken == "" {
		return
	}
	redact := func(s string) string {
		s = strings.ReplaceAll(s, c.botToken, "[REDACTED]")
		return strings.ReplaceAll(s, url.QueryEscape(c.botToken), "[REDACTED]")
	}
	var limited *RetryAfterError
	if errors.As(*out, &limited) {
		*out = &RetryAfterError{Duration: limited.Duration, Message: redact(limited.Message)}
		return
	}
	if errors.Is(*out, context.Canceled) {
		*out = context.Canceled
		return
	}
	if errors.Is(*out, context.DeadlineExceeded) {
		*out = context.DeadlineExceeded
		return
	}
	if raw := (*out).Error(); redact(raw) != raw {
		*out = errors.New(redact(raw))
	}
}

// NewTelegramClient constructs a Telegram Bot API client with optional HTTP/SOCKS5 proxy support.
func NewTelegramClient(cfg config.TelegramConfig) (*TelegramClient, error) {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          10,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	if cfg.ProxyURL != "" {
		u, err := url.Parse(cfg.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("parse telegram proxy_url: %w", err)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			transport.Proxy = http.ProxyURL(u)
		case "socks5", "socks5h":
			dialer, err := proxy.FromURL(u, proxy.Direct)
			if err != nil {
				return nil, fmt.Errorf("build socks5 proxy dialer: %w", err)
			}
			if ctxDialer, ok := dialer.(proxy.ContextDialer); ok {
				transport.DialContext = ctxDialer.DialContext
			} else {
				transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					return dialer.Dial(network, addr)
				}
			}
		default:
			return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
		}
	}

	chatIDs := make([]string, 0, len(cfg.ChatIDs))
	seen := make(map[string]bool)
	for _, id := range cfg.ChatIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			chatIDs = append(chatIDs, trimmed)
		}
	}

	pollTimeout := cfg.CommandPollTimeout
	if pollTimeout <= 0 {
		pollTimeout = 25 * time.Second
	}

	return &TelegramClient{
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   cfg.Timeout,
		},
		pollClient: &http.Client{
			Transport: transport,
			Timeout:   pollTimeout + 15*time.Second,
		},
		apiBaseURL: strings.TrimRight(cfg.APIBaseURL, "/"),
		botToken:   cfg.BotToken,
		chatIDs:    chatIDs,
	}, nil
}

// SendTask resumes each chat independently. Stop at its first failed chunk to
// preserve order, but keep delivering to the other chats.
func (c *TelegramClient) SendTask(ctx context.Context, task store.NotificationTask, checkpoint func(string, int) error) error {
	chunks := formatTaskChunks(task)
	var failures []error
	for _, chatID := range c.chatIDs {
		for i := task.Delivered[chatID]; i < len(chunks); i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			silent := task.Silent
			if c.quiet != nil && !task.Force {
				state, now := c.quiet.state.Load(), c.quiet.now()
				if task.HoldMode != "" && state.active(now) {
					return errQuiet
				}
				switch state.policy(now, task.EventType) {
				case config.DNDDigest, config.DNDDefer, config.DNDIgnore:
					return errQuiet
				case config.DNDSilent:
					silent = true
				}
			}
			if err := c.sendMessageWithReply(ctx, chatID, 0, chunks[i], silent); err != nil {
				failures = append(failures, fmt.Errorf("chat %s chunk %d: %w", chatID, i+1, err))
				break
			}
			if checkpoint != nil {
				if err := checkpoint(chatID, i+1); err != nil {
					failures = append(failures, fmt.Errorf("record progress for chat %s: %w", chatID, err))
					break
				}
			}
		}
	}
	return errors.Join(failures...)
}

type sendMessageReq struct {
	ChatID                string `json:"chat_id"`
	Text                  string `json:"text"`
	ParseMode             string `json:"parse_mode"`
	DisableWebPagePreview bool   `json:"disable_web_page_preview"`
	DisableNotification   bool   `json:"disable_notification,omitempty"`
	ReplyToMessageID      int64  `json:"reply_to_message_id,omitempty"`
}

// BotCommand defines a Telegram Bot menu command registered via setMyCommands.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// Update represents a single update returned by Telegram getUpdates.
type Update struct {
	UpdateID int64            `json:"update_id"`
	Message  *IncomingMessage `json:"message,omitempty"`
}

// IncomingMessage represents an incoming Telegram message containing a command.
type IncomingMessage struct {
	MessageID int64        `json:"message_id"`
	From      *MessageUser `json:"from,omitempty"`
	Chat      MessageChat  `json:"chat"`
	Date      int64        `json:"date"`
	Text      string       `json:"text"`
}

// MessageUser identifies the Telegram user who sent a message.
type MessageUser struct {
	ID        int64  `json:"id"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
}

// MessageChat identifies the Telegram chat (private/group/supergroup).
type MessageChat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title,omitempty"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
}

// BotIdentity describes the authenticated Telegram bot returned by getMe.
type BotIdentity struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

type getMeResp struct {
	OK          bool        `json:"ok"`
	ErrorCode   int         `json:"error_code"`
	Description string      `json:"description"`
	Result      BotIdentity `json:"result"`
}

type setMyCommandsReq struct {
	Commands []BotCommand `json:"commands"`
}

type getUpdatesReq struct {
	Offset         int64    `json:"offset,omitempty"`
	Timeout        int      `json:"timeout"`
	AllowedUpdates []string `json:"allowed_updates,omitempty"`
}

type getUpdatesResp struct {
	OK          bool     `json:"ok"`
	ErrorCode   int      `json:"error_code"`
	Description string   `json:"description"`
	Result      []Update `json:"result"`
}

// GetMe verifies the Bot token and returns the authenticated Bot identity.
func (c *TelegramClient) GetMe(ctx context.Context) (_ BotIdentity, err error) {
	defer c.redactError(&err)
	endpoint := fmt.Sprintf("%s/bot%s/getMe", c.apiBaseURL, c.botToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return BotIdentity{}, fmt.Errorf("create getMe request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return BotIdentity{}, fmt.Errorf("call getMe: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return BotIdentity{}, fmt.Errorf("read getMe response: %w", err)
	}

	var apiResp getMeResp
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return BotIdentity{}, fmt.Errorf("decode getMe response (status=%d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !apiResp.OK {
		desc := apiResp.Description
		if desc == "" {
			desc = strings.TrimSpace(string(respBody))
		}
		return BotIdentity{}, fmt.Errorf("telegram getMe error (status=%d, code=%d): %s", resp.StatusCode, apiResp.ErrorCode, desc)
	}
	return apiResp.Result, nil
}

// GetRecentChats performs a short non-blocking getUpdates call (timeout=0) to discover
// recent private/group chats that have interacted with this Bot (used by config wizard).
func (c *TelegramClient) GetRecentChats(ctx context.Context) (_ []MessageChat, err error) {
	defer c.redactError(&err)
	bodyBytes, err := json.Marshal(getUpdatesReq{
		Offset:         -20,
		Timeout:        0,
		AllowedUpdates: []string{"message", "channel_post", "my_chat_member"},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal getUpdates payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s/bot%s/getUpdates", c.apiBaseURL, c.botToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create getUpdates request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call getUpdates: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("read getUpdates response: %w", err)
	}

	type rawRecentUpdate struct {
		Message      *IncomingMessage `json:"message,omitempty"`
		ChannelPost  *IncomingMessage `json:"channel_post,omitempty"`
		MyChatMember *struct {
			Chat MessageChat `json:"chat"`
		} `json:"my_chat_member,omitempty"`
	}
	var apiResp struct {
		OK          bool              `json:"ok"`
		ErrorCode   int               `json:"error_code"`
		Description string            `json:"description"`
		Result      []rawRecentUpdate `json:"result"`
	}
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return nil, fmt.Errorf("decode getUpdates response (status=%d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !apiResp.OK {
		return nil, fmt.Errorf("telegram getUpdates error (status=%d, code=%d): %s", resp.StatusCode, apiResp.ErrorCode, apiResp.Description)
	}

	seen := make(map[int64]struct{})
	var chats []MessageChat
	addChat := func(ch MessageChat) {
		if ch.ID == 0 {
			return
		}
		if _, dup := seen[ch.ID]; dup {
			return
		}
		seen[ch.ID] = struct{}{}
		chats = append(chats, ch)
	}
	for _, u := range apiResp.Result {
		if u.Message != nil {
			addChat(u.Message.Chat)
		}
		if u.ChannelPost != nil {
			addChat(u.ChannelPost.Chat)
		}
		if u.MyChatMember != nil {
			addChat(u.MyChatMember.Chat)
		}
	}
	return chats, nil
}

// SetMyCommands registers the Bot's command menu with Telegram.
func (c *TelegramClient) SetMyCommands(ctx context.Context, cmds []BotCommand) (err error) {
	defer c.redactError(&err)
	bodyBytes, err := json.Marshal(setMyCommandsReq{Commands: cmds})
	if err != nil {
		return fmt.Errorf("marshal setMyCommands payload: %w", err)
	}
	endpoint := fmt.Sprintf("%s/bot%s/setMyCommands", c.apiBaseURL, c.botToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("create setMyCommands request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call setMyCommands: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return fmt.Errorf("read setMyCommands response: %w", err)
	}

	var apiResp telegramAPIResp
	_ = json.Unmarshal(respBody, &apiResp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !apiResp.OK {
		desc := apiResp.Description
		if desc == "" {
			desc = strings.TrimSpace(string(respBody))
		}
		return fmt.Errorf("telegram setMyCommands error (status=%d, code=%d): %s", resp.StatusCode, apiResp.ErrorCode, desc)
	}
	return nil
}

// GetUpdates long-polls Telegram for incoming message updates starting at offset.
func (c *TelegramClient) GetUpdates(ctx context.Context, offset int64, timeoutSec int) (_ []Update, err error) {
	defer c.redactError(&err)
	if timeoutSec <= 0 {
		timeoutSec = 25
	}
	bodyBytes, err := json.Marshal(getUpdatesReq{
		Offset:         offset,
		Timeout:        timeoutSec,
		AllowedUpdates: []string{"message"},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal getUpdates payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s/bot%s/getUpdates", c.apiBaseURL, c.botToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create getUpdates request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := c.pollClient
	if client == nil {
		client = c.httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call getUpdates: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("read getUpdates response: %w", err)
	}

	var apiResp getUpdatesResp
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return nil, fmt.Errorf("decode getUpdates response (status=%d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !apiResp.OK {
		return nil, fmt.Errorf("telegram getUpdates error (status=%d, code=%d): %s", resp.StatusCode, apiResp.ErrorCode, apiResp.Description)
	}
	return apiResp.Result, nil
}

// SendReplyHTML sends an HTML-formatted reply to a specific chat (optionally replying to a message ID).
func (c *TelegramClient) SendReplyHTML(ctx context.Context, chatID string, replyToMessageID int64, htmlText string) error {
	chunks := splitHTMLMessage(htmlText, maxTelegramRunes)
	for i, chunk := range chunks {
		replyID := int64(0)
		if i == 0 {
			replyID = replyToMessageID
		}
		if err := c.sendMessageWithReply(ctx, chatID, replyID, chunk, false); err != nil {
			return err
		}
	}
	return nil
}

func (c *TelegramClient) sendMessageWithReply(ctx context.Context, chatID string, replyToMessageID int64, text string, silent bool) (err error) {
	defer c.redactError(&err)
	payload := sendMessageReq{
		ChatID:                chatID,
		Text:                  text,
		ParseMode:             "HTML",
		DisableWebPagePreview: true,
		DisableNotification:   silent,
		ReplyToMessageID:      replyToMessageID,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal telegram payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", c.apiBaseURL, c.botToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("create telegram request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("send telegram request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return fmt.Errorf("read telegram response: %w", err)
	}

	var apiResp telegramAPIResp
	_ = json.Unmarshal(respBody, &apiResp)

	if resp.StatusCode == http.StatusTooManyRequests || apiResp.ErrorCode == http.StatusTooManyRequests {
		waitSec := apiResp.Parameters.RetryAfter
		if waitSec <= 0 {
			waitSec = 5
		}
		return &RetryAfterError{
			Duration: time.Duration(waitSec) * time.Second,
			Message:  apiResp.Description,
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !apiResp.OK {
		desc := apiResp.Description
		if desc == "" {
			desc = strings.TrimSpace(string(respBody))
		}
		return fmt.Errorf("telegram API error (status=%d, code=%d): %s", resp.StatusCode, apiResp.ErrorCode, desc)
	}

	return nil
}

// formatTaskChunks formats an SMS or device alert into one or more Telegram HTML messages,
// ensuring all dynamic fields are HTML-escaped and each chunk stays below Telegram's 4096-rune cap.
func formatTaskChunks(task store.NotificationTask) []string {
	if task.Summary != "" || task.EventType == store.EventTypeDBAlert {
		body := task.Summary
		if body == "" {
			body = task.Content
		}
		chunks := splitRunesForHTML(body, maxTelegramRunes)
		for i := range chunks {
			chunks[i] = html.EscapeString(chunks[i])
		}
		return chunks
	}
	timeStr := task.ReceivingTime.Format("2006-01-02 15:04:05")

	var header strings.Builder
	if task.EventType == store.EventTypeDeviceAlert {
		header.WriteString("<b>🔔 串口设备状态通知</b>\n")
		header.WriteString("━━━━━━━━━━━━━━\n")
		if task.DeviceLabel != "" || task.PhoneID != "" {
			header.WriteString(fmt.Sprintf("<b>📱 设备：</b>%s", html.EscapeString(deviceDisplayName(task.DeviceLabel, task.PhoneID))))
			header.WriteString("\n")
		}
		if task.DevicePort != "" {
			header.WriteString(fmt.Sprintf("<b>🔌 端口：</b><code>%s</code>\n", html.EscapeString(task.DevicePort)))
		}
		header.WriteString(fmt.Sprintf("<b>🕒 时间：</b>%s\n", html.EscapeString(timeStr)))
		header.WriteString("━━━━━━━━━━━━━━\n")
	} else {
		header.WriteString("<b>📩 新短信通知</b>\n")
		header.WriteString("━━━━━━━━━━━━━━\n")
		header.WriteString(fmt.Sprintf("<b>💳 接收卡：</b>%s\n", html.EscapeString(deviceDisplayName(task.DeviceLabel, task.PhoneID))))
		if task.SIMNumber != "" {
			header.WriteString(fmt.Sprintf("<b>📞 本机号：</b><code>%s</code>\n", html.EscapeString(task.SIMNumber)))
		}
		if task.SIMICCID != "" {
			header.WriteString(fmt.Sprintf("<b>🔢 ICCID：</b><code>%s</code>\n", html.EscapeString(task.SIMICCID)))
		}
		if task.DevicePort != "" {
			header.WriteString(fmt.Sprintf("<b>🔌 物理口：</b><code>%s</code>\n", html.EscapeString(task.DevicePort)))
		}
		header.WriteString(fmt.Sprintf("<b>👤 发件人：</b><code>%s</code>\n", html.EscapeString(task.SenderNumber)))
		header.WriteString(fmt.Sprintf("<b>🕒 时间：</b>%s\n", html.EscapeString(timeStr)))
		if task.PartInfo != "" && task.PartInfo != "1/1" {
			header.WriteString(fmt.Sprintf("<b>🧩 分片：</b>%s\n", html.EscapeString(task.PartInfo)))
		}
		header.WriteString("━━━━━━━━━━━━━━\n")
	}

	headerStr := header.String()
	escapedBody := html.EscapeString(task.Content)
	full := headerStr + escapedBody
	if len([]rune(full)) <= maxTelegramRunes {
		return []string{full}
	}

	// Split raw content into rune-safe segments so escaping never splits an HTML entity (&amp; / &lt;).
	headerRunes := len([]rune(headerStr))
	budget := maxTelegramRunes - headerRunes - 32
	if budget < 200 {
		budget = 200
	}

	rawChunks := splitRunesForHTML(task.Content, budget)
	result := make([]string, 0, len(rawChunks))
	for i, part := range rawChunks {
		if i == 0 {
			result = append(result, fmt.Sprintf("%s%s", headerStr, html.EscapeString(part)))
		} else {
			result = append(result, fmt.Sprintf("<b>[续 %d/%d]</b>\n%s", i+1, len(rawChunks), html.EscapeString(part)))
		}
	}
	return result
}

func deviceDisplayName(label, phoneID string) string {
	if label == "" {
		return phoneID
	}
	if phoneID == "" || label == phoneID {
		return label
	}
	return fmt.Sprintf("%s [%s]", label, phoneID)
}

func splitRunesForHTML(s string, maxEscapedRunes int) []string {
	var chunks []string
	var cur strings.Builder
	curEscLen := 0

	for _, r := range s {
		esc := html.EscapeString(string(r))
		escLen := len([]rune(esc))
		if curEscLen > 0 && curEscLen+escLen > maxEscapedRunes {
			chunks = append(chunks, cur.String())
			cur.Reset()
			curEscLen = 0
		}
		cur.WriteRune(r)
		curEscLen += escLen
	}
	if cur.Len() > 0 || len(chunks) == 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}

func splitHTMLMessage(s string, maxRunes int) []string {
	if len([]rune(s)) <= maxRunes {
		return []string{s}
	}
	lines := strings.Split(s, "\n")
	var chunks []string
	var cur strings.Builder
	curRunes := 0
	for _, line := range lines {
		lineRunes := len([]rune(line))
		if curRunes > 0 && curRunes+1+lineRunes > maxRunes {
			chunks = append(chunks, cur.String())
			cur.Reset()
			curRunes = 0
		}
		if curRunes > 0 {
			cur.WriteByte('\n')
			curRunes++
		}
		cur.WriteString(line)
		curRunes += lineRunes
	}
	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}

type telegramAPIResp struct {
	OK          bool   `json:"ok"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// ExtractRetryAfter checks if an error is a Telegram RetryAfterError.
func ExtractRetryAfter(err error) (time.Duration, bool) {
	var ra *RetryAfterError
	if errors.As(err, &ra) {
		return ra.Duration, true
	}
	return 0, false
}
