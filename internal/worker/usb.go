package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
)

// USBSlot distinguishes the card to find from evidence read during this scan.
// An owned node must never be opened a second time, even if the read failed.
type USBSlot struct {
	Device        config.DeviceConfig
	ExpectedICCID string
	LastICCID     string
	OwnedNode     *NodeIdentity
	LiveICCID     string
}

type USBScanner func(ctx context.Context, slots []USBSlot, knownICCIDs map[string]bool) ([]USBBinding, error)

type USBBinding = config.PortBinding

type usbRequest struct {
	ctx      context.Context
	ready    chan USBSlot
	decision chan usbDecision
}

type usbDecision struct {
	binding USBBinding
	applied chan<- struct{}
	resume  <-chan struct{}
}

// RescanUSB lets each worker probe its own modem, then keeps healthy ports
// polling while the scanner checks free USB interfaces. Reconnects wait until
// every old handle involved in a move has been released, including swaps.
func (m *Manager) RescanUSB(ctx context.Context, scan USBScanner, save func(context.Context, []USBBinding) error) ([]USBBinding, error) {
	if !m.rescanMu.TryLock() {
		return nil, errors.New("USB 重新扫描正在进行中")
	}
	defer m.rescanMu.Unlock()
	if m.runCtx == nil {
		return nil, errors.New("串口服务尚未启动")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	stop := context.AfterFunc(m.runCtx, cancel)
	defer stop()

	requests := make([]usbRequest, len(m.workers))
	for i, w := range m.workers {
		if w.usbConflict {
			return nil, fmt.Errorf("多个 SIM 档案使用同一 last_port：%s", w.Snapshot().Port)
		}
		req := usbRequest{ctx, make(chan USBSlot, 1), make(chan usbDecision, 1)}
		// An empty closed channel aborts the scan without changing the path.
		defer close(req.decision)
		select {
		case w.usbCh <- req:
			requests[i] = req
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	slots := make([]USBSlot, len(requests))
	for i, req := range requests {
		select {
		case slots[i] = <-req.ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	bindings, err := scan(ctx, slots, m.resolver.knownICCIDs())
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(bindings) != len(requests) {
		return nil, errors.New("USB 扫描结果数量与设备不符")
	}
	// The file replacement is the commit point. If saving fails the deferred
	// channel closes release all workers on their original ports.
	if save != nil {
		if err := save(ctx, bindings); err != nil {
			return nil, fmt.Errorf("保存配置失败，未切换串口：%w", err)
		}
	}

	// Once committed, finish the whole handoff even if the client leaves.
	applied := make(chan struct{}, len(requests))
	resume := make(chan struct{})
	defer close(resume)
	for i, req := range requests {
		req.decision <- usbDecision{bindings[i], applied, resume}
	}
	for range requests {
		select {
		case <-applied:
		case <-m.runCtx.Done():
			return nil, m.runCtx.Err()
		}
	}
	return bindings, nil
}

func (w *DeviceWorker) prepareUSB(ctx context.Context, req usbRequest) {
	w.usbDecision = req.decision
	slot := USBSlot{Device: w.cfg, ExpectedICCID: w.usbICCID, LastICCID: w.lastInfo.ICCID}
	if w.modem != nil && w.verifyDeviceNode(ctx) {
		node := w.connectedNode
		slot.OwnedNode = &node
		live, err := w.modem.ReadSIMIdentity(req.ctx)
		if !w.verifyDeviceNode(ctx) {
			slot.OwnedNode = nil
		} else if err == nil && req.ctx.Err() == nil {
			slot.LiveICCID = config.CanonicalICCID(live.ICCID)
			if slot.LiveICCID != "" && slot.LiveICCID != config.CanonicalICCID(w.lastInfo.ICCID) {
				// A SIM swap need not change the tty inode. Stop polling with
				// the stale identity even if the scan is later cancelled.
				w.handleRuntimeDisconnect(ctx, "USB 扫描发现 SIM 身份变化")
			}
		}
	}
	req.ready <- slot
}

func (w *DeviceWorker) applyUSB(d usbDecision) {
	w.usbDecision = nil
	if d.applied == nil {
		return
	}
	b := d.binding
	if b.Skipped == "" && w.usbICCID == "" {
		// Keep an inferred association even if the next modem open fails.
		w.usbICCID = b.ICCID
	}
	if b.Skipped == "" && b.Port != w.cfg.Port {
		w.logger.Info("USB rescan remapped TTY", "new_port", b.Port, "iccid", b.ICCID)
		// Stop routing to the old modem before closing it. A failed reconnect
		// must not leave its SIM or aliases displayed against the new port.
		w.statusMu.Lock()
		w.cfg.Port = b.Port
		slot := w.cfg.SlotID()
		w.lastInfo = gammu.DeviceInfo{ICCID: b.ICCID}
		sim := w.resolver.Resolve(w.cfg, w.lastInfo)
		w.status = DeviceStatusSnapshot{
			SlotID: slot, Port: b.Port, State: StateStarting, Signal: -1,
			PhoneID: sim.EffectiveID, Label: sim.Label, PrimaryAlias: sim.PrimaryAlias,
			Aliases: sim.Aliases, ICCID: sim.ICCID, PhoneNumber: sim.PhoneNumber,
			BootAttemptDone: w.status.BootAttemptDone, ReconnectCount: w.status.ReconnectCount,
		}
		w.statusMu.Unlock()
		w.shutdownModem()
		w.logger = w.baseLogger.With("slot", slot, "port", b.Port)
		w.assembler.Reset()
		w.lastIMEI = ""
		w.backoff = w.cfg.ReconnectBackoff
	}
	d.applied <- struct{}{}
	<-d.resume
}
