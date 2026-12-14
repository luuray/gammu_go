package notifier

import (
	"context"
	"fmt"
	"html"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/store"
)

const dndHelp = `🌙 免打扰设置（所有推送会话共用）
/dnd — 查看状态
/dnd on 或 /dnd off — 启用或关闭，关闭后补推
/dnd add 23:00 08:00 — 添加每日时段
/dnd del 1 — 删除指定时段
/dnd timezone Asia/Shanghai — 更改时区
/dnd sms silent — 设置短信策略
/dnd system digest — 设置系统通知策略
/dnd now 2h — 临时免打扰，也支持 30m
/dnd flush — 立即释放积压，保留免打扰
/dnd reset — 恢复 config.yaml 设置

策略：normal 正常、silent 静音发送、digest 结束后汇总、defer 结束后逐条补发、ignore 不推送也不补发。`

func (h *CommandHandler) handleDND(ctx context.Context, chat string, id int64, rest string) {
	args := strings.Fields(rest)
	if len(args) == 1 && strings.EqualFold(args[0], "help") {
		h.reply(ctx, chat, id, html.EscapeString(dndHelp))
		return
	}
	q := h.quiet
	if q == nil {
		h.reply(ctx, chat, id, "免打扰服务未就绪。")
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := q.Load(opCtx); err != nil {
		h.logger.Warn("load DND settings", "error", err)
		h.reply(ctx, chat, id, "无法读取免打扰设置，请检查 MySQL 连接及表结构。")
		return
	}
	if len(args) == 0 {
		h.reply(ctx, chat, id, html.EscapeString(q.status(opCtx)))
		return
	}
	if len(args) == 1 && strings.EqualFold(args[0], "flush") {
		q.flush.Store(true)
		q.wake()
		h.reply(ctx, chat, id, "已请求立即补推积压通知，免打扰设置保持不变。")
		return
	}
	if err := q.update(opCtx, args); err != nil {
		h.reply(ctx, chat, id, "❌ "+html.EscapeString(err.Error()))
		return
	}
	h.reply(ctx, chat, id, "✅ 设置已生效（所有会话）\n"+html.EscapeString(q.status(opCtx)))
}

func (q *QuietHours) update(ctx context.Context, args []string) error {
	q.updates.Lock()
	defer q.updates.Unlock()
	state := q.state.Load()
	cfg := state.cfg
	cfg.Periods = slices.Clone(cfg.Periods)
	v := store.DNDOverride{Config: &cfg, Until: state.until}
	op := strings.ToLower(args[0])
	switch {
	case op == "on" && len(args) == 1:
		if len(cfg.Periods) == 0 {
			return fmt.Errorf("请先用 /dnd add 添加时段")
		}
		cfg.Enabled = true
	case op == "off" && len(args) == 1:
		cfg.Enabled, v.Until = false, time.Time{}
	case op == "reset" && len(args) == 1:
		v = store.DNDOverride{}
	case op == "now" && len(args) == 2:
		duration, err := time.ParseDuration(args[1])
		if err != nil || duration <= 0 || duration > 30*24*time.Hour {
			return fmt.Errorf("时长须大于 0 且不超过 30 天，例如 /dnd now 2h")
		}
		v.Until = q.now().Add(duration)
		if !state.override {
			v.Config = nil
		}
	case op == "add" && len(args) == 3:
		period := config.DNDPeriod{Start: args[1], End: args[2]}
		if slices.Contains(cfg.Periods, period) {
			return fmt.Errorf("该时段已存在，使用 /dnd on 启用")
		}
		cfg.Periods = append(cfg.Periods, period)
	case op == "del" && len(args) == 2:
		n, err := strconv.Atoi(args[1])
		if err != nil || n < 1 || n > len(cfg.Periods) {
			return fmt.Errorf("时段编号无效，请用 /dnd 查看")
		}
		cfg.Periods = slices.Delete(cfg.Periods, n-1, n)
		if len(cfg.Periods) == 0 {
			cfg.Enabled = false
		}
	case op == "timezone" && len(args) == 2:
		cfg.Timezone = args[1]
	case op == "sms" && len(args) == 2:
		cfg.SMS = strings.ToLower(args[1])
	case op == "system" && len(args) == 2:
		cfg.System = strings.ToLower(args[1])
	default:
		return fmt.Errorf("参数有误，请发送 /dnd help")
	}
	next, err := q.compile(v)
	if err != nil {
		return err
	}
	if err := q.store.SaveDND(ctx, v); err != nil {
		return fmt.Errorf("无法保存免打扰设置，请检查 MySQL 后重试")
	}
	q.state.Store(next)
	q.wake()
	return nil
}

func (q *QuietHours) status(ctx context.Context) string {
	s, now := q.state.Load(), q.now()
	var b strings.Builder
	status := "定时未启用"
	if s.cfg.Enabled {
		status = "定时已启用，当前不在免打扰时段"
	}
	if s.active(now) {
		status = "免打扰中"
	}
	source := "config.yaml"
	if s.override {
		source = "Telegram"
	}
	fmt.Fprintf(&b, "🌙 免打扰：%s\n配置：%s ｜ 时区：%s\n", status, source, s.cfg.Timezone)
	for i, p := range s.cfg.Periods {
		overnight := ""
		if p.Start > p.End {
			overnight = "（跨天）"
		}
		fmt.Fprintf(&b, "%d. %s → %s%s\n", i+1, p.Start, p.End, overnight)
	}
	fmt.Fprintf(&b, "短信：%s ｜ 系统：%s\n", s.cfg.SMS, s.cfg.System)
	if s.until.After(now) {
		fmt.Fprintf(&b, "临时免打扰至：%s\n", s.until.In(s.schedule.Location).Format("01-02 15:04:05"))
	}
	if end := s.schedule.End(now, s.cfg.Enabled, s.until); !end.IsZero() {
		fmt.Fprintf(&b, "预计恢复：%s（剩余 %s）\n", end.In(s.schedule.Location).Format("01-02 15:04:05"), formatDurationHuman(end.Sub(now)))
	}
	sms, system, err := q.store.DNDCounts(ctx)
	q.alertMu.Lock()
	system += len(q.alerts)
	q.alertMu.Unlock()
	if err == nil {
		fmt.Fprintf(&b, "待补推：短信 %d 条，系统通知 %d 条\n", sms, system)
	} else {
		b.WriteString("暂时无法读取积压数量\n")
	}
	b.WriteString("/dnd help 查看设置方法")
	return b.String()
}
