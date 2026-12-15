package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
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

// DeviceStatusSnapshot is a thread-safe snapshot of a worker's health and current SIM binding.
type DeviceStatusSnapshot struct {
	SlotID            string   // Physical port slot fallback ID (devices[].phone_id or ttyUSBx)
	PhoneID           string   // Dynamically resolved SIM EffectiveID (used for inbox/sentitems/phones)
	Label             string   // Dynamically resolved SIM display label
	PrimaryAlias      string   // Preferred short alias/token for Telegram `/send <alias> ...`
	Aliases           []string // All aliases bound to the currently mounted SIM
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
	Recipient      string
	Text           string
	CreatorID      string
	ExpectedICCID  string // TOCTOU guard: abort if a different SIM card swapped onto this TTY while queued
	ExpectedNumber string // Fallback for a modem that only reports its own number
}

// SendSMSOutcome reports the result of an outbound SMS transmission.
type SendSMSOutcome struct {
	PhoneID      string
	DeviceLabel  string
	PrimaryAlias string
	SIMICCID     string
	SIMNumber    string
	Port         string
	Recipient    string
	PartsCount   int
	MessageRef   int
	Duration     time.Duration
}

type workerSendJob struct {
	ctx     context.Context
	req     SendSMSRequest
	respCh  chan workerSendResp
	started chan struct{}
}

type workerSendResp struct {
	outcome SendSMSOutcome
	err     error
}

type probeJob struct {
	ctx  context.Context
	port string
	resp chan probeResult
}

type probeResult struct {
	sim gammu.SIMIdentity
	err error
}

// WorkerOptions configures optional hooks and runtime dependencies for DeviceWorker.
type WorkerOptions struct {
	GammuDebug          bool
	EnqueueSMSPush      bool
	NotifyDeviceEvents  bool
	DeviceAlertCooldown time.Duration
	DeviceAlertDebounce time.Duration
	NodeInspector       NodeInspector
	SIMResolver         *SIMResolver
	TriggerNotifier     func()
	NowFunc             func() time.Time
	LockOSThread        bool
}

// DeviceWorker owns a single TTY port and libgammu GSM_StateMachine lifecycle,
// handling non-blocking startup retries, runtime disconnect detection (device node
// inode/presence checks + libgammu error thresholds), dynamic SIM identity resolution,
// multipart SMS assembly, atomic MySQL persistence, and SIM slot cleanup.
type DeviceWorker struct {
	cfg           config.DeviceConfig
	factory       gammu.ModemFactory
	store         store.Store
	logger        *slog.Logger
	baseLogger    *slog.Logger
	opts          WorkerOptions
	nodeInspector NodeInspector
	resolver      *SIMResolver
	now           func() time.Time
	assembler     *MultipartAssembler

	bootDoneOnce sync.Once
	bootDoneCh   chan struct{}
	sendCh       chan workerSendJob
	probeCh      chan probeJob
	usbCh        chan usbRequest

	statusMu sync.RWMutex
	status   DeviceStatusSnapshot
	lastInfo gammu.DeviceInfo
	alerts   *alertWindow // guarded by statusMu; nil for immediate notifications

	// Single-goroutine runtime state (only accessed inside Run).
	modem              gammu.Modem
	usbICCID           string
	usbConflict        bool
	usbDecision        <-chan usbDecision
	connectedNode      NodeIdentity
	lastIMEI           string
	activeSIM          ResolvedSIM
	receiptSource      string
	receipts           map[store.PartKey]bool
	consecutiveErrors  int
	backoff            time.Duration
	needsRecoveryAlert bool
	loggedMissingNode  bool
	loggedWWANError    bool

	// Owned by the alert monitor when debouncing, otherwise by Run.
	lastOfflineAlertAt time.Time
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
	resolver := opts.SIMResolver
	if resolver == nil {
		resolver = NewSIMResolver(nil, nil)
	}

	slotID := cfg.SlotID()
	slotLabel := cfg.Label
	if slotLabel == "" {
		slotLabel = slotID
	}

	w := &DeviceWorker{
		cfg:           cfg,
		factory:       factory,
		store:         st,
		logger:        logger.With("slot", slotID, "port", cfg.Port),
		baseLogger:    logger,
		opts:          opts,
		nodeInspector: inspector,
		resolver:      resolver,
		now:           nowFn,
		assembler:     NewMultipartAssembler(cfg.MultipartTimeout),
		bootDoneCh:    make(chan struct{}),
		sendCh:        make(chan workerSendJob, 8),
		probeCh:       make(chan probeJob),
		usbCh:         make(chan usbRequest),
		backoff:       cfg.ReconnectBackoff,
		activeSIM: ResolvedSIM{
			EffectiveID:  slotID,
			Label:        slotLabel,
			PrimaryAlias: slotID,
		},
		status: DeviceStatusSnapshot{
			SlotID:       slotID,
			PhoneID:      slotID,
			Label:        slotLabel,
			PrimaryAlias: slotID,
			Port:         cfg.Port,
			State:        StateStarting,
			Signal:       -1,
		},
	}
	if opts.NotifyDeviceEvents && opts.DeviceAlertDebounce > 0 {
		w.alerts = &alertWindow{changed: make(chan struct{}, 1)}
	}
	return w
}

// Snapshot returns a thread-safe copy of this worker's current health status.
func (w *DeviceWorker) Snapshot() DeviceStatusSnapshot {
	w.statusMu.RLock()
	defer w.statusMu.RUnlock()
	snap := w.status
	if len(w.status.Aliases) > 0 {
		snap.Aliases = append([]string(nil), w.status.Aliases...)
	}
	return snap
}

// RefreshSIMIdentity re-applies SIMResolver to the worker's last probed DeviceInfo
// (e.g. immediately after a user runs Telegram `/alias`).
func (w *DeviceWorker) RefreshSIMIdentity() {
	w.statusMu.Lock()
	defer w.statusMu.Unlock()
	if w.status.State != StateOnline {
		return
	}
	resolved := w.resolver.Resolve(w.cfg, w.lastInfo)
	w.status.PhoneID = resolved.EffectiveID
	w.status.Label = resolved.Label
	w.status.PrimaryAlias = resolved.PrimaryAlias
	w.status.Aliases = append([]string(nil), resolved.Aliases...)
	w.status.ICCID = resolved.ICCID
	w.status.PhoneNumber = resolved.PhoneNumber
}

// BootAttemptDone returns a channel that closes as soon as the worker completes
// its very first connection attempt (whether it succeeded or failed).
func (w *DeviceWorker) BootAttemptDone() <-chan struct{} {
	return w.bootDoneCh
}

// SendSMS enqueues an outbound SMS to run serially on the worker's OS thread that owns
// the libgammu GSM_StateMachine. Fails fast if the TTY device is currently offline.
func (w *DeviceWorker) SendSMS(ctx context.Context, req SendSMSRequest) (SendSMSOutcome, error) {
	if err := ctx.Err(); err != nil {
		return SendSMSOutcome{}, err
	}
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
		ctx:     ctx,
		req:     req,
		respCh:  make(chan workerSendResp, 1),
		started: make(chan struct{}),
	}

	select {
	case <-ctx.Done():
		return SendSMSOutcome{}, ctx.Err()
	case w.sendCh <- job:
	}

	select {
	case <-ctx.Done():
		select {
		case <-job.started:
			return SendSMSOutcome{}, fmt.Errorf("已进入发送阶段，结果未确认，请勿直接重发: %w", ctx.Err())
		default:
		}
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
	if w.alerts != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.monitorAlerts(ctx)
		}()
		defer func() { <-done }()
	}

	for {
		if ctx.Err() != nil {
			return
		}

		if w.modem == nil {
			// No reconnect may race a probe on a free port or a port swap.
			if w.usbDecision != nil {
				w.applyUSB(<-w.usbDecision)
				continue
			}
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
	w.loggedWWANError = false
	w.enforceWWAN()
	w.consecutiveErrors = 0
	w.backoff = w.cfg.ReconnectBackoff
	w.assembler.Reset()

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
	}
	if info.IMEI != "" {
		w.lastIMEI = info.IMEI
	}

	resolved := w.resolver.Resolve(w.cfg, info)
	w.activeSIM = resolved
	w.receiptSource = receiptSource(info, w.cfg.Port)
	w.receipts = nil

	timeoutSec := int(w.cfg.HeartbeatInterval.Seconds()) * 3
	if timeoutSec < 60 {
		timeoutSec = 60
	}
	if err := w.store.UpsertPhoneOnline(ctx, store.PhoneStatus{
		PhoneID:        resolved.EffectiveID,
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
	if w.alerts != nil && w.status.ConnectedSince.IsZero() {
		// Only announce the first connection if startup reported this port.
		wasRecovering = w.alerts.reportedOffline
	}
	w.needsRecoveryAlert = false
	w.lastInfo = info
	w.status.State = StateOnline
	w.status.ConnectedSince = w.now()
	w.status.LastError = ""
	w.status.ConsecutiveErrors = 0
	w.status.PhoneID = resolved.EffectiveID
	w.status.Label = resolved.Label
	w.status.PrimaryAlias = resolved.PrimaryAlias
	w.status.Aliases = append([]string(nil), resolved.Aliases...)
	if info.IMEI != "" {
		w.status.IMEI = info.IMEI
	}
	w.status.ICCID = resolved.ICCID
	w.status.PhoneNumber = resolved.PhoneNumber
	w.status.Signal = info.Signal
	w.status.NetName = info.NetName
	w.statusMu.Unlock()

	w.logger.Info("TTY modem connected and listening",
		"connection", w.cfg.Connection,
		"sim_id", resolved.EffectiveID,
		"alias", resolved.PrimaryAlias,
		"label", resolved.Label,
		"imei", info.IMEI,
		"imsi", info.IMSI,
		"iccid", resolved.ICCID,
		"phone_number", resolved.PhoneNumber,
		"signal", info.Signal,
		"network", info.NetName,
		"recovered", wasRecovering,
	)

	if wasRecovering {
		w.enqueueRecoveryAlert(ctx, resolved, info)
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
		requests := w.usbCh
		if w.usbDecision != nil {
			requests = nil
		}
		select {
		case <-ctx.Done():
			return
		case req := <-requests:
			w.prepareUSB(ctx, req)
		case decision := <-w.usbDecision:
			w.applyUSB(decision)
		case job := <-w.probeCh:
			w.executeProbe(ctx, job)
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

// executeProbe runs on the same thread as polling and sending. Only values
// read from the modem can be used as evidence for a new serial binding.
func (w *DeviceWorker) executeProbe(ctx context.Context, job probeJob) {
	if job.port != w.cfg.Port {
		job.resp <- probeResult{err: errors.New("读卡前串口绑定已变更")}
		return
	}
	if !w.verifyDeviceNode(ctx) {
		job.resp <- probeResult{err: errors.New("读卡前串口设备已变更")}
		return
	}
	probeCtx, cancel := context.WithCancel(job.ctx)
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer cancel()
	if err := probeCtx.Err(); err != nil {
		job.resp <- probeResult{err: err}
		return
	}
	live, err := w.modem.ReadFullSIMIdentity(probeCtx)
	if err == nil && !w.verifyDeviceNode(ctx) {
		err = errors.New("读卡期间串口设备已变更")
	}
	if err == nil && live.ICCID == "" && live.PhoneNumber == "" {
		err = errors.New("无法实时读取 ICCID 或本机号码")
	}
	job.resp <- probeResult{sim: live, err: err}
	if err != nil {
		return
	}
	// A hot swap need not change the USB node. Reconnect before polling
	// another message with the previous SIM's cached identity.
	prevID, nextID := config.CanonicalICCID(w.lastInfo.ICCID), config.CanonicalICCID(live.ICCID)
	prevNum, nextNum := config.CanonicalPhoneDigits(w.lastInfo.PhoneNumber), config.CanonicalPhoneDigits(live.PhoneNumber)
	if (nextID != "" && nextID != prevID) || (nextNum != "" && nextNum != prevNum) {
		w.handleRuntimeDisconnect(ctx, "实时读卡发现 SIM 身份变化，重新连接")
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
	if err := job.ctx.Err(); err != nil {
		job.respCh <- workerSendResp{err: err}
		return
	}
	if w.modem == nil {
		job.respCh <- workerSendResp{err: errors.New("串口当前未连接")}
		return
	}

	// Re-resolve active SIM in case a runtime `/alias` was updated before this job ran.
	w.statusMu.RLock()
	lastInfo := w.lastInfo
	w.statusMu.RUnlock()
	active := w.resolver.Resolve(w.cfg, lastInfo)
	w.activeSIM = active

	// A SIM can change without a USB re-enumeration. Never use a profile's
	// configured ICCID as evidence of what is physically inserted.
	expectID := config.CanonicalICCID(job.req.ExpectedICCID)
	expectNum := config.CanonicalPhoneDigits(job.req.ExpectedNumber)
	if expectID != "" || expectNum != "" {
		probeCtx, cancel := context.WithCancel(job.ctx)
		stop := context.AfterFunc(ctx, cancel)
		live, err := w.modem.ReadSIMIdentity(probeCtx)
		stop()
		cancel()
		if err != nil {
			job.respCh <- workerSendResp{err: fmt.Errorf("发信前读取 SIM 失败: %w", err)}
			return
		}
		want, got := expectID, config.CanonicalICCID(live.ICCID)
		if want == "" {
			want, got = expectNum, config.CanonicalPhoneDigits(live.PhoneNumber)
		}
		if got == "" || got != want {
			err := fmt.Errorf("串口 %s 上的 SIM 卡已变更或无法核实，已中止发送", w.cfg.Port)
			job.respCh <- workerSendResp{err: err}
			w.handleRuntimeDisconnect(ctx, err.Error())
			return
		}
	}

	// From this point the synchronous modem submission cannot be recalled.
	close(job.started)
	if err := job.ctx.Err(); err != nil {
		job.respCh <- workerSendResp{err: err}
		return
	}
	if err := ctx.Err(); err != nil {
		job.respCh <- workerSendResp{err: err}
		return
	}

	start := w.now()
	res, err := w.modem.SendSMS(job.req.Recipient, job.req.Text, w.cfg.SendTimeout)
	elapsed := w.now().Sub(start)
	if elapsed < 0 {
		elapsed = 0
	}

	rec := store.SentSMSRecord{
		PhoneID:           active.EffectiveID,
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
		"sim_id", active.EffectiveID,
		"alias", active.PrimaryAlias,
		"recipient", job.req.Recipient,
		"parts", res.PartsCount,
		"mr", res.MessageRef,
		"duration", elapsed.String(),
		"creator", job.req.CreatorID,
	)

	job.respCh <- workerSendResp{
		outcome: SendSMSOutcome{
			PhoneID:      active.EffectiveID,
			DeviceLabel:  active.Label,
			PrimaryAlias: active.PrimaryAlias,
			SIMICCID:     active.ICCID,
			SIMNumber:    active.PhoneNumber,
			Port:         w.cfg.Port,
			Recipient:    job.req.Recipient,
			PartsCount:   res.PartsCount,
			MessageRef:   res.MessageRef,
			Duration:     elapsed,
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

	if w.receipts == nil {
		w.receipts, err = w.store.ListSMSReceipts(ctx, w.receiptSource)
		if err != nil {
			w.receipts = nil
			w.logger.Error("load SMS receipts failed, keeping SMS on SIM", "error", err)
			return
		}
	}
	pending, present := w.pendingParts(groups)
	readyMsgs := w.assembler.Process(pending, w.now())
	w.statusMu.Lock()
	w.status.PendingMultipart = w.assembler.PendingCount()
	lastInfo := w.lastInfo
	w.statusMu.Unlock()

	active := w.resolver.Resolve(w.cfg, lastInfo)
	w.activeSIM = active

	for _, msg := range readyMsgs {
		if ctx.Err() != nil {
			return
		}
		inboxID, queueID, saveErr := w.store.SaveIncomingSMS(ctx, store.IncomingSMSRecord{
			SIMKey:        w.receiptSource,
			PartKeys:      msg.PartKeys,
			PhoneID:       active.EffectiveID,
			DeviceLabel:   active.Label,
			DevicePort:    w.cfg.Port,
			SIMICCID:      active.ICCID,
			SIMNumber:     active.PhoneNumber,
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
			if errors.Is(saveErr, store.ErrAlreadyStored) {
				// A COMMIT reply may have been lost. Reload before any deletes.
				w.receipts = nil
				return
			}
			// Do NOT delete from SIM if MySQL commit failed; next poll will safely retry.
			w.logger.Error("persist SMS to MySQL failed, keeping SMS on SIM for retry",
				"sim_id", active.EffectiveID,
				"sender", msg.SenderNumber,
				"locations", msg.Locations,
				"error", saveErr,
			)
			continue
		}

		for _, key := range msg.PartKeys {
			w.receipts[key] = true
		}
		w.logger.Info("SMS persisted to MySQL",
			"sim_id", active.EffectiveID,
			"iccid", active.ICCID,
			"inbox_id", inboxID,
			"queue_id", queueID,
			"sender", msg.SenderNumber,
			"parts", msg.PartInfo,
			"locations", msg.Locations,
		)

		if w.opts.EnqueueSMSPush && w.opts.TriggerNotifier != nil {
			w.opts.TriggerNotifier()
		}
	}
	w.cleanStoredParts(ctx, present)
}

func (w *DeviceWorker) heartbeatOnce(ctx context.Context) {
	if w.modem == nil {
		return
	}
	w.enforceWWAN()
	info, err := w.modem.ReadDeviceInfo()
	if err != nil {
		w.recordModemError(ctx, "heartbeat", err)
		return
	}
	w.consecutiveErrors = 0
	if info.IMEI != "" {
		w.lastIMEI = info.IMEI
	}
	w.statusMu.RLock()
	prevInfo := w.lastInfo
	w.statusMu.RUnlock()
	if info.ICCID == "" {
		info.ICCID = prevInfo.ICCID
	}
	if info.PhoneNumber == "" {
		info.PhoneNumber = prevInfo.PhoneNumber
	}

	resolved := w.resolver.Resolve(w.cfg, info)
	w.activeSIM = resolved

	w.statusMu.Lock()
	w.lastInfo = info
	w.status.ConsecutiveErrors = 0
	w.status.Signal = info.Signal
	w.status.PhoneID = resolved.EffectiveID
	w.status.Label = resolved.Label
	w.status.PrimaryAlias = resolved.PrimaryAlias
	w.status.Aliases = append([]string(nil), resolved.Aliases...)
	if info.NetName != "" {
		w.status.NetName = info.NetName
	}
	if info.IMEI != "" {
		w.status.IMEI = info.IMEI
	}
	w.status.ICCID = resolved.ICCID
	w.status.PhoneNumber = resolved.PhoneNumber
	w.statusMu.Unlock()

	timeoutSec := int(w.cfg.HeartbeatInterval.Seconds()) * 3
	if timeoutSec < 60 {
		timeoutSec = 60
	}
	if err := w.store.UpsertPhoneOnline(ctx, store.PhoneStatus{
		PhoneID:        resolved.EffectiveID,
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
	w.assembler.Reset()

	prevSIM := w.activeSIM

	w.statusMu.Lock()
	w.status.State = StateOffline
	w.status.LastError = reason
	w.status.Signal = -1
	w.status.PendingMultipart = 0
	w.status.ReconnectCount++
	w.statusMu.Unlock()

	w.needsRecoveryAlert = true
	disconnectedAt := w.now()

	// Reflect offline state in Gammu's `phones` table.
	dbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := w.store.MarkPhoneOffline(dbCtx, prevSIM.EffectiveID, w.lastIMEI); err != nil {
		w.logger.Warn("mark phone offline in MySQL failed", "error", err)
	}
	cancel()

	if w.opts.NotifyDeviceEvents && ctx.Err() == nil {
		content := fmt.Sprintf("🔌 运行期间串口连接已断开，后台正在自动重连。\n断开前 SIM：%s（号码：%s ｜ ICCID：%s）\n原因：%s",
			fallbackDash(prevSIM.Label), fallbackDash(prevSIM.PhoneNumber), fallbackDash(prevSIM.ICCID), reason)
		w.notifyState(ctx, StateOffline, store.DeviceAlertRecord{
			PhoneID:     prevSIM.EffectiveID,
			DeviceLabel: prevSIM.Label,
			DevicePort:  w.cfg.Port,
			AlertTime:   disconnectedAt,
			Content:     content,
		})
	}
}

func (w *DeviceWorker) enqueueRecoveryAlert(ctx context.Context, sim ResolvedSIM, info gammu.DeviceInfo) {
	if !w.opts.NotifyDeviceEvents || ctx.Err() != nil {
		return
	}
	content := fmt.Sprintf("✅ 串口已恢复连接并重新开始监听短信。\nSIM 标识：%s（别名：%s）\n本机号码：%s\nICCID：%s\nIMEI：%s\n信号：%d%%\n运营商：%s",
		fallbackDash(sim.EffectiveID), fallbackDash(sim.PrimaryAlias), fallbackDash(sim.PhoneNumber), fallbackDash(sim.ICCID), fallbackDash(info.IMEI), info.Signal, fallbackDash(info.NetName))
	w.notifyState(ctx, StateOnline, store.DeviceAlertRecord{
		PhoneID:     sim.EffectiveID,
		DeviceLabel: sim.Label,
		DevicePort:  w.cfg.Port,
		AlertTime:   w.now(),
		Content:     content,
	})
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
		_ = w.store.MarkPhoneOffline(dbCtx, w.activeSIM.EffectiveID, w.lastIMEI)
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
	case req := <-w.usbCh:
		w.prepareUSB(ctx, req)
		return true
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
