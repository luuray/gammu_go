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
	SendTask(ctx context.Context, task store.NotificationTask) error
}

// TelegramClient sends formatted HTML messages to one or more Telegram chats.
type TelegramClient struct {
	httpClient *http.Client
	apiBaseURL string
	botToken   string
	chatIDs    []string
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
	for _, id := range cfg.ChatIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			chatIDs = append(chatIDs, trimmed)
		}
	}

	return &TelegramClient{
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   cfg.Timeout,
		},
		apiBaseURL: strings.TrimRight(cfg.APIBaseURL, "/"),
		botToken:   cfg.BotToken,
		chatIDs:    chatIDs,
	}, nil
}

// SendTask formats a notification task and delivers it to every configured chat ID.
func (c *TelegramClient) SendTask(ctx context.Context, task store.NotificationTask) error {
	chunks := formatTaskChunks(task)
	for _, chatID := range c.chatIDs {
		for _, text := range chunks {
			if err := c.sendMessage(ctx, chatID, text); err != nil {
				return err
			}
		}
	}
	return nil
}

type sendMessageReq struct {
	ChatID                string `json:"chat_id"`
	Text                  string `json:"text"`
	ParseMode             string `json:"parse_mode"`
	DisableWebPagePreview bool   `json:"disable_web_page_preview"`
}

type telegramAPIResp struct {
	OK          bool   `json:"ok"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func (c *TelegramClient) sendMessage(ctx context.Context, chatID, text string) error {
	payload := sendMessageReq{
		ChatID:                chatID,
		Text:                  text,
		ParseMode:             "HTML",
		DisableWebPagePreview: true,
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
		header.WriteString(fmt.Sprintf("<b>📱 设备：</b>%s\n", html.EscapeString(deviceDisplayName(task.DeviceLabel, task.PhoneID))))
		if task.DevicePort != "" {
			header.WriteString(fmt.Sprintf("<b>🔌 端口：</b><code>%s</code>\n", html.EscapeString(task.DevicePort)))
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

// ExtractRetryAfter checks if an error is a Telegram RetryAfterError.
func ExtractRetryAfter(err error) (time.Duration, bool) {
	var ra *RetryAfterError
	if errors.As(err, &ra) {
		return ra.Duration, true
	}
	return 0, false
}
