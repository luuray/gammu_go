package notifier

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/store"
	"github.com/luuray/gammu_go/internal/worker"
)

var validRecipientRegexp = regexp.MustCompile(`^\+?[0-9]{3,20}$`)

// DefaultBotCommands lists the commands registered with Telegram via setMyCommands.
var DefaultBotCommands = []BotCommand{
	{Command: "status", Description: "查看服务运行状态与所有 TTY 串口详情"},
	{Command: "devices", Description: "列出可用发信设备 ID 与当前在线状态"},
	{Command: "send", Description: "使用指定设备发短信: /send <设备ID> <号码> <内容>"},
	{Command: "help", Description: "查看机器人命令说明与使用示例"},
}

// BotCommandAPI abstracts the Telegram Bot endpoints needed by CommandHandler.
type BotCommandAPI interface {
	SetMyCommands(ctx context.Context, cmds []BotCommand) error
	GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error)
	SendReplyHTML(ctx context.Context, chatID string, replyToMessageID int64, htmlText string) error
}

// ServiceController bridges CommandHandler with the daemon's live TTY manager and store.
type ServiceController interface {
	StartedAt() time.Time
	Version() string
	InboxStorageMode() string
	DeviceSnapshots() []worker.DeviceStatusSnapshot
	QueueStats(ctx context.Context) (store.QueueStats, error)
	SendSMS(ctx context.Context, phoneID, recipient, text, creatorID string) (worker.SendSMSOutcome, error)
}

// CommandHandler registers Bot commands via setMyCommands and long-polls getUpdates
// to execute authorized /status, /devices, /send, and /help requests.
type CommandHandler struct {
	api            BotCommandAPI
	ctrl           ServiceController
	logger         *slog.Logger
	allowedChats   map[string]struct{}
	allowedUsers   map[int64]struct{}
	pollTimeoutSec int
	sendTimeout    time.Duration
	now            func() time.Time

	wg sync.WaitGroup
}

// NewCommandHandler constructs a Telegram Bot command handler with chat/user authorization.
func NewCommandHandler(
	cfg config.TelegramConfig,
	api BotCommandAPI,
	ctrl ServiceController,
	logger *slog.Logger,
) *CommandHandler {
	if logger == nil {
		logger = slog.Default()
	}

	allowedChats := make(map[string]struct{}, len(cfg.ChatIDs))
	for _, id := range cfg.ChatIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			allowedChats[trimmed] = struct{}{}
		}
	}

	allowedUsers := make(map[int64]struct{}, len(cfg.AllowedUserIDs))
	for _, uid := range cfg.AllowedUserIDs {
		if uid != 0 {
			allowedUsers[uid] = struct{}{}
		}
	}

	pollSec := int(cfg.CommandPollTimeout.Seconds())
	if pollSec <= 0 {
		pollSec = 25
	}
	if pollSec > 50 {
		pollSec = 50
	}

	return &CommandHandler{
		api:            api,
		ctrl:           ctrl,
		logger:         logger,
		allowedChats:   allowedChats,
		allowedUsers:   allowedUsers,
		pollTimeoutSec: pollSec,
		sendTimeout:    90 * time.Second,
		now:            time.Now,
	}
}

// Start begins asynchronous command menu registration and the getUpdates polling loop.
func (h *CommandHandler) Start(ctx context.Context) {
	h.wg.Add(2)
	go func() {
		defer h.wg.Done()
		h.registerCommandsLoop(ctx)
	}()
	go func() {
		defer h.wg.Done()
		h.pollUpdatesLoop(ctx)
	}()
}

// Wait blocks until command registration and update polling goroutines exit.
func (h *CommandHandler) Wait() {
	h.wg.Wait()
}

func (h *CommandHandler) registerCommandsLoop(ctx context.Context) {
	backoff := 3 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		if err := h.api.SetMyCommands(ctx, DefaultBotCommands); err == nil {
			h.logger.Info("registered Telegram bot commands successfully", "count", len(DefaultBotCommands))
			return
		} else if ctx.Err() == nil {
			h.logger.Warn("register Telegram bot commands failed, will retry", "error", err, "retry_in", backoff.String())
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < time.Minute {
			backoff *= 2
			if backoff > time.Minute {
				backoff = time.Minute
			}
		}
	}
}

func (h *CommandHandler) pollUpdatesLoop(ctx context.Context) {
	var offset int64
	errBackoff := 2 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		updates, err := h.api.GetUpdates(ctx, offset, h.pollTimeoutSec)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			h.logger.Warn("telegram getUpdates failed, retrying", "error", err, "retry_in", errBackoff.String())
			timer := time.NewTimer(errBackoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if errBackoff < 30*time.Second {
				errBackoff *= 2
				if errBackoff > 30*time.Second {
					errBackoff = 30 * time.Second
				}
			}
			continue
		}

		errBackoff = 2 * time.Second
		for _, upd := range updates {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			if upd.Message != nil {
				h.HandleMessage(ctx, upd.Message)
			}
		}
	}
}

// HandleMessage authorizes and dispatches a single incoming Telegram message.
func (h *CommandHandler) HandleMessage(ctx context.Context, msg *IncomingMessage) {
	if msg == nil {
		return
	}
	rawText := strings.TrimSpace(msg.Text)
	if !strings.HasPrefix(rawText, "/") {
		return
	}

	chatID := strconv.FormatInt(msg.Chat.ID, 10)
	var userID int64
	if msg.From != nil {
		userID = msg.From.ID
	}

	if !h.isAuthorized(chatID, userID) {
		h.logger.Warn("ignored unauthorized Telegram bot command",
			"chat_id", chatID,
			"user_id", userID,
		)
		return
	}

	cmd, rest := parseCommandToken(rawText)
	switch cmd {
	case "status":
		h.reply(ctx, chatID, msg.MessageID, h.buildStatusReply(ctx))
	case "devices":
		h.reply(ctx, chatID, msg.MessageID, h.buildDevicesReply())
	case "send":
		h.handleSendCommand(ctx, chatID, userID, msg, rest)
	case "help", "start":
		h.reply(ctx, chatID, msg.MessageID, h.buildHelpReply())
	default:
		h.reply(ctx, chatID, msg.MessageID,
			fmt.Sprintf("❓ 未知命令 <code>/%s</code>，发送 /help 查看可用命令。", html.EscapeString(cmd)))
	}
}

func (h *CommandHandler) isAuthorized(chatID string, userID int64) bool {
	if _, ok := h.allowedChats[chatID]; !ok {
		return false
	}
	if len(h.allowedUsers) > 0 {
		if _, ok := h.allowedUsers[userID]; !ok {
			return false
		}
	}
	return true
}

func (h *CommandHandler) reply(ctx context.Context, chatID string, replyToMsgID int64, htmlText string) {
	if err := h.api.SendReplyHTML(ctx, chatID, replyToMsgID, htmlText); err != nil && ctx.Err() == nil {
		h.logger.Warn("send Telegram command reply failed", "chat_id", chatID, "error", err)
	}
}

func (h *CommandHandler) buildStatusReply(ctx context.Context) string {
	now := h.now()
	uptime := now.Sub(h.ctrl.StartedAt()).Truncate(time.Second)
	if uptime < 0 {
		uptime = 0
	}

	snaps := h.ctrl.DeviceSnapshots()
	onlineCount := 0
	for _, s := range snaps {
		if s.State == worker.StateOnline {
			onlineCount++
		}
	}

	var b strings.Builder
	b.WriteString("<b>📊 gammu-smsd-go 服务状态</b>\n")
	b.WriteString("━━━━━━━━━━━━━━\n")
	b.WriteString(fmt.Sprintf("<b>版本：</b><code>%s</code>\n", html.EscapeString(h.ctrl.Version())))
	b.WriteString(fmt.Sprintf("<b>运行时长：</b>%s\n", html.EscapeString(formatDurationHuman(uptime))))
	b.WriteString(fmt.Sprintf("<b>入库模式：</b><code>%s</code>\n", html.EscapeString(h.ctrl.InboxStorageMode())))

	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	qStats, qErr := h.ctrl.QueueStats(qCtx)
	cancel()
	if qErr != nil {
		b.WriteString(fmt.Sprintf("<b>推送队列：</b>查询失败 (%s)\n", html.EscapeString(qErr.Error())))
	} else {
		b.WriteString(fmt.Sprintf("<b>推送队列：</b>待发 %d ｜ 已发 %d ｜ 失败 %d\n", qStats.Pending, qStats.Sent, qStats.Failed))
	}

	b.WriteString(fmt.Sprintf("<b>串口汇总：</b>在线 %d / 总计 %d\n", onlineCount, len(snaps)))
	b.WriteString("━━━━━━━━━━━━━━\n")

	for _, s := range snaps {
		icon := "🟡 初始化中"
		switch s.State {
		case worker.StateOnline:
			icon = "🟢 在线"
		case worker.StateOffline:
			icon = "🔴 离线 (重连中)"
		}
		b.WriteString(fmt.Sprintf("<b>%s</b> %s\n", icon, html.EscapeString(deviceDisplayName(s.Label, s.PhoneID))))
		b.WriteString(fmt.Sprintf("  端口：<code>%s</code>\n", html.EscapeString(s.Port)))
		if s.State == worker.StateOnline {
			sigStr := "未知"
			if s.Signal >= 0 {
				sigStr = fmt.Sprintf("%d%%", s.Signal)
			}
			netStr := s.NetName
			if netStr == "" {
				netStr = "-"
			}
			imeiStr := s.IMEI
			if imeiStr == "" {
				imeiStr = "-"
			}
			phoneStr := s.PhoneNumber
			if phoneStr == "" {
				phoneStr = "-"
			}
			iccidStr := s.ICCID
			if iccidStr == "" {
				iccidStr = "-"
			}
			connFor := now.Sub(s.ConnectedSince).Truncate(time.Second)
			if connFor < 0 {
				connFor = 0
			}
			b.WriteString(fmt.Sprintf("  号码：<code>%s</code> ｜ ICCID：<code>%s</code>\n",
				html.EscapeString(phoneStr), html.EscapeString(iccidStr)))
			b.WriteString(fmt.Sprintf("  运营商：%s ｜ 信号：%s ｜ IMEI：<code>%s</code>\n",
				html.EscapeString(netStr), html.EscapeString(sigStr), html.EscapeString(imeiStr)))
			b.WriteString(fmt.Sprintf("  在线时长：%s ｜ 重连次数：%d ｜ 待拼长短信：%d\n",
				html.EscapeString(formatDurationHuman(connFor)), s.ReconnectCount, s.PendingMultipart))
		} else {
			errMsg := s.LastError
			if errMsg == "" {
				errMsg = "等待串口就绪"
			}
			b.WriteString(fmt.Sprintf("  状态说明：%s（重连次数：%d）\n", html.EscapeString(errMsg), s.ReconnectCount))
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func (h *CommandHandler) buildDevicesReply() string {
	snaps := h.ctrl.DeviceSnapshots()
	var b strings.Builder
	b.WriteString("<b>📱 可用 TTY 串口设备列表</b>\n")
	b.WriteString("━━━━━━━━━━━━━━\n")

	exampleID := "sim1"
	pickedOnline := false
	for i, s := range snaps {
		if i == 0 {
			exampleID = s.PhoneID
		}
		if !pickedOnline && s.State == worker.StateOnline {
			exampleID = s.PhoneID
			pickedOnline = true
		}
		dot := "🟡"
		if s.State == worker.StateOnline {
			dot = "🟢"
		} else if s.State == worker.StateOffline {
			dot = "🔴"
		}
		simSuffix := ""
		if s.PhoneNumber != "" {
			simSuffix = fmt.Sprintf(" ｜ 号码: <code>%s</code>", html.EscapeString(s.PhoneNumber))
		} else if s.ICCID != "" {
			simSuffix = fmt.Sprintf(" ｜ ICCID: <code>%s</code>", html.EscapeString(s.ICCID))
		}
		b.WriteString(fmt.Sprintf("%s <code>%s</code> — %s (<code>%s</code>)%s\n",
			dot, html.EscapeString(s.PhoneID), html.EscapeString(s.Label), html.EscapeString(s.Port), simSuffix))
	}
	b.WriteString("━━━━━━━━━━━━━━\n")
	b.WriteString(fmt.Sprintf("发信示例：\n<code>/send %s 10086 查询余额</code>", html.EscapeString(exampleID)))
	return b.String()
}

func (h *CommandHandler) handleSendCommand(ctx context.Context, chatID string, userID int64, msg *IncomingMessage, rest string) {
	// Guard against stale /send commands queued while the daemon was powered off.
	if msg.Date > 0 {
		msgTime := time.Unix(msg.Date, 0)
		if msgTime.Before(h.ctrl.StartedAt().Add(-2 * time.Minute)) {
			h.reply(ctx, chatID, msg.MessageID,
				"⚠️ 该 <code>/send</code> 指令发送于服务本次启动之前，为防止重复或误发已忽略；如需发送请重新执行。")
			return
		}
	}

	phoneID, recipient, smsText, ok := parseSendArgs(rest)
	if !ok {
		h.reply(ctx, chatID, msg.MessageID,
			"<b>用法：</b><code>/send &lt;设备ID&gt; &lt;手机号&gt; &lt;短信内容&gt;</code>\n"+
				"示例：<code>/send sim1_cmcc +8613800138000 您好，这是一条测试短信</code>\n"+
				"发送 /devices 可查看所有可用设备 ID。")
		return
	}

	if !validRecipientRegexp.MatchString(recipient) {
		h.reply(ctx, chatID, msg.MessageID,
			fmt.Sprintf("❌ 收件人号码 <code>%s</code> 格式无效（仅支持可选 <code>+</code> 开头加 3~20 位数字）。", html.EscapeString(recipient)))
		return
	}

	creatorID := fmt.Sprintf("telegram:chat=%s,user=%d", chatID, userID)
	sendCtx, cancel := context.WithTimeout(ctx, h.sendTimeout)
	defer cancel()

	outcome, err := h.ctrl.SendSMS(sendCtx, phoneID, recipient, smsText, creatorID)
	if err != nil {
		h.reply(ctx, chatID, msg.MessageID,
			fmt.Sprintf("<b>❌ 短信发送失败</b>\n设备：<code>%s</code>\n收件人：<code>%s</code>\n原因：%s",
				html.EscapeString(phoneID), html.EscapeString(recipient), html.EscapeString(err.Error())))
		return
	}

	h.reply(ctx, chatID, msg.MessageID,
		fmt.Sprintf("<b>✅ 短信发送成功</b>\n━━━━━━━━━━━━━━\n<b>📱 设备：</b>%s (<code>%s</code>)\n<b>👤 收件人：</b><code>%s</code>\n<b>🧩 拆分数：</b>%d 条\n<b>🔖 参考号：</b>%d\n<b>⏱ 耗时：</b>%s",
			html.EscapeString(deviceDisplayName(outcome.DeviceLabel, outcome.PhoneID)),
			html.EscapeString(outcome.Port),
			html.EscapeString(outcome.Recipient),
			outcome.PartsCount,
			outcome.MessageRef,
			html.EscapeString(outcome.Duration.Round(time.Millisecond).String()),
		))
}

func (h *CommandHandler) buildHelpReply() string {
	return "<b>🤖 gammu-smsd-go 机器人命令帮助</b>\n" +
		"━━━━━━━━━━━━━━\n" +
		"• /status — 查看服务运行时长、推送队列及所有 TTY 串口状态\n" +
		"• /devices — 列出已配置的设备 ID 与在线状态\n" +
		"• <code>/send &lt;设备ID&gt; &lt;手机号&gt; &lt;内容&gt;</code> — 使用指定串口设备发送短信（支持中文长短信与换行）\n" +
		"• /help — 查看本帮助信息\n" +
		"━━━━━━━━━━━━━━\n" +
		"<b>发信示例：</b>\n" +
		"<code>/send sim1_cmcc 10086 CXLL</code>"
}

// parseCommandToken extracts the lowercase command name (stripping optional @botname)
// and returns the raw remainder preserving whitespace and newlines.
func parseCommandToken(raw string) (cmd string, rest string) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "/") {
		return "", ""
	}
	trimmed = trimmed[1:]

	idx := strings.IndexFunc(trimmed, unicode.IsSpace)
	var token string
	if idx < 0 {
		token = trimmed
		rest = ""
	} else {
		token = trimmed[:idx]
		rest = trimmed[idx:]
	}
	if at := strings.IndexByte(token, '@'); at >= 0 {
		token = token[:at]
	}
	return strings.ToLower(token), rest
}

// parseSendArgs parses `<phone_id> <recipient> <content...>` from command remainder,
// preserving spaces and newlines inside <content...>.
func parseSendArgs(rest string) (phoneID, recipient, text string, ok bool) {
	s := strings.TrimLeftFunc(rest, unicode.IsSpace)
	if s == "" {
		return "", "", "", false
	}
	idx1 := strings.IndexFunc(s, unicode.IsSpace)
	if idx1 < 0 {
		return "", "", "", false
	}
	phoneID = s[:idx1]

	s = strings.TrimLeftFunc(s[idx1:], unicode.IsSpace)
	if s == "" {
		return "", "", "", false
	}
	idx2 := strings.IndexFunc(s, unicode.IsSpace)
	if idx2 < 0 {
		return "", "", "", false
	}
	recipient = s[:idx2]

	// Trim leading spaces/newlines immediately separating recipient and body,
	// preserving all subsequent formatting inside the message body.
	text = strings.TrimLeftFunc(s[idx2:], unicode.IsSpace)
	if text == "" {
		return "", "", "", false
	}
	return phoneID, recipient, text, true
}

func formatDurationHuman(d time.Duration) string {
	totalSec := int64(d.Seconds())
	days := totalSec / 86400
	hours := (totalSec % 86400) / 3600
	mins := (totalSec % 3600) / 60
	secs := totalSec % 60
	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm %ds", days, hours, mins, secs)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm %ds", hours, mins, secs)
	}
	if mins > 0 {
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	return fmt.Sprintf("%ds", secs)
}
