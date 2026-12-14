package notifier

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/luuray/gammu_go/internal/store"
)

const (
	defaultBaseRetryBackoff = 5 * time.Second
	defaultMaxRetryBackoff  = 10 * time.Minute
	defaultFetchBatchSize   = 20
)

type NotificationStore interface {
	FetchPendingNotifications(ctx context.Context, limit int) ([]store.NotificationTask, error)
	RecordNotificationProgress(ctx context.Context, queueID int64, chatID string, delivered int) error
	MarkNotificationSent(ctx context.Context, queueID, inboxID int64) error
	MarkNotificationRetry(ctx context.Context, queueID int64, nextRetryAt time.Time, lastErr string, markFailed bool) error
}

// Dispatcher asynchronously consumes `telegram_notify_queue`, delivering messages
// immediately upon Trigger() and retrying failed tasks with exponential backoff.
type Dispatcher struct {
	store             NotificationStore
	sender            Sender
	logger            *slog.Logger
	maxRetries        int
	retryScanInterval time.Duration
	baseBackoff       time.Duration
	maxBackoff        time.Duration
	quiet             *QuietHours

	wakeCh chan struct{}
	wg     sync.WaitGroup
}

// NewDispatcher creates a background notification dispatcher.
func NewDispatcher(
	st NotificationStore,
	sender Sender,
	logger *slog.Logger,
	maxRetries int,
	retryScanInterval time.Duration,
) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	if retryScanInterval <= 0 {
		retryScanInterval = 10 * time.Second
	}
	return &Dispatcher{
		store:             st,
		sender:            sender,
		logger:            logger,
		maxRetries:        maxRetries,
		retryScanInterval: retryScanInterval,
		baseBackoff:       defaultBaseRetryBackoff,
		maxBackoff:        defaultMaxRetryBackoff,
		wakeCh:            make(chan struct{}, 1),
	}
}

// Start launches the dispatcher loop in a background goroutine.
func (d *Dispatcher) Start(ctx context.Context) {
	d.wg.Add(1)
	go d.run(ctx)
}

// Wait blocks until the dispatcher goroutine has exited cleanly.
func (d *Dispatcher) Wait() {
	d.wg.Wait()
}

// Trigger wakes up the dispatcher immediately without blocking the caller.
func (d *Dispatcher) Trigger() {
	if d == nil {
		return
	}
	select {
	case d.wakeCh <- struct{}{}:
	default:
	}
}

func (d *Dispatcher) run(ctx context.Context) {
	defer d.wg.Done()

	for {
		d.drain(ctx)
		delay := d.retryScanInterval
		if q := d.quiet; q != nil {
			now, state := q.now(), q.state.Load()
			if end := state.schedule.End(now, state.cfg.Enabled, state.until); !end.IsZero() {
				delay = min(delay, end.Sub(now))
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-d.wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (d *Dispatcher) drain(ctx context.Context) {
	force := false
	if q := d.quiet; q != nil {
		force = q.flush.Swap(false)
		d.drainAlerts(ctx, force)
		if err := q.Load(ctx); err != nil {
			d.logger.Error("load Telegram quiet hours failed", "error", err)
			return
		}
	}
	for {
		if ctx.Err() != nil {
			return
		}
		tasks, err := d.store.FetchPendingNotifications(ctx, defaultFetchBatchSize)
		if err != nil {
			if ctx.Err() == nil {
				d.logger.Error("fetch pending telegram notifications failed", "error", err)
			}
			return
		}
		if len(tasks) == 0 {
			break
		}

		for _, task := range tasks {
			if ctx.Err() != nil {
				return
			}
			if d.quiet != nil {
				send, err := d.quiet.classify(ctx, &task)
				if err != nil {
					d.logger.Error("apply quiet hours failed", "queue_id", task.ID, "error", err)
					return
				}
				if !send {
					continue
				}
			}
			if !d.processOne(ctx, task, false) {
				return
			}
		}

		if len(tasks) < defaultFetchBatchSize {
			break
		}
	}
	if d.quiet != nil {
		if err := d.drainHeld(ctx, force); err != nil && ctx.Err() == nil {
			d.logger.Error("release quiet hours notifications failed", "error", err)
		}
	}
}

// Return false when the row may still be due, to avoid spinning on a full batch.
func (d *Dispatcher) processOne(ctx context.Context, task store.NotificationTask, force bool) bool {
	task.Force = force
	err := d.sender.SendTask(ctx, task, func(chatID string, delivered int) error {
		// Even if shutdown races an acknowledgement, try to retain that progress.
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return d.store.RecordNotificationProgress(saveCtx, task.ID, chatID, delivered)
	})
	if err == nil {
		var markErr error
		if task.HoldMode != "" {
			markErr = d.quiet.store.FinishHeld(ctx, task.ID, "")
		} else {
			markErr = d.store.MarkNotificationSent(ctx, task.ID, task.InboxID)
		}
		if markErr != nil {
			d.logger.Error("mark telegram notification sent failed", "queue_id", task.ID, "error", markErr)
			return false
		}
		d.logger.Info("telegram notification delivered",
			"queue_id", task.ID,
			"event_type", task.EventType,
			"phone_id", task.PhoneID,
			"inbox_id", task.InboxID,
		)
		return true
	}

	// If daemon is shutting down, leave task pending for next startup.
	if ctx.Err() != nil || errors.Is(err, errQuiet) {
		return false
	}

	nextAttempt := task.RetryCount + 1
	markFailed := d.maxRetries > 0 && nextAttempt >= d.maxRetries
	backoff := d.computeBackoff(task.RetryCount, err)
	nextRetryAt := time.Now().Add(backoff)

	var markErr error
	if markFailed && task.HoldMode != "" {
		markErr = d.quiet.store.FinishHeld(ctx, task.ID, err.Error())
	} else {
		markErr = d.store.MarkNotificationRetry(ctx, task.ID, nextRetryAt, err.Error(), markFailed)
	}
	if markErr != nil {
		d.logger.Error("update telegram retry state failed", "queue_id", task.ID, "error", markErr)
		return false
	}

	if markFailed {
		d.logger.Error("telegram notification exhausted max retries",
			"queue_id", task.ID,
			"retry_count", nextAttempt,
			"error", err,
		)
	} else {
		d.logger.Warn("telegram notification failed, scheduled retry",
			"queue_id", task.ID,
			"retry_count", nextAttempt,
			"next_retry_in", backoff.String(),
			"error", err,
		)
	}
	return true
}

func (d *Dispatcher) computeBackoff(retryCount int, sendErr error) time.Duration {
	shift := retryCount
	if shift < 0 {
		shift = 0
	}
	if shift > 10 {
		shift = 10
	}
	backoff := d.baseBackoff * time.Duration(1<<shift)
	if backoff > d.maxBackoff {
		backoff = d.maxBackoff
	}
	if ra, ok := ExtractRetryAfter(sendErr); ok && ra > backoff {
		return ra
	}
	return backoff
}
