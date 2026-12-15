package worker

import (
	"context"
	"time"

	"github.com/luuray/gammu_go/internal/store"
)

// Each port retains only its latest transition. Retrying the same failed
// connection does not restart the stability window.
type alertWindow struct {
	changed         chan struct{}
	state           DeviceState
	record          store.DeviceAlertRecord
	reportedOffline bool
}

func (w *DeviceWorker) notifyState(ctx context.Context, state DeviceState, record store.DeviceAlertRecord) {
	a := w.alerts
	if a == nil {
		w.enqueueState(ctx, state, record)
		return
	}
	w.statusMu.Lock()
	a.state, a.record = state, record
	w.statusMu.Unlock()
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

// Run independently of serial I/O: a blocked modem open or a long reconnect
// backoff must not delay a genuine outage alert.
func (w *DeviceWorker) monitorAlerts(ctx context.Context) {
	a := w.alerts
	var timer <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.changed:
		case <-timer:
		}
		timer = nil
		w.statusMu.RLock()
		state, record := a.state, a.record
		offline := state == StateOffline
		changed := state == w.status.State && offline != a.reportedOffline
		w.statusMu.RUnlock()
		if !changed {
			continue
		}
		now := w.now()
		delay := record.AlertTime.Add(w.opts.DeviceAlertDebounce).Sub(now)
		if offline && !w.lastOfflineAlertAt.IsZero() {
			// If a second outage outlasts the cooldown, still announce it.
			delay = max(delay, w.lastOfflineAlertAt.Add(w.opts.DeviceAlertCooldown).Sub(now))
		}
		if delay > 0 {
			timer = time.After(delay)
			continue
		}
		if w.enqueueState(ctx, state, record) {
			w.statusMu.Lock()
			a.reportedOffline = offline
			w.statusMu.Unlock()
		}
	}
}

func (w *DeviceWorker) enqueueState(ctx context.Context, state DeviceState, record store.DeviceAlertRecord) bool {
	if ctx.Err() != nil {
		return false
	}
	now := w.now()
	if state == StateOffline && !w.lastOfflineAlertAt.IsZero() && now.Sub(w.lastOfflineAlertAt) < w.opts.DeviceAlertCooldown {
		return false
	}
	if _, err := w.store.EnqueueDeviceAlert(ctx, record); err != nil {
		w.baseLogger.Warn("enqueue TTY state alert failed", "port", record.DevicePort, "state", state, "error", err)
		return false
	}
	if state == StateOffline {
		w.lastOfflineAlertAt = now
	}
	if w.opts.TriggerNotifier != nil {
		w.opts.TriggerNotifier()
	}
	return true
}
