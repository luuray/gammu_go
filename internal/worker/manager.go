package worker

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
)

// Manager orchestrates all configured TTY DeviceWorkers, summarizes initial startup
// health without blocking healthy TTYs, and emits degraded-boot alerts if any TTY
// failed to listen at startup.
type Manager struct {
	workers             []*DeviceWorker
	store               store.Store
	logger              *slog.Logger
	startupCheckTimeout time.Duration
	notifyDeviceEvents  bool
	triggerNotifier     func()
	now                 func() time.Time
	startedAt           time.Time

	wg sync.WaitGroup
}

// NewManager creates a Manager with one DeviceWorker per configured TTY device.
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

	workers := make([]*DeviceWorker, 0, len(cfg.Devices))
	for _, devCfg := range cfg.Devices {
		workers = append(workers, NewDeviceWorker(devCfg, factory, st, logger, opts))
	}

	return &Manager{
		workers:             workers,
		store:               st,
		logger:              logger,
		startupCheckTimeout: cfg.Service.StartupCheckTimeout,
		notifyDeviceEvents:  opts.NotifyDeviceEvents,
		triggerNotifier:     opts.TriggerNotifier,
		now:                 nowFn,
		startedAt:           nowFn(),
	}
}

// StartedAt returns the timestamp when the Manager was initialized.
func (m *Manager) StartedAt() time.Time {
	return m.startedAt
}

// SendSMS dispatches an outbound SMS to the configured TTY device matching phoneID.
func (m *Manager) SendSMS(ctx context.Context, phoneID, recipient, text, creatorID string) (SendSMSOutcome, error) {
	target := strings.TrimSpace(phoneID)
	var matched *DeviceWorker
	for _, w := range m.workers {
		if w.cfg.PhoneID == target {
			matched = w
			break
		}
	}
	if matched == nil {
		for _, w := range m.workers {
			if strings.EqualFold(w.cfg.PhoneID, target) {
				matched = w
				break
			}
		}
	}
	if matched == nil {
		ids := make([]string, 0, len(m.workers))
		for _, w := range m.workers {
			ids = append(ids, w.cfg.PhoneID)
		}
		return SendSMSOutcome{}, fmt.Errorf("未找到设备 %q，可用设备 ID：%s", target, strings.Join(ids, ", "))
	}

	return matched.SendSMS(ctx, SendSMSRequest{
		Recipient: recipient,
		Text:      text,
		CreatorID: creatorID,
	})
}

// Start launches all TTY workers concurrently and spawns a non-blocking startup health summary monitor.
func (m *Manager) Start(ctx context.Context) {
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
		reason := s.LastError
		if reason == "" {
			reason = "首次握手超时（仍在初始化）"
		}
		failedLines = append(failedLines, fmt.Sprintf("• %s [%s] (%s): %s", s.Label, s.PhoneID, s.Port, reason))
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
		content := fmt.Sprintf("⚠️ 服务启动完成，但有 %d/%d 个 TTY 串口未能成功监听（其余 %d 个正常工作），后台正在持续自动重连：\n%s",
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
