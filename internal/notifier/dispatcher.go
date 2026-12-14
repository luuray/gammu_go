package notifier

import (
	"context"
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

	// Drain any pending messages persisted before restart immediately on startup.
	d.drain(ctx)

	ticker := time.NewTicker(d.retryScanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wakeCh:
			d.drain(ctx)
		case <-ticker.C:
			d.drain(ctx)
		}
	}
}

func (d *Dispatcher) drain(ctx context.Context) {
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
			return
		}

		for _, task := range tasks {
			if ctx.Err() != nil {
				return
			}
			d.processOne(ctx, task)
		}

		if len(tasks) < defaultFetchBatchSize {
			return
		}
	}
}

func (d *Dispatcher) processOne(ctx context.Context, task store.NotificationTask) {
	err := d.sender.SendTask(ctx, task, func(chatID string, delivered int) error {
		// Even if shutdown races an acknowledgement, try to retain that progress.
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return d.store.RecordNotificationProgress(saveCtx, task.ID, chatID, delivered)
	})
	if err == nil {
		if markErr := d.store.MarkNotificationSent(ctx, task.ID, task.InboxID); markErr != nil {
			d.logger.Error("mark telegram notification sent failed", "queue_id", task.ID, "error", markErr)
			return
		}
		d.logger.Info("telegram notification delivered",
			"queue_id", task.ID,
			"event_type", task.EventType,
			"phone_id", task.PhoneID,
			"inbox_id", task.InboxID,
		)
		return
	}

	// If daemon is shutting down, leave task pending for next startup.
	if ctx.Err() != nil {
		return
	}

	nextAttempt := task.RetryCount + 1
	markFailed := d.maxRetries > 0 && nextAttempt >= d.maxRetries
	backoff := d.computeBackoff(task.RetryCount, err)
	nextRetryAt := time.Now().Add(backoff)

	if markErr := d.store.MarkNotificationRetry(ctx, task.ID, nextRetryAt, err.Error(), markFailed); markErr != nil {
		d.logger.Error("update telegram retry state failed", "queue_id", task.ID, "error", markErr)
		return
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
