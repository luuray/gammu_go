package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
)

// DeviceState represents the live operational state of one TTY worker.
type DeviceState string

const (
	StateStarting DeviceState = "starting"
	StateOnline   DeviceState = "online"
	StateOffline  DeviceState = "offline"
)

// DeviceStatusSnapshot is a thread-safe snapshot of a worker's health.
type DeviceStatusSnapshot struct {
	PhoneID           string
	Label             string
	Port              string
	State             DeviceState
	BootAttemptDone   bool
	ConnectedSince    time.Time
	LastError         string
	ConsecutiveErrors int
	ReconnectCount    int
	IMEI              string
	ICCID             string
	PhoneNumber       string
	Signal            int
	NetName           string
	PendingMultipart  int
}

// SendSMSRequest specifies an outbound SMS dispatched to a particular TTY DeviceWorker.
type SendSMSRequest struct {
	Recipient string
	Text      string
	CreatorID string
}

// SendSMSOutcome reports the result of an outbound SMS transmission.
type SendSMSOutcome struct {
	PhoneID     string
	DeviceLabel string
	Port        string
	Recipient   string
	PartsCount  int
	MessageRef  int
	Duration    time.Duration
}

type workerSendJob struct {
	req    SendSMSRequest
	respCh chan workerSendResp
}

type workerSendResp struct {
	outcome SendSMSOutcome
	err     error
}

// WorkerOptions configures optional hooks and runtime dependencies for DeviceWorker.
type WorkerOptions struct {
	GammuDebug          bool
	EnqueueSMSPush      bool
	NotifyDeviceEvents  bool
	DeviceAlertCooldown time.Duration
	NodeInspector       NodeInspector
	TriggerNotifier     func()
	NowFunc             func() time.Time
	LockOSThread        bool
}

// DeviceWorker owns a single TTY port and libgammu GSM_StateMachine lifecycle,
// handling non-blocking startup retries, runtime disconnect detection (device node
// inode/presence checks + libgammu error thresholds), multipart SMS assembly,
// atomic MySQL persistence, and SIM slot cleanup.
type DeviceWorker struct {
	cfg           config.DeviceConfig
	factory       gammu.ModemFactory
	store         store.Store
	logger        *slog.Logger
	opts          WorkerOptions
	nodeInspector NodeInspector
	now           func() time.Time
	assembler     *MultipartAssembler

	bootDoneOnce sync.Once
	bootDoneCh   chan struct{}
	sendCh       chan workerSendJob

	statusMu sync.RWMutex
	status   DeviceStatusSnapshot

	// Single-goroutine runtime state (only accessed inside Run).
	modem              gammu.Modem
	connectedNode      NodeIdentity
	lastIMEI           string
	lastICCID          string
	lastPhoneNumber    string
	consecutiveErrors  int
	backoff            time.Duration
	needsRecoveryAlert bool
	lastOfflineAlertAt time.Time
	loggedMissingNode  bool
}

// NewDeviceWorker creates a worker for one configured TTY device.
func NewDeviceWorker(
	cfg config.DeviceConfig,
	factory gammu.ModemFactory,
	st store.Store,
	logger *slog.Logger,
	opts WorkerOptions,
) *DeviceWorker {
	if logger == nil {
		logger = slog.Default()
	}
	inspector := opts.NodeInspector
	if inspector == nil {
		inspector = DefaultNodeInspector
	}
	nowFn := opts.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	if opts.DeviceAlertCooldown <= 0 {
		opts.DeviceAlertCooldown = time.Minute
	}

	return &DeviceWorker{
		cfg:           cfg,
		factory:       factory,
		store:         st,
		logger:        logger.With("phone_id", cfg.PhoneID, "port", cfg.Port),
		opts:          opts,
		nodeInspector: inspector,
		now:           nowFn,
		assembler:     NewMultipartAssembler(cfg.MultipartTimeout),
		bootDoneCh:    make(chan struct{}),
		sendCh:        make(chan workerSendJob, 8),
		backoff:       cfg.ReconnectBackoff,
		status: DeviceStatusSnapshot{
			PhoneID: cfg.PhoneID,
			Label:   cfg.Label,
			Port:    cfg.Port,
			State:   StateStarting,
			Signal:  -1,
		},
	}
}

// Snapshot returns a thread-safe copy of this worker's current health status.
func (w *DeviceWorker) Snapshot() DeviceStatusSnapshot {
	w.statusMu.RLock()
	defer w.statusMu.RUnlock()
	return w.status
}

// BootAttemptDone returns a channel that closes as soon as the worker completes
// its very first connection attempt (whether it succeeded or failed).
func (w *DeviceWorker) BootAttemptDone() <-chan struct{} {
	return w.bootDoneCh
}

// SendSMS enqueues an outbound SMS to run serially on the worker's OS thread that owns
// the libgammu GSM_StateMachine. Fails fast if the TTY device is currently offline.
func (w *DeviceWorker) SendSMS(ctx context.Context, req SendSMSRequest) (SendSMSOutcome, error) {
	snap := w.Snapshot()
	if snap.State != StateOnline {
		reason := snap.LastError
		if reason == "" {
			reason = string(snap.State)
		}
		return SendSMSOutcome{}, fmt.Errorf("设备 %s [%s] (%s) 当前不在线（%s），无法发送短信",
			snap.Label, snap.PhoneID, snap.Port, reason)
	}

	job := workerSendJob{
		req:    req,
		respCh: make(chan workerSendResp, 1),
	}

	select {
	case <-ctx.Done():
		return SendSMSOutcome{}, ctx.Err()
	case w.sendCh <- job:
	}

	select {
	case <-ctx.Done():
		return SendSMSOutcome{}, ctx.Err()
	case resp := <-job.respCh:
		return resp.outcome, resp.err
	}
}

func (w *DeviceWorker) markBootAttemptDone() {
	w.bootDoneOnce.Do(func() {
		w.statusMu.Lock()
		w.status.BootAttemptDone = true
		w.statusMu.Unlock()
		close(w.bootDoneCh)
	})
}

// Run executes the worker lifecycle until ctx is canceled.
// It never returns early on TTY startup failure or runtime disconnection; instead
// it cleanly releases dead handles and retries with exponential backoff.
func (w *DeviceWorker) Run(ctx context.Context) {
	if w.opts.LockOSThread {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}

	defer w.shutdownModem()

	for {
		if ctx.Err() != nil {
			return
		}

		if w.modem == nil {
			if err := w.tryConnect(ctx); err != nil {
				w.markBootAttemptDone()
				if !w.sleepBackoff(ctx) {
					return
				}
				continue
			}
			w.markBootAttemptDone()
		}

		w.runConnectedLoop(ctx)
	}
}

func (w *DeviceWorker) tryConnect(ctx context.Context) error {
	node, err := w.nodeInspector(w.cfg.Port)
	if err != nil {
		reason := fmt.Sprintf("TTY device unavailable: %v", err)
		w.updateOfflineStatus(reason)
		w.needsRecoveryAlert = true
		if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
			if !w.loggedMissingNode {
				w.logger.Warn("TTY device node not found, waiting for device to appear", "error", err)
				w.loggedMissingNode = true
			} else {
				w.logger.Debug("TTY device node still absent, waiting for reconnect", "error", err)
			}
		} else {
			w.logger.Warn("inspect TTY device node failed", "error", err)
		}
		return err
	}
	w.loggedMissingNode = false

	modem, err := w.factory.Open(gammu.OpenOptions{
		Port:        w.cfg.Port,
		Connection:  w.cfg.Connection,
		Model:       w.cfg.Model,
		Debug:       w.opts.GammuDebug,
		ICCIDATCmd:  w.cfg.ICCIDATCmd,
		NumberATCmd: w.cfg.NumberATCmd,
	})
	if err != nil {
		reason := fmt.Sprintf("open libgammu connection failed: %v", err)
		w.updateOfflineStatus(reason)
		w.needsRecoveryAlert = true
		w.logger.Warn("failed to initialize TTY modem, will retry", "error", err, "next_backoff", w.backoff.String())
		return err
	}

	w.modem = modem
	w.connectedNode = node
	w.consecutiveErrors = 0
	w.backoff = w.cfg.ReconnectBackoff
	w.lastICCID = ""
	w.lastPhoneNumber = ""

	info, infoErr := w.modem.ReadDeviceInfo()
	if infoErr != nil {
		if gammu.IsImmediateDisconnect(infoErr) {
			w.logger.Warn("modem disconnected immediately after open", "error", infoErr)
			w.closeDeadModem()
			w.updateOfflineStatus(infoErr.Error())
			w.needsRecoveryAlert = true
			return infoErr
		}
		w.logger.Warn("initial device info query returned non-fatal error", "error", infoErr)
	} else {
		if info.IMEI != "" {
			w.lastIMEI = info.IMEI
		}
		w.lastICCID = info.ICCID
		w.lastPhoneNumber = info.PhoneNumber
	}

	timeoutSec := int(w.cfg.HeartbeatInterval.Seconds()) * 3
	if timeoutSec < 60 {
		timeoutSec = 60
	}
	if err := w.store.UpsertPhoneOnline(ctx, store.PhoneStatus{
		PhoneID:        w.cfg.PhoneID,
		IMEI:           info.IMEI,
		IMSI:           info.IMSI,
		NetCode:        info.NetCode,
		NetName:        info.NetName,
		Battery:        info.Battery,
		Signal:         info.Signal,
		TimeoutSeconds: timeoutSec,
	}); err != nil && ctx.Err() == nil {
		w.logger.Warn("update Gammu phones table on connect failed", "error", err)
	}

	w.statusMu.Lock()
	wasRecovering := w.needsRecoveryAlert
	w.status.State = StateOnline
	w.status.ConnectedSince = w.now()
	w.status.LastError = ""
	w.status.ConsecutiveErrors = 0
	if info.IMEI != "" {
		w.status.IMEI = info.IMEI
	}
	w.status.ICCID = info.ICCID
	w.status.PhoneNumber = info.PhoneNumber
	w.status.Signal = info.Signal
	w.status.NetName = info.NetName
	w.statusMu.Unlock()

	w.logger.Info("TTY modem connected and listening",
		"connection", w.cfg.Connection,
		"imei", info.IMEI,
		"imsi", info.IMSI,
		"iccid", info.ICCID,
		"phone_number", info.PhoneNumber,
		"signal", info.Signal,
		"network", info.NetName,
		"recovered", wasRecovering,
	)

	if wasRecovering {
		w.needsRecoveryAlert = false
		w.enqueueRecoveryAlert(ctx, info)
	}

	// Drain any SMS accumulated on SIM card while offline immediately upon connection.
	w.pollOnce(ctx)
	return nil
}

func (w *DeviceWorker) runConnectedLoop(ctx context.Context) {
	pollTicker := time.NewTicker(w.cfg.PollInterval)
	defer pollTicker.Stop()

	hbTicker := time.NewTicker(w.cfg.HeartbeatInterval)
	defer hbTicker.Stop()

	defer w.drainQueuedSendJobs("串口连接已断开，发送任务已中止")

	for w.modem != nil {
		select {
		case <-ctx.Done():
			return
		case job := <-w.sendCh:
			if !w.verifyDeviceNode(ctx) {
				job.respCh <- workerSendResp{err: errors.New("串口设备节点已断开，无法发送短信")}
				return
			}
			w.executeSendJob(ctx, job)
		case <-pollTicker.C:
			if !w.verifyDeviceNode(ctx) {
				return
			}
			w.pollOnce(ctx)
		case <-hbTicker.C:
			if !w.verifyDeviceNode(ctx) {
				return
			}
			w.heartbeatOnce(ctx)
		}
	}
}

func (w *DeviceWorker) drainQueuedSendJobs(reason string) {
	for {
		select {
		case job := <-w.sendCh:
			job.respCh <- workerSendResp{err: errors.New(reason)}
		default:
			return
		}
	}
}

func (w *DeviceWorker) executeSendJob(ctx context.Context, job workerSendJob) {
	if w.modem == nil {
		job.respCh <- workerSendResp{err: errors.New("串口当前未连接")}
		return
	}

	start := w.now()
	res, err := w.modem.SendSMS(job.req.Recipient, job.req.Text, w.cfg.SendTimeout)
	elapsed := w.now().Sub(start)
	if elapsed < 0 {
		elapsed = 0
	}

	rec := store.SentSMSRecord{
		PhoneID:           w.cfg.PhoneID,
		IMEI:              w.lastIMEI,
		DestinationNumber: job.req.Recipient,
		Class:             -1,
		TextDecoded:       job.req.Text,
		PartsCount:        res.PartsCount,
		TPMR:              res.MessageRef,
		Success:           err == nil,
		StatusError:       -1,
		CreatorID:         job.req.CreatorID,
		SentAt:            w.now(),
	}
	if err != nil {
		rec.StatusError = 1
	}

	if dbErr := w.store.RecordSentSMS(ctx, rec); dbErr != nil && ctx.Err() == nil {
		w.logger.Warn("record outbound SMS into Gammu sentitems failed", "recipient", job.req.Recipient, "error", dbErr)
	}

	if err != nil {
		w.recordModemError(ctx, "send_sms", err)
		job.respCh <- workerSendResp{err: err}
		return
	}

	w.consecutiveErrors = 0
	w.statusMu.Lock()
	w.status.ConsecutiveErrors = 0
	w.statusMu.Unlock()

	w.logger.Info("outbound SMS sent successfully",
		"recipient", job.req.Recipient,
		"parts", res.PartsCount,
		"mr", res.MessageRef,
		"duration", elapsed.String(),
		"creator", job.req.CreatorID,
	)

	job.respCh <- workerSendResp{
		outcome: SendSMSOutcome{
			PhoneID:     w.cfg.PhoneID,
			DeviceLabel: w.cfg.Label,
			Port:        w.cfg.Port,
			Recipient:   job.req.Recipient,
			PartsCount:  res.PartsCount,
			MessageRef:  res.MessageRef,
			Duration:    elapsed,
		},
	}
}

func (w *DeviceWorker) verifyDeviceNode(ctx context.Context) bool {
	node, err := w.nodeInspector(w.cfg.Port)
	if err != nil {
		w.handleRuntimeDisconnect(ctx, fmt.Sprintf("TTY 设备节点丢失 (%v)", err))
		return false
	}
	if node != w.connectedNode {
		w.handleRuntimeDisconnect(ctx, fmt.Sprintf("检测到 TTY 设备节点变更/USB 重枚举 (dev/ino %d:%d -> %d:%d)",
			w.connectedNode.Dev, w.connectedNode.Ino, node.Dev, node.Ino))
		return false
	}
	return true
}

func (w *DeviceWorker) pollOnce(ctx context.Context) {
	if w.modem == nil {
		return
	}

	groups, err := w.modem.PollSMSGroups()
	if err != nil {
		w.recordModemError(ctx, "poll_sms", err)
		return
	}

	w.consecutiveErrors = 0
	w.statusMu.Lock()
	w.status.ConsecutiveErrors = 0
	w.statusMu.Unlock()

	readyMsgs := w.assembler.Process(groups, w.now())
	w.statusMu.Lock()
	w.status.PendingMultipart = w.assembler.PendingCount()
	w.statusMu.Unlock()
	for _, msg := range readyMsgs {
		if ctx.Err() != nil {
			return
		}
		inboxID, queueID, saveErr := w.store.SaveIncomingSMS(ctx, store.IncomingSMSRecord{
			PhoneID:       w.cfg.PhoneID,
			DeviceLabel:   formatDeviceLabelWithSIM(w.cfg.Label, w.lastPhoneNumber, w.lastICCID),
			DevicePort:    w.cfg.Port,
			IMEI:          w.lastIMEI,
			SenderNumber:  msg.SenderNumber,
			SMSCNumber:    msg.SMSCNumber,
			ReceivingTime: msg.ReceivingTime,
			Coding:        msg.Coding,
			Class:         msg.Class,
			FullText:      msg.FullText,
			PartInfo:      msg.PartInfo,
			Parts:         msg.Parts,
			EnqueuePush:   w.opts.EnqueueSMSPush,
		})
		if saveErr != nil {
			// Do NOT delete from SIM if MySQL commit failed; next poll will safely retry.
			w.logger.Error("persist SMS to MySQL failed, keeping SMS on SIM for retry",
				"sender", msg.SenderNumber,
				"locations", msg.Locations,
				"error", saveErr,
			)
			continue
		}

		w.logger.Info("SMS persisted to MySQL",
			"inbox_id", inboxID,
			"queue_id", queueID,
			"sender", msg.SenderNumber,
			"parts", msg.PartInfo,
			"locations", msg.Locations,
		)

		if w.opts.EnqueueSMSPush && w.opts.TriggerNotifier != nil {
			w.opts.TriggerNotifier()
		}

		if w.cfg.DeleteAfterStoreEnabled() {
			for _, loc := range msg.Locations {
				if delErr := w.modem.DeleteSMSLocation(loc); delErr != nil {
					w.logger.Warn("failed to delete stored SMS slot from SIM", "location", loc, "error", delErr)
					if gammu.IsImmediateDisconnect(delErr) {
						w.handleRuntimeDisconnect(ctx, fmt.Sprintf("删卡时串口断开: %v", delErr))
						return
					}
				}
			}
		}
	}
}

func (w *DeviceWorker) heartbeatOnce(ctx context.Context) {
	if w.modem == nil {
		return
	}
	info, err := w.modem.ReadDeviceInfo()
	if err != nil {
		w.recordModemError(ctx, "heartbeat", err)
		return
	}
	w.consecutiveErrors = 0
	if info.IMEI != "" {
		w.lastIMEI = info.IMEI
	}
	if info.ICCID != "" {
		w.lastICCID = info.ICCID
	}
	if info.PhoneNumber != "" {
		w.lastPhoneNumber = info.PhoneNumber
	}
	w.statusMu.Lock()
	w.status.ConsecutiveErrors = 0
	w.status.Signal = info.Signal
	if info.NetName != "" {
		w.status.NetName = info.NetName
	}
	if info.IMEI != "" {
		w.status.IMEI = info.IMEI
	}
	if info.ICCID != "" {
		w.status.ICCID = info.ICCID
	}
	if info.PhoneNumber != "" {
		w.status.PhoneNumber = info.PhoneNumber
	}
	w.statusMu.Unlock()

	timeoutSec := int(w.cfg.HeartbeatInterval.Seconds()) * 3
	if timeoutSec < 60 {
		timeoutSec = 60
	}
	if err := w.store.UpsertPhoneOnline(ctx, store.PhoneStatus{
		PhoneID:        w.cfg.PhoneID,
		IMEI:           info.IMEI,
		IMSI:           info.IMSI,
		NetCode:        info.NetCode,
		NetName:        info.NetName,
		Battery:        info.Battery,
		Signal:         info.Signal,
		TimeoutSeconds: timeoutSec,
	}); err != nil && ctx.Err() == nil {
		w.logger.Warn("heartbeat update Gammu phones table failed", "error", err)
	}
}

func (w *DeviceWorker) recordModemError(ctx context.Context, op string, err error) {
	if gammu.IsImmediateDisconnect(err) {
		w.handleRuntimeDisconnect(ctx, fmt.Sprintf("%s 检测到串口断开: %v", op, err))
		return
	}

	w.consecutiveErrors++
	w.statusMu.Lock()
	w.status.ConsecutiveErrors = w.consecutiveErrors
	w.status.LastError = err.Error()
	w.statusMu.Unlock()

	w.logger.Warn("transient modem error",
		"op", op,
		"consecutive_errors", w.consecutiveErrors,
		"max_consecutive_errors", w.cfg.MaxConsecutiveErrors,
		"error", err,
	)

	if w.consecutiveErrors >= w.cfg.MaxConsecutiveErrors {
		w.handleRuntimeDisconnect(ctx, fmt.Sprintf("连续 %d 次通信失败 (%s: %v)，强制断开重连", w.consecutiveErrors, op, err))
	}
}

func (w *DeviceWorker) handleRuntimeDisconnect(ctx context.Context, reason string) {
	w.logger.Error("TTY modem disconnected at runtime, closing handle and scheduling reconnect", "reason", reason)
	w.closeDeadModem()

	w.statusMu.Lock()
	w.status.State = StateOffline
	w.status.LastError = reason
	w.status.Signal = -1
	w.status.ReconnectCount++
	w.statusMu.Unlock()

	w.needsRecoveryAlert = true

	// Reflect offline state in Gammu's `phones` table.
	dbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := w.store.MarkPhoneOffline(dbCtx, w.cfg.PhoneID, w.lastIMEI); err != nil {
		w.logger.Warn("mark phone offline in MySQL failed", "error", err)
	}
	cancel()

	// Send rate-limited disconnect alert to Telegram if enabled.
	if w.opts.NotifyDeviceEvents && ctx.Err() == nil {
		now := w.now()
		if w.lastOfflineAlertAt.IsZero() || now.Sub(w.lastOfflineAlertAt) >= w.opts.DeviceAlertCooldown {
			w.lastOfflineAlertAt = now
			content := fmt.Sprintf("🔌 运行期间串口连接已断开，后台正在自动重连。\n原因：%s", reason)
			if _, err := w.store.EnqueueDeviceAlert(ctx, store.DeviceAlertRecord{
				PhoneID:     w.cfg.PhoneID,
				DeviceLabel: w.cfg.Label,
				DevicePort:  w.cfg.Port,
				AlertTime:   now,
				Content:     content,
			}); err != nil {
				w.logger.Warn("enqueue runtime disconnect alert failed", "error", err)
			} else if w.opts.TriggerNotifier != nil {
				w.opts.TriggerNotifier()
			}
		}
	}
}

func (w *DeviceWorker) enqueueRecoveryAlert(ctx context.Context, info gammu.DeviceInfo) {
	if !w.opts.NotifyDeviceEvents || ctx.Err() != nil {
		return
	}
	content := fmt.Sprintf("✅ 串口已恢复连接并重新开始监听短信。\n本机号码：%s\nICCID：%s\nIMEI：%s\n信号：%d%%\n运营商：%s",
		fallbackDash(info.PhoneNumber), fallbackDash(info.ICCID), fallbackDash(info.IMEI), info.Signal, fallbackDash(info.NetName))
	if _, err := w.store.EnqueueDeviceAlert(ctx, store.DeviceAlertRecord{
		PhoneID:     w.cfg.PhoneID,
		DeviceLabel: w.cfg.Label,
		DevicePort:  w.cfg.Port,
		AlertTime:   w.now(),
		Content:     content,
	}); err != nil {
		w.logger.Warn("enqueue recovery alert failed", "error", err)
	} else if w.opts.TriggerNotifier != nil {
		w.opts.TriggerNotifier()
	}
}

func (w *DeviceWorker) updateOfflineStatus(reason string) {
	w.statusMu.Lock()
	w.status.State = StateOffline
	w.status.LastError = reason
	w.statusMu.Unlock()
}

func (w *DeviceWorker) closeDeadModem() {
	if w.modem != nil {
		_ = w.modem.Close()
		w.modem = nil
	}
}

func (w *DeviceWorker) shutdownModem() {
	if w.modem != nil {
		w.logger.Info("closing TTY modem connection for graceful shutdown")
		_ = w.modem.Close()
		w.modem = nil
		dbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = w.store.MarkPhoneOffline(dbCtx, w.cfg.PhoneID, w.lastIMEI)
		cancel()
	}
}

func (w *DeviceWorker) sleepBackoff(ctx context.Context) bool {
	wait := w.backoff
	if wait <= 0 {
		wait = w.cfg.ReconnectBackoff
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		next := w.backoff * 2
		if next > w.cfg.MaxReconnectBackoff {
			next = w.cfg.MaxReconnectBackoff
		}
		w.backoff = next
		return true
	}
}

func fallbackDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func formatDeviceLabelWithSIM(label, phoneNumber, iccid string) string {
	if phoneNumber != "" {
		if !strings.Contains(label, phoneNumber) {
			return fmt.Sprintf("%s (%s)", label, phoneNumber)
		}
		return label
	}
	if iccid != "" {
		if !strings.Contains(label, iccid) {
			return fmt.Sprintf("%s (ICCID:%s)", label, iccid)
		}
		return label
	}
	return label
}
