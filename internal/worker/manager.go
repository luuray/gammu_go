package worker

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
)

// Manager orchestrates all configured TTY DeviceWorkers, maintains dynamic SIM identity
// resolution across movable TTY ports, summarizes initial startup health, and routes
// outbound SMS and alias updates to the exact TTY currently holding the target SIM card.
type Manager struct {
	workers             []*DeviceWorker
	resolver            *SIMResolver
	store               store.Store
	logger              *slog.Logger
	startupCheckTimeout time.Duration
	notifyDeviceEvents  bool
	deviceAlertDebounce time.Duration
	triggerNotifier     func()
	now                 func() time.Time
	startedAt           time.Time

	wg       sync.WaitGroup
	runCtx   context.Context
	rescanMu sync.Mutex
}

// NewManager creates a Manager with one DeviceWorker per configured TTY port and a shared SIMResolver.
func NewManager(
	cfg *config.Config,
	factory gammu.ModemFactory,
	st store.Store,
	logger *slog.Logger,
	opts WorkerOptions,
) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := opts.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	opts.NowFunc = nowFn

	resolver := opts.SIMResolver
	if resolver == nil {
		resolver = NewSIMResolver(cfg.SIMs, nil)
	}
	opts.SIMResolver = resolver

	workers := make([]*DeviceWorker, 0, len(cfg.Devices))
	for _, devCfg := range cfg.Devices {
		w := NewDeviceWorker(devCfg, factory, st, logger, opts)
		// Keep the original association across subsequent path changes. Older
		// multi-device configurations have no guaranteed SIM list ordering.
		matched := false
		for _, sim := range cfg.SIMs {
			if sim.LastPort == devCfg.Port || (len(cfg.Devices) == 1 && len(cfg.SIMs) == 1) {
				w.usbConflict = matched
				matched = true
				w.usbICCID = config.CanonicalICCID(sim.ICCID)
			}
		}
		if !matched && devCfg.PhoneID != "" {
			for _, sim := range cfg.SIMs {
				if sim.LastPort == "" && strings.EqualFold(sim.ID, devCfg.PhoneID) {
					w.usbICCID = config.CanonicalICCID(sim.ICCID)
					break
				}
			}
		}
		workers = append(workers, w)
	}

	return &Manager{
		workers:             workers,
		resolver:            resolver,
		store:               st,
		logger:              logger,
		startupCheckTimeout: cfg.Service.StartupCheckTimeout,
		notifyDeviceEvents:  opts.NotifyDeviceEvents,
		deviceAlertDebounce: opts.DeviceAlertDebounce,
		triggerNotifier:     opts.TriggerNotifier,
		now:                 nowFn,
		startedAt:           nowFn(),
	}
}

// LoadAliasesFromStore loads persisted runtime SIM aliases from MySQL into the shared SIMResolver.
func (m *Manager) LoadAliasesFromStore(ctx context.Context) error {
	aliases, err := m.store.ListSIMAliases(ctx)
	if err != nil {
		return err
	}
	m.resolver.LoadRuntimeAliases(aliases)
	for _, w := range m.workers {
		w.RefreshSIMIdentity()
	}
	return nil
}

// StartedAt returns the timestamp when the Manager was initialized.
func (m *Manager) StartedAt() time.Time {
	return m.startedAt
}

// ProbeSIM targets an exact configured port, never an alias or a cached SIM ID.
func (m *Manager) ProbeSIM(ctx context.Context, port string) (gammu.SIMIdentity, error) {
	for _, w := range m.workers {
		snap := w.Snapshot()
		if snap.Port != port {
			continue
		}
		if snap.State != StateOnline {
			return gammu.SIMIdentity{}, fmt.Errorf("串口 %s 不在线", port)
		}
		job := probeJob{ctx: ctx, port: port, resp: make(chan probeResult, 1)}
		select {
		case <-ctx.Done():
			return gammu.SIMIdentity{}, ctx.Err()
		case w.probeCh <- job:
		}
		select {
		case <-ctx.Done():
			return gammu.SIMIdentity{}, ctx.Err()
		case res := <-job.resp:
			return res.sim, res.err
		}
	}
	return gammu.SIMIdentity{}, fmt.Errorf("未配置串口 %s", port)
}

type matchedWorker struct {
	worker *DeviceWorker
	snap   DeviceStatusSnapshot
}

// resolveOnlineWorker dynamically locates the online TTY currently holding the SIM matching selector.
// Matching tiers (highest priority wins; multiple matches within a tier return an ambiguity error):
//  1. Exact match (case-insensitive) on SIM Aliases, PrimaryAlias, Effective PhoneID, or Label
//  2. Exact match on canonical phone number (+86 / 11-digit normalized)
//  3. Exact match on canonical ICCID (19/20 trailing-F normalized)
//  4. Exact match on physical TTY port path, basename (ttyUSBx), or SlotID
//  5. Unique tail suffix match (>= 4 chars) on canonical phone number or ICCID
func (m *Manager) resolveOnlineWorker(selector string) (*matchedWorker, error) {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return nil, fmt.Errorf("未指定目标 SIM 卡或设备标识")
	}

	var online []matchedWorker
	var offline []matchedWorker
	for _, w := range m.workers {
		snap := w.Snapshot()
		if snap.State == StateOnline {
			online = append(online, matchedWorker{worker: w, snap: snap})
		} else {
			offline = append(offline, matchedWorker{worker: w, snap: snap})
		}
	}

	canonNum := config.CanonicalPhoneDigits(sel)
	canonICCID := config.CanonicalICCID(sel)
	selUpper := strings.ToUpper(sel)

	matchTier := func(pred func(DeviceStatusSnapshot) bool) []matchedWorker {
		var out []matchedWorker
		for _, mw := range online {
			if pred(mw.snap) {
				out = append(out, mw)
			}
		}
		return out
	}

	tiers := []func(DeviceStatusSnapshot) bool{
		// Tier 1: Alias, PrimaryAlias, Effective PhoneID, Label
		func(s DeviceStatusSnapshot) bool {
			if strings.EqualFold(s.PrimaryAlias, sel) ||
				strings.EqualFold(s.PhoneID, sel) ||
				strings.EqualFold(s.Label, sel) {
				return true
			}
			for _, a := range s.Aliases {
				if strings.EqualFold(a, sel) {
					return true
				}
			}
			return false
		},
		// Tier 2: Canonical phone number
		func(s DeviceStatusSnapshot) bool {
			return canonNum != "" && len(canonNum) >= 5 && config.CanonicalPhoneDigits(s.PhoneNumber) == canonNum
		},
		// Tier 3: Canonical ICCID
		func(s DeviceStatusSnapshot) bool {
			return len(canonICCID) >= 18 && config.CanonicalICCID(s.ICCID) == canonICCID
		},
		// Tier 4: Physical port path, basename, or SlotID
		func(s DeviceStatusSnapshot) bool {
			return s.Port == sel ||
				strings.EqualFold(filepath.Base(s.Port), sel) ||
				strings.EqualFold(s.SlotID, sel)
		},
		// Tier 5: Tail suffix (>= 4 chars) on phone number or ICCID
		func(s DeviceStatusSnapshot) bool {
			if len(sel) < 4 {
				return false
			}
			if len(canonNum) >= 4 && len(canonNum) == len(sel) {
				if p := config.CanonicalPhoneDigits(s.PhoneNumber); len(p) >= len(canonNum) && strings.HasSuffix(p, canonNum) {
					return true
				}
			}
			if len(canonICCID) >= 4 && len(canonICCID) == len(sel) {
				if ic := strings.ToUpper(s.ICCID); len(ic) >= len(selUpper) && strings.HasSuffix(ic, selUpper) {
					return true
				}
			}
			return false
		},
	}

	for _, pred := range tiers {
		hits := matchTier(pred)
		if len(hits) == 1 {
			return &hits[0], nil
		}
		if len(hits) > 1 {
			var lines []string
			for _, h := range hits {
				lines = append(lines, fmt.Sprintf("• 别名:%s | ID:%s | 号码:%s | ICCID:%s | 端口:%s",
					fallbackDash(h.snap.PrimaryAlias), fallbackDash(h.snap.PhoneID),
					fallbackDash(h.snap.PhoneNumber), fallbackDash(h.snap.ICCID), h.snap.Port))
			}
			return nil, fmt.Errorf("标识 %q 同时匹配到 %d 张在线 SIM 卡，请使用更精确的别名、手机号或更长 ICCID 尾号：\n%s",
				sel, len(hits), strings.Join(lines, "\n"))
		}
	}

	// No online SIM matched: check if selector refers to an offline port or a known configured/persisted SIM.
	for _, off := range offline {
		s := off.snap
		if s.Port == sel || strings.EqualFold(filepath.Base(s.Port), sel) ||
			strings.EqualFold(s.SlotID, sel) || strings.EqualFold(s.PhoneID, sel) ||
			strings.EqualFold(s.PrimaryAlias, sel) {
			reason := s.LastError
			if reason == "" {
				reason = string(s.State)
			}
			return nil, fmt.Errorf("设备 %s [%s] (%s) 当前不在线（%s），无法发送短信", s.Label, s.PhoneID, s.Port, reason)
		}
	}

	if knownDesc, ok := m.resolver.KnownProfileName(sel); ok {
		return nil, fmt.Errorf("目标 SIM 卡 %s 当前未挂载在任何在线 TTY 串口上（可能未插卡或串口正在重连），请发送 /devices 查看在线卡", knownDesc)
	}

	if len(online) == 0 {
		return nil, fmt.Errorf("未找到在线设备 %q（当前无任何在线 TTY 串口），请发送 /status 查看详情", sel)
	}

	available := make([]string, 0, len(online))
	for _, o := range online {
		available = append(available, fmt.Sprintf("%s(%s)", o.snap.PrimaryAlias, o.snap.Port))
	}
	return nil, fmt.Errorf("未找到匹配 %q 的在线 SIM 卡或串口，当前在线可用：%s", sel, strings.Join(available, ", "))
}

// SendSMS dynamically routes an outbound SMS to whichever online TTY currently holds the SIM
// identified by selector (alias / SIM ID / phone number / ICCID / unique tail / port).
func (m *Manager) SendSMS(ctx context.Context, selector, recipient, text, creatorID string) (SendSMSOutcome, error) {
	matched, err := m.resolveOnlineWorker(selector)
	if err != nil {
		return SendSMSOutcome{}, err
	}

	return matched.worker.SendSMS(ctx, SendSMSRequest{
		Recipient:      recipient,
		Text:           text,
		CreatorID:      creatorID,
		ExpectedICCID:  matched.snap.ICCID,
		ExpectedNumber: matched.snap.PhoneNumber,
	})
}

// BindSIMAlias binds a convenient shortcut alias (and optional label) to a SIM card,
// persists it into MySQL `telegram_sim_aliases`, and refreshes live worker snapshots immediately.
// Target selector can match an online SIM (by port/alias/ID/ICCID/number/tail) or a direct ICCID/phone number.
func (m *Manager) BindSIMAlias(ctx context.Context, selector, alias, label string) (ResolvedSIM, string, error) {
	alias = strings.TrimSpace(alias)
	label = strings.TrimSpace(label)
	if alias == "" || strings.ContainsAny(alias, " \t\r\n") || strings.HasPrefix(alias, "/") {
		return ResolvedSIM{}, "", fmt.Errorf("无效别名 %q（不能包含空白字符或以 / 开头）", alias)
	}

	var iccid, phoneNum, port string
	if matched, err := m.resolveOnlineWorker(selector); err == nil {
		iccid = matched.snap.ICCID
		phoneNum = matched.snap.PhoneNumber
		port = matched.snap.Port
		if label == "" && matched.snap.Label != "" && matched.snap.Label != matched.snap.SlotID && matched.snap.Label != matched.snap.PhoneID {
			label = matched.snap.Label
		}
	} else {
		// Allow pre-binding an offline SIM directly by full ICCID (>=18 chars) or phone number (>=5 digits).
		if c := config.CanonicalICCID(selector); len(c) >= 18 && strings.HasPrefix(c, "89") {
			iccid = strings.ToUpper(strings.TrimSpace(selector))
		} else if n := config.CanonicalPhoneDigits(selector); len(n) >= 5 {
			phoneNum = strings.TrimSpace(selector)
		} else {
			return ResolvedSIM{}, "", err
		}
	}

	simKey := SIMKeyFor(iccid, phoneNum)
	if simKey == "" {
		return ResolvedSIM{}, "", fmt.Errorf("当前串口 %s 未读取到 SIM ICCID 或本机号码，无法绑定持久别名", fallbackDash(port))
	}

	rec := store.SIMAliasRecord{
		SIMKey:      simKey,
		Alias:       alias,
		Label:       label,
		ICCID:       iccid,
		PhoneNumber: phoneNum,
	}
	if err := m.store.UpsertSIMAlias(ctx, rec); err != nil {
		return ResolvedSIM{}, "", fmt.Errorf("保存 SIM 别名到 MySQL 失败: %w", err)
	}

	m.resolver.SetRuntimeAlias(rec)
	for _, w := range m.workers {
		w.RefreshSIMIdentity()
	}

	resolved := m.resolver.Resolve(config.DeviceConfig{Port: port}, gammu.DeviceInfo{
		ICCID:       iccid,
		PhoneNumber: phoneNum,
	})
	return resolved, port, nil
}

// Start launches all TTY workers concurrently and spawns a non-blocking startup health summary monitor.
func (m *Manager) Start(ctx context.Context) {
	m.runCtx = ctx
	for _, w := range m.workers {
		m.wg.Add(1)
		go func(dw *DeviceWorker) {
			defer m.wg.Done()
			dw.Run(ctx)
		}(w)
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.monitorStartup(ctx)
	}()
}

// Wait blocks until all workers and the startup monitor have exited cleanly.
func (m *Manager) Wait() {
	m.wg.Wait()
}

// Snapshots returns the live health snapshot of every configured TTY worker.
func (m *Manager) Snapshots() []DeviceStatusSnapshot {
	out := make([]DeviceStatusSnapshot, 0, len(m.workers))
	for _, w := range m.workers {
		out = append(out, w.Snapshot())
	}
	return out
}

func (m *Manager) monitorStartup(ctx context.Context) {
	allDone := make(chan struct{})
	go func() {
		for _, w := range m.workers {
			select {
			case <-ctx.Done():
				return
			case <-w.BootAttemptDone():
			}
		}
		close(allDone)
	}()

	timer := time.NewTimer(m.startupCheckTimeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return
	case <-allDone:
	case <-timer.C:
	}

	snaps := m.Snapshots()
	var onlineCount int
	var failedLines []string
	for _, s := range snaps {
		if s.State == StateOnline {
			onlineCount++
			continue
		}
		failedLines = append(failedLines, startupFailure(s))
	}

	total := len(snaps)
	offlineCount := total - onlineCount

	if offlineCount == 0 {
		m.logger.Info("all configured TTY devices initialized successfully",
			"online", onlineCount,
			"total", total,
		)
		return
	}

	m.logger.Warn("service started in degraded TTY mode; failed devices will keep reconnecting automatically",
		"online", onlineCount,
		"offline", offlineCount,
		"total", total,
		"failed_devices", strings.Join(failedLines, " | "),
	)

	if m.notifyDeviceEvents && ctx.Err() == nil {
		if m.deviceAlertDebounce > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(m.deviceAlertDebounce):
			}
			// Once a port has connected, its runtime monitor owns any
			// subsequent outage. Claim startup failures atomically with
			// the first connection so a brief failure has no recovery alert.
			failedLines = nil
			onlineCount = 0
			for _, w := range m.workers {
				w.statusMu.Lock()
				if w.status.State == StateOnline {
					onlineCount++
				} else if w.status.ConnectedSince.IsZero() {
					failedLines = append(failedLines, startupFailure(w.status))
					w.alerts.reportedOffline = true
				}
				w.statusMu.Unlock()
			}
			offlineCount = len(failedLines)
			if offlineCount == 0 {
				return
			}
		}
		content := fmt.Sprintf("⚠️ 服务启动完成，但有 %d/%d 个 TTY 串口未能成功监听（当前 %d 个正常工作），后台正在持续自动重连：\n%s",
			offlineCount, total, onlineCount, strings.Join(failedLines, "\n"))
		if _, err := m.store.EnqueueDeviceAlert(ctx, store.DeviceAlertRecord{
			PhoneID:     "service",
			DeviceLabel: "gammu-smsd-go 启动检查",
			AlertTime:   m.now(),
			Content:     content,
		}); err != nil {
			m.logger.Warn("enqueue startup degraded alert failed", "error", err)
		} else if m.triggerNotifier != nil {
			m.triggerNotifier()
		}
	}
}

func startupFailure(s DeviceStatusSnapshot) string {
	reason := s.LastError
	if reason == "" {
		reason = "首次握手超时（仍在初始化）"
	}
	return fmt.Sprintf("• %s (%s): %s", s.SlotID, s.Port, reason)
}
