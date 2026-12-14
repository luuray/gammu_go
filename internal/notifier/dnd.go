package notifier

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/store"
	"github.com/luuray/gammu_go/internal/worker"
)

type DNDStore interface {
	LoadDND(context.Context) (store.DNDOverride, error)
	SaveDND(context.Context, store.DNDOverride) error
	DNDCounts(context.Context) (int, int, error)
	HoldNotification(context.Context, int64, string, time.Time) error
	IgnoreNotification(context.Context, int64) error
	FetchHeldNotifications(context.Context, int) ([]store.NotificationTask, error)
	FreezeDigest(context.Context, []int64, string) error
	FinishHeld(context.Context, int64, string) error
}

type quietState struct {
	cfg      config.DNDConfig
	schedule *config.DNDSchedule
	until    time.Time
	override bool
}

func (s quietState) active(now time.Time) bool {
	return s.until.After(now) || (s.cfg.Enabled && s.schedule.Active(now))
}

func (s quietState) policy(now time.Time, event string) string {
	if !s.active(now) {
		return config.DNDNormal
	}
	if event == store.EventTypeSMS {
		return s.cfg.SMS
	}
	return s.cfg.System
}

// QuietHours shares one immutable settings snapshot between the dispatcher,
// database health callbacks and authorized Bot commands.
type QuietHours struct {
	store   DNDStore
	base    config.DNDConfig
	state   atomic.Pointer[quietState]
	updates sync.Mutex
	loaded  atomic.Bool
	flush   atomic.Bool
	now     func() time.Time
	wake    func()

	snapshots func() []worker.DeviceStatusSnapshot
	alertMu   sync.Mutex
	alerts    []store.NotificationTask
}

func (d *Dispatcher) EnableQuietHours(cfg config.DNDConfig, db DNDStore, snapshots func() []worker.DeviceStatusSnapshot) (*QuietHours, error) {
	cfg.ApplyDefaults()
	schedule, err := cfg.Schedule()
	if err != nil {
		return nil, err
	}
	q := &QuietHours{base: cfg, store: db, now: time.Now, wake: d.Trigger, snapshots: snapshots}
	q.state.Store(&quietState{cfg: cfg, schedule: schedule})
	d.quiet = q
	if client, ok := d.sender.(*TelegramClient); ok {
		client.quiet = q
	}
	return q, nil
}

func (q *QuietHours) Load(ctx context.Context) error {
	if q.loaded.Load() {
		return nil
	}
	q.updates.Lock()
	defer q.updates.Unlock()
	if q.loaded.Load() {
		return nil
	}
	v, err := q.store.LoadDND(ctx)
	if err != nil {
		return err
	}
	next, err := q.compile(v)
	if err != nil {
		return err
	}
	q.state.Store(next)
	q.loaded.Store(true)
	return nil
}

func (q *QuietHours) compile(v store.DNDOverride) (*quietState, error) {
	cfg := q.base
	if v.Config != nil {
		cfg = *v.Config
	}
	schedule, err := cfg.Schedule()
	if err != nil {
		return nil, err
	}
	return &quietState{cfg: cfg, schedule: schedule, until: v.Until, override: v.Config != nil}, nil
}

func (q *QuietHours) classify(ctx context.Context, task *store.NotificationTask) (bool, error) {
	now := q.now()
	mode := q.state.Load().policy(now, task.EventType)
	switch mode {
	case config.DNDIgnore:
		return false, q.store.IgnoreNotification(ctx, task.ID)
	case config.DNDDigest, config.DNDDefer:
		// A task partially delivered before quiet hours must retain its
		// original layout and per-chat progress, not start a new digest.
		if len(task.Delivered) != 0 {
			mode = config.DNDDefer
		}
		return false, q.store.HoldNotification(ctx, task.ID, mode, now)
	case config.DNDSilent:
		task.Silent = true
	}
	return true, nil
}

func (q *QuietHours) buildDigest(tasks []store.NotificationTask) string {
	now, loc := q.now(), q.state.Load().schedule.Location
	items := slices.Clone(tasks)
	slices.SortStableFunc(items, func(a, b store.NotificationTask) int {
		return a.ReceivingTime.Compare(b.ReceivingTime)
	})
	var groups []string
	cards := make(map[string][]store.NotificationTask)
	type alert struct {
		text string
		at   time.Time
		n    int
	}
	var alerts []*alert
	seen := make(map[string]*alert)
	sms := 0
	start := now
	for _, item := range items {
		if t := time.Unix(item.HeldAt, 0); item.HeldAt != 0 && t.Before(start) {
			start = t
		}
		if item.EventType == store.EventTypeSMS {
			sms++
			key := worker.SIMKeyFor(item.SIMICCID, item.SIMNumber)
			if key == "" {
				key = "id:" + item.PhoneID
				if item.PhoneID == "" {
					key = "port:" + item.DevicePort
				}
			}
			if len(cards[key]) == 0 {
				groups = append(groups, key)
			}
			cards[key] = append(cards[key], item)
			continue
		}
		text := strings.TrimSpace(deviceDisplayName(item.DeviceLabel, item.PhoneID) + " " + item.DevicePort + " " + item.Content)
		if a := seen[text]; a != nil {
			a.n++
		} else {
			a := &alert{text: text, at: item.ReceivingTime, n: 1}
			seen[text] = a
			alerts = append(alerts, a)
		}
	}
	var b strings.Builder
	const stamp = "01-02 15:04"
	fmt.Fprintf(&b, "☀️ 免打扰消息汇总\n%s → %s\n短信 %d 条 ｜ 系统通知 %d 条\n",
		start.In(loc).Format(stamp), now.In(loc).Format(stamp), sms, len(items)-sms)
	for _, key := range groups {
		last := cards[key][len(cards[key])-1]
		name := deviceDisplayName(last.DeviceLabel, last.PhoneID)
		if name == "" {
			name = key
		}
		fmt.Fprintf(&b, "\n📱 %s · %d 条\n", name, len(cards[key]))
		for _, item := range cards[key] {
			fmt.Fprintf(&b, "%s  %s\n%s\n", item.ReceivingTime.In(loc).Format(stamp), item.SenderNumber, item.Content)
		}
	}
	if len(alerts) > 0 {
		b.WriteString("\n⚙️ 系统事件\n")
		for _, a := range alerts {
			fmt.Fprintf(&b, "%s  %s", a.at.In(loc).Format(stamp), a.text)
			if a.n > 1 {
				fmt.Fprintf(&b, "（共 %d 次）", a.n)
			}
			b.WriteByte('\n')
		}
	}
	if q.snapshots != nil {
		snaps := q.snapshots()
		fmt.Fprintf(&b, "\n当前设备在线：%d/%d", countOnline(snaps), len(snaps))
	}
	return b.String()
}

// drainHeld runs on the single dispatcher goroutine. A bounded batch is
// frozen before the first HTTP request, so retries never regroup messages.
func (d *Dispatcher) drainHeld(ctx context.Context, force bool) error {
	const limit = 100
	q := d.quiet
	for ctx.Err() == nil && (force || !q.state.Load().active(q.now())) {
		tasks, err := q.store.FetchHeldNotifications(ctx, limit)
		if err != nil {
			return err
		}
		var digest []store.NotificationTask
		var ids []int64
		for _, t := range tasks {
			if t.HoldMode == config.DNDDigest && t.Summary == "" {
				digest = append(digest, t)
				ids = append(ids, t.ID)
				continue
			}
			if !force && q.state.Load().active(q.now()) {
				return nil
			}
			if !d.processOne(ctx, t, force) {
				return nil
			}
		}
		if len(digest) > 0 {
			if !force && q.state.Load().active(q.now()) {
				return nil
			}
			leader := digest[0]
			leader.Summary = q.buildDigest(digest)
			if err := q.store.FreezeDigest(ctx, ids, leader.Summary); err != nil {
				return err
			}
			if !d.processOne(ctx, leader, force) {
				return nil
			}
		}
		if len(tasks) < limit {
			break
		}
	}
	return nil
}

// Database health events must work even if the MySQL queue is unreachable.
// Keep them independent from queue operations to avoid recursive DB alerts.
func (d *Dispatcher) DatabaseAlert(ctx context.Context, text string) {
	q := d.quiet
	now := q.now()
	task := store.NotificationTask{
		EventType: store.EventTypeDBAlert, ReceivingTime: now, Content: text,
		Delivered: make(map[string]int), HeldAt: now.Unix(),
	}
	switch mode := q.state.Load().policy(now, task.EventType); mode {
	case config.DNDIgnore:
		return
	case config.DNDDigest, config.DNDDefer:
		task.HoldMode = mode
	default:
		task.Silent = mode == config.DNDSilent
		if d.sendAlert(ctx, task) {
			return
		}
		task.HoldMode = config.DNDDefer
	}
	q.alertMu.Lock()
	q.alerts = append(q.alerts, task)
	q.alertMu.Unlock()
	d.Trigger()
}

func (d *Dispatcher) sendAlert(ctx context.Context, task store.NotificationTask) bool {
	err := d.sender.SendTask(ctx, task, func(chat string, n int) error {
		task.Delivered[chat] = n
		return nil
	})
	if err != nil {
		d.logger.Warn("send direct database alert failed", "error", err)
	}
	return err == nil
}

func (d *Dispatcher) drainAlerts(ctx context.Context, force bool) {
	q := d.quiet
	if !force && q.state.Load().active(q.now()) {
		return
	}
	q.alertMu.Lock()
	tasks := q.alerts
	q.alerts = nil
	q.alertMu.Unlock()
	var digest, retry []store.NotificationTask
	for _, t := range tasks {
		if t.HoldMode == config.DNDDigest && t.Summary == "" {
			digest = append(digest, t)
			continue
		}
		t.Force = force
		if !d.sendAlert(ctx, t) {
			retry = append(retry, t)
		}
	}
	if len(digest) > 0 {
		leader := digest[0]
		leader.Summary = q.buildDigest(digest)
		leader.Force = force
		if !d.sendAlert(ctx, leader) {
			retry = append(retry, leader)
		}
	}
	if len(retry) != 0 {
		q.alertMu.Lock()
		q.alerts = append(retry, q.alerts...)
		q.alertMu.Unlock()
	}
}
