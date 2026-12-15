package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/luuray/gammu_go/internal/config"
)

// USBSlot distinguishes the card to find from evidence read during this scan.
// An owned node must never be opened a second time, even if the read failed.
type USBSlot struct {
	Device        config.DeviceConfig
	ExpectedICCID string
	OwnedNode     *NodeIdentity
	LiveICCID     string
}

// USBBinding describes one slot after a scan. A skipped slot keeps its old path.
type USBBinding struct {
	ICCID   string `json:"iccid,omitempty"`
	OldPort string `json:"old_port"`
	Port    string `json:"port"`
	Skipped string `json:"skipped,omitempty"`
}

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
func (m *Manager) RescanUSB(ctx context.Context, scan func(context.Context, []USBSlot) ([]USBBinding, error)) ([]USBBinding, error) {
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
	bindings, err := scan(ctx, slots)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(bindings) != len(requests) {
		return nil, errors.New("USB 扫描结果数量与设备不符")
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
	slot := USBSlot{Device: w.cfg, ExpectedICCID: w.usbICCID}
	if slot.ExpectedICCID == "" {
		slot.ExpectedICCID = w.lastInfo.ICCID
	}
	if w.modem != nil && w.verifyDeviceNode(ctx) {
		node := w.connectedNode
		slot.OwnedNode = &node
		live, err := w.modem.ReadSIMIdentity(req.ctx)
		if !w.verifyDeviceNode(ctx) {
			slot.OwnedNode = nil
		} else if err == nil && req.ctx.Err() == nil {
			slot.LiveICCID = config.CanonicalICCID(live.ICCID)
			if slot.ExpectedICCID == "" {
				slot.ExpectedICCID = slot.LiveICCID
			}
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
	if b.Skipped == "" && b.Port != w.cfg.Port {
		w.logger.Info("USB rescan remapped TTY", "new_port", b.Port, "iccid", b.ICCID)
		w.shutdownModem()
		w.assembler.Reset()
		w.lastIMEI = ""
		w.backoff = w.cfg.ReconnectBackoff
		w.statusMu.Lock()
		w.cfg.Port = b.Port
		slot := w.cfg.SlotID()
		w.logger = w.baseLogger.With("slot", slot, "port", b.Port)
		w.status.Port, w.status.SlotID = b.Port, slot
		w.status.State, w.status.LastError = StateStarting, ""
		w.status.IMEI, w.status.NetName, w.status.Signal = "", "", -1
		w.status.PendingMultipart = 0
		w.statusMu.Unlock()
	}
	d.applied <- struct{}{}
	<-d.resume
}
