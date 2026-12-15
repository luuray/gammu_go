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
	{Command: "status", Description: "查看服务运行状态与各串口当前 SIM 卡详情"},
	{Command: "devices", Description: "查看在线 SIM 卡别名、号码、ICCID 与挂载端口"},
	{Command: "rescan", Description: "按 ICCID 匹配 USB 串口并自动保存配置"},
	{Command: "send", Description: "按 SIM 别名/号码/ICCID 发短信: /send <卡标识> <号码> <内容>"},
	{Command: "alias", Description: "为 SIM 卡设置快捷发信别名: /alias <卡标识> <别名> [备注]"},
	{Command: "dnd", Description: "管理免打扰时段、短信和系统通知策略，查看待推送数量"},
	{Command: "setcommand", Description: "重新注册机器人的默认命令菜单"},
	{Command: "help", Description: "查看机器人命令说明与使用示例"},
}

// BotCommandAPI abstracts the Telegram Bot endpoints needed by CommandHandler.
type BotCommandAPI interface {
	GetMe(ctx context.Context) (BotIdentity, error)
	SetMyCommands(ctx context.Context, cmds []BotCommand) error
	GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error)
	SendReplyHTML(ctx context.Context, chatID string, replyToMessageID int64, htmlText string) error
}

// ServiceController bridges CommandHandler with the daemon's live TTY manager and store.
type ServiceController interface {
	StartedAt() time.Time
	Version() string
	InboxStorageMode() string
	DBHealth() store.DBHealthSnapshot
	DeviceSnapshots() []worker.DeviceStatusSnapshot
	RescanUSB(ctx context.Context) ([]worker.USBBinding, error)
	QueueStats(ctx context.Context) (store.QueueStats, error)
	SendSMS(ctx context.Context, selector, recipient, text, creatorID string) (worker.SendSMSOutcome, error)
	BindSIMAlias(ctx context.Context, selector, alias, label string) (worker.ResolvedSIM, string, error)
}

// CommandHandler registers Bot commands via setMyCommands and long-polls getUpdates
// to execute authorized requests.
type CommandHandler struct {
	api            BotCommandAPI
	ctrl           ServiceController
	logger         *slog.Logger
	allowedChats   map[string]struct{}
	allowedUsers   map[int64]struct{}
	pollTimeoutSec int
	sendTimeout    time.Duration
	now            func() time.Time
	quiet          *QuietHours

	identityMu sync.Mutex
	username   string
	validUntil time.Time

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

// SetQuietHours connects the same settings used by the dispatcher before Start.
func (h *CommandHandler) SetQuietHours(q *QuietHours) { h.quiet = q }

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

	token, rest := parseCommandToken(rawText)
	cmd, target, addressed := strings.Cut(token, "@")
	if addressed && !h.matchesUsername(ctx, target) {
		return
	}
	switch cmd {
	case "status":
		h.reply(ctx, chatID, msg.MessageID, h.buildStatusReply(ctx))
	case "devices":
		h.reply(ctx, chatID, msg.MessageID, h.buildDevicesReply())
	case "rescan":
		if rest != "" {
			h.reply(ctx, chatID, msg.MessageID, "用法：<code>/rescan</code>")
			return
		}
		h.reply(ctx, chatID, msg.MessageID, h.rescanUSB(ctx))
	case "send":
		h.handleSendCommand(ctx, chatID, userID, msg, rest)
	case "alias":
		h.handleAliasCommand(ctx, chatID, msg.MessageID, rest)
	case "dnd":
		h.handleDND(ctx, chatID, msg.MessageID, rest)
	case "setcommand", "setcommands":
		if err := h.api.SetMyCommands(ctx, DefaultBotCommands); err != nil {
			h.logger.Warn("refresh Telegram bot commands failed", "error", err)
			h.reply(ctx, chatID, msg.MessageID, "❌ 命令菜单刷新失败，请稍后重试或查看服务日志。")
			return
		}
		h.reply(ctx, chatID, msg.MessageID, fmt.Sprintf("✅ 已刷新机器人默认菜单，共 %d 条命令。发送 /help 查看用法。", len(DefaultBotCommands)))
	case "help", "start":
		h.reply(ctx, chatID, msg.MessageID, h.buildHelpReply())
	default:
		h.reply(ctx, chatID, msg.MessageID,
			fmt.Sprintf("❓ 未知命令 <code>/%s</code>，发送 /help 查看可用命令。", html.EscapeString(cmd)))
	}
}

// Only addressed commands need a username lookup. Never dispatch a command
// for an unknown target when getMe fails or the cached identity expires.
func (h *CommandHandler) matchesUsername(ctx context.Context, target string) bool {
	if target == "" {
		return false
	}
	h.identityMu.Lock()
	defer h.identityMu.Unlock()
	if !h.now().Before(h.validUntil) {
		me, err := h.api.GetMe(ctx)
		if err != nil || me.Username == "" {
			h.logger.Warn("cannot verify Telegram command target", "error", err)
			return false
		}
		h.username = me.Username
		h.validUntil = h.now().Add(5 * time.Minute)
	}
	return strings.EqualFold(target, h.username)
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

func countOnline(snaps []worker.DeviceStatusSnapshot) int {
	n := 0
	for _, s := range snaps {
		if s.State == worker.StateOnline {
			n++
		}
	}
	return n
}

func (h *CommandHandler) buildStatusReply(ctx context.Context) string {
	now := h.now()
	uptime := now.Sub(h.ctrl.StartedAt()).Truncate(time.Second)
	if uptime < 0 {
		uptime = 0
	}

	snaps := h.ctrl.DeviceSnapshots()
	onlineCount := countOnline(snaps)

	var b strings.Builder
	b.WriteString("<b>📊 gammu-smsd-go 服务状态</b>\n")
	b.WriteString("━━━━━━━━━━━━━━\n")
	b.WriteString(fmt.Sprintf("<b>版本：</b><code>%s</code>\n", html.EscapeString(h.ctrl.Version())))
	b.WriteString(fmt.Sprintf("<b>运行时长：</b>%s\n", html.EscapeString(formatDurationHuman(uptime))))
	b.WriteString(fmt.Sprintf("<b>入库模式：</b><code>%s</code>\n", html.EscapeString(h.ctrl.InboxStorageMode())))

	dbHealth := h.ctrl.DBHealth()
	if dbHealth.Online {
		b.WriteString(fmt.Sprintf("<b>数据库：</b>🟢 在线（重连次数：%d）\n", dbHealth.ReconnectCount))
		qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		qStats, qErr := h.ctrl.QueueStats(qCtx)
		cancel()
		if qErr != nil {
			b.WriteString(fmt.Sprintf("<b>推送队列：</b>查询失败 (%s)\n", html.EscapeString(qErr.Error())))
		} else {
			b.WriteString(fmt.Sprintf("<b>推送队列：</b>待发 %d ｜ 已发 %d ｜ 失败 %d\n", qStats.Pending, qStats.Sent, qStats.Failed))
		}
	} else {
		reason := dbHealth.LastError
		if reason == "" {
			reason = "连接中"
		}
		b.WriteString(fmt.Sprintf("<b>数据库：</b>🔴 离线重连中（原因：%s）\n", html.EscapeString(reason)))
		b.WriteString("<b>推送队列：</b>等待数据库恢复后同步（新短信暂安全保留在 SIM 卡）\n")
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
		b.WriteString(fmt.Sprintf("  物理口：<code>%s</code>", html.EscapeString(s.Port)))
		if s.State == worker.StateOnline && s.PrimaryAlias != "" {
			aliasList := s.PrimaryAlias
			if len(s.Aliases) > 1 {
				aliasList = strings.Join(s.Aliases, ", ")
			}
			b.WriteString(fmt.Sprintf(" ｜ 发信别名：<code>%s</code>", html.EscapeString(aliasList)))
		}
		b.WriteString("\n")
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

func (h *CommandHandler) rescanUSB(ctx context.Context) string {
	bindings, err := h.ctrl.RescanUSB(ctx)
	if err != nil {
		return "❌ USB 扫描失败：" + html.EscapeString(err.Error())
	}
	var out strings.Builder
	out.WriteString("<b>USB 扫描完成</b>\n")
	saved := 0
	for _, b := range bindings {
		if b.Saved {
			saved++
		}
		fmt.Fprintf(&out, "• <code>%s</code> %s", html.EscapeString(b.ICCID), html.EscapeString(b.OldPort))
		switch {
		case b.Skipped != "":
			fmt.Fprintf(&out, "（跳过：%s）\n", html.EscapeString(b.Skipped))
		case b.Port == b.OldPort:
			out.WriteString("（已匹配）\n")
		default:
			fmt.Fprintf(&out, " → %s（正在重连）\n", html.EscapeString(b.Port))
		}
	}
	if saved > 0 {
		fmt.Fprintf(&out, "已保存 %d 项绑定。", saved)
	}
	out.WriteString("发送 /devices 查看连接状态。")
	return out.String()
}

func (h *CommandHandler) buildDevicesReply() string {
	snaps := h.ctrl.DeviceSnapshots()
	var b strings.Builder
	b.WriteString("<b>📱 当前 SIM 卡与串口绑定列表</b>\n")
	b.WriteString("━━━━━━━━━━━━━━\n")

	exampleTarget := "yd1"
	pickedOnline := false
	for i, s := range snaps {
		sendToken := s.PrimaryAlias
		if sendToken == "" {
			sendToken = s.PhoneID
		}
		if i == 0 && sendToken != "" {
			exampleTarget = sendToken
		}
		if !pickedOnline && s.State == worker.StateOnline && sendToken != "" {
			exampleTarget = sendToken
			pickedOnline = true
		}
		dot := "🟡"
		if s.State == worker.StateOnline {
			dot = "🟢"
		} else if s.State == worker.StateOffline {
			dot = "🔴"
		}

		var meta []string
		if s.PhoneNumber != "" {
			meta = append(meta, "号码: <code>"+html.EscapeString(s.PhoneNumber)+"</code>")
		}
		if s.ICCID != "" {
			meta = append(meta, "ICCID: <code>"+html.EscapeString(s.ICCID)+"</code>")
		}
		meta = append(meta, "物理口: <code>"+html.EscapeString(s.Port)+"</code>")

		b.WriteString(fmt.Sprintf("%s <code>%s</code> — %s\n  %s\n",
			dot, html.EscapeString(sendToken), html.EscapeString(s.Label), strings.Join(meta, " ｜ ")))
	}
	b.WriteString("━━━━━━━━━━━━━━\n")
	b.WriteString("支持按 <b>别名 / SIM ID / 本机号 / ICCID / 唯一尾号 / 端口</b> 动态路由发信：\n")
	b.WriteString(fmt.Sprintf("<code>/send %s 10086 CXLL</code>\n", html.EscapeString(exampleTarget)))
	b.WriteString(fmt.Sprintf("绑定/修改别名：<code>/alias %s 新别名 备注名</code>", html.EscapeString(exampleTarget)))
	return b.String()
}

func (h *CommandHandler) handleAliasCommand(ctx context.Context, chatID string, replyToMsgID int64, rest string) {
	fields := strings.Fields(rest)
	if len(fields) < 2 {
		h.reply(ctx, chatID, replyToMsgID,
			"<b>用法：</b><code>/alias &lt;卡标识/号码/ICCID/端口&gt; &lt;新别名&gt; [备注名]</code>\n"+
				"示例：<code>/alias /dev/ttyUSB0 yd1 移动主卡</code>\n"+
				"示例：<code>/alias 89860011112222333344 yd1</code>\n"+
				"绑定后无论 TTY 顺序如何变化，均可直接使用 <code>/send yd1 10086 CXLL</code> 发信。\n"+
				"发送 /devices 查看当前所有在线 SIM 卡。")
		return
	}

	selector := fields[0]
	alias := fields[1]
	label := ""
	if len(fields) >= 3 {
		label = strings.Join(fields[2:], " ")
	}

	sim, port, err := h.ctrl.BindSIMAlias(ctx, selector, alias, label)
	if err != nil {
		h.reply(ctx, chatID, replyToMsgID,
			fmt.Sprintf("<b>❌ 绑定 SIM 别名失败</b>\n原因：%s", html.EscapeString(err.Error())))
		return
	}

	var b strings.Builder
	b.WriteString("<b>✅ SIM 卡别名绑定成功</b>\n")
	b.WriteString("━━━━━━━━━━━━━━\n")
	b.WriteString(fmt.Sprintf("<b>🏷 快捷别名：</b><code>%s</code>\n", html.EscapeString(sim.PrimaryAlias)))
	b.WriteString(fmt.Sprintf("<b>💳 卡名称：</b>%s\n", html.EscapeString(deviceDisplayName(sim.Label, sim.EffectiveID))))
	if sim.PhoneNumber != "" {
		b.WriteString(fmt.Sprintf("<b>📞 本机号：</b><code>%s</code>\n", html.EscapeString(sim.PhoneNumber)))
	}
	if sim.ICCID != "" {
		b.WriteString(fmt.Sprintf("<b>🔢 ICCID：</b><code>%s</code>\n", html.EscapeString(sim.ICCID)))
	}
	if port != "" {
		b.WriteString(fmt.Sprintf("<b>🔌 当前物理口：</b><code>%s</code>\n", html.EscapeString(port)))
	}
	b.WriteString("━━━━━━━━━━━━━━\n")
	b.WriteString(fmt.Sprintf("现在可直接发信：<code>/send %s 10086 CXLL</code>", html.EscapeString(sim.PrimaryAlias)))
	h.reply(ctx, chatID, replyToMsgID, b.String())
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

	selector, recipient, smsText, ok := parseSendArgs(rest)
	if !ok {
		h.reply(ctx, chatID, msg.MessageID,
			"<b>用法：</b><code>/send &lt;SIM别名/号码/ICCID/尾号&gt; &lt;收件人号码&gt; &lt;短信内容&gt;</code>\n"+
				"示例：<code>/send yd1 +8613800138000 您好，这是一条测试短信</code>\n"+
				"发送 /devices 可查看所有在线 SIM 卡别名及挂载端口。")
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

	outcome, err := h.ctrl.SendSMS(sendCtx, selector, recipient, smsText, creatorID)
	if err != nil {
		h.reply(ctx, chatID, msg.MessageID,
			fmt.Sprintf("<b>❌ 短信发送失败</b>\n目标卡：<code>%s</code>\n收件人：<code>%s</code>\n原因：%s",
				html.EscapeString(selector), html.EscapeString(recipient), html.EscapeString(err.Error())))
		return
	}

	var b strings.Builder
	b.WriteString("<b>✅ 短信发送成功</b>\n")
	b.WriteString("━━━━━━━━━━━━━━\n")
	b.WriteString(fmt.Sprintf("<b>💳 发送卡：</b>%s\n", html.EscapeString(deviceDisplayName(outcome.DeviceLabel, outcome.PhoneID))))
	if outcome.SIMNumber != "" {
		b.WriteString(fmt.Sprintf("<b>📞 本机号：</b><code>%s</code>\n", html.EscapeString(outcome.SIMNumber)))
	}
	if outcome.SIMICCID != "" {
		b.WriteString(fmt.Sprintf("<b>🔢 ICCID：</b><code>%s</code>\n", html.EscapeString(outcome.SIMICCID)))
	}
	b.WriteString(fmt.Sprintf("<b>🔌 物理口：</b><code>%s</code>\n", html.EscapeString(outcome.Port)))
	b.WriteString(fmt.Sprintf("<b>👤 收件人：</b><code>%s</code>\n", html.EscapeString(outcome.Recipient)))
	b.WriteString(fmt.Sprintf("<b>🧩 拆分数：</b>%d 条\n", outcome.PartsCount))
	b.WriteString(fmt.Sprintf("<b>🔖 参考号：</b>%d\n", outcome.MessageRef))
	b.WriteString(fmt.Sprintf("<b>⏱ 耗时：</b>%s", html.EscapeString(outcome.Duration.Round(time.Millisecond).String())))
	h.reply(ctx, chatID, msg.MessageID, b.String())
}

func (h *CommandHandler) buildHelpReply() string {
	return "<b>🤖 gammu-smsd-go 机器人命令帮助</b>\n" +
		"━━━━━━━━━━━━━━\n" +
		"• /status — 查看服务运行时长、推送队列及各串口当前 SIM 卡状态\n" +
		"• /devices — 查看在线 SIM 卡别名、本机号、ICCID 与当前物理端口\n" +
		"• /rescan — 按 ICCID 匹配 USB 串口并自动保存配置\n" +
		"• <code>/send &lt;别名/号码/ICCID/尾号&gt; &lt;收件人&gt; &lt;内容&gt;</code> — 动态定位指定 SIM 卡发送短信（支持长短信与多行）\n" +
		"• <code>/alias &lt;卡标识/端口&gt; &lt;新别名&gt; [备注]</code> — 为 SIM 卡绑定持久化快捷别名\n" +
		"• /setcommand — 重新注册机器人的默认命令菜单\n" +
		"• /dnd — 查看免打扰状态和积压数量，/dnd help 查看设置方法\n" +
		"• /help — 查看本帮助信息\n" +
		"━━━━━━━━━━━━━━\n" +
		"<b>发信示例：</b>\n" +
		"<code>/send yd1 10086 CXLL</code>"
}

// parseCommandToken extracts the lowercase command token including optional @botname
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
