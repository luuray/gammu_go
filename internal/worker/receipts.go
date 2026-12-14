package worker

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
)

// Bind receipts to physical identities, never to mutable aliases or labels.
func receiptSource(info gammu.DeviceInfo, port string) string {
	if key := SIMKeyFor(info.ICCID, ""); key != "" {
		return key
	}
	if info.IMSI != "" {
		return "imsi:" + info.IMSI
	}
	if key := SIMKeyFor("", info.PhoneNumber); key != "" {
		return key
	}
	if info.IMEI != "" {
		return "imei:" + info.IMEI
	}
	return "port:" + port
}

func partKey(p gammu.RawSMSPart) store.PartKey {
	// Use the modem timestamp (including a missing timestamp), not the local
	// time assigned later by the assembler. Include the slot so two identical
	// SMS delivered at the same second to different slots are distinct.
	data := fmt.Sprintf("%d:%d:%d:%q:%q:%q:%d:%x:%d:%d:%d:%q",
		p.Folder, p.Location, p.ReceivingTime.Unix(), p.SenderNumber, p.SMSCNumber,
		p.Coding, p.Class, p.UDH, p.UDHRef, p.PartNumber, p.AllParts, p.Text)
	return sha256.Sum256([]byte(data))
}

// Exclude committed fragments before assembly. A partial delete must not turn
// the remaining slots into a new timeout-flushed message after a restart.
func (w *DeviceWorker) pendingParts(groups []gammu.LinkedSMSGroup) ([]gammu.LinkedSMSGroup, map[store.PartKey]int) {
	present := make(map[store.PartKey]int)
	var pending []gammu.LinkedSMSGroup
	for _, group := range groups {
		var parts []gammu.RawSMSPart
		for _, p := range group.Parts {
			key := partKey(p)
			if _, seen := present[key]; seen {
				continue
			}
			present[key] = p.Location
			if !w.receipts[key] {
				parts = append(parts, p)
			}
		}
		if len(parts) != len(group.Parts) {
			group.DecodedText = ""
		}
		if len(parts) > 0 {
			group.Parts = parts
			pending = append(pending, group)
		}
	}
	return pending, present
}

func (w *DeviceWorker) cleanStoredParts(ctx context.Context, present map[store.PartKey]int) {
	var gone []store.PartKey
	for key := range w.receipts {
		loc, visible := present[key]
		if visible {
			if !w.cfg.DeleteAfterStoreEnabled() {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			if err := w.modem.DeleteSMSLocation(loc); err != nil {
				w.logger.Warn("failed to delete stored SMS slot from SIM", "location", loc, "error", err)
				if gammu.IsImmediateDisconnect(err) {
					w.handleRuntimeDisconnect(ctx, fmt.Sprintf("删卡时串口断开: %v", err))
					return
				}
				continue
			}
		}
		gone = append(gone, key)
	}
	if len(gone) == 0 {
		return
	}
	// A reused slot must be eligible again even when it has no timestamp.
	for _, key := range gone {
		delete(w.receipts, key)
	}
	if err := w.store.ForgetSMSReceipts(ctx, w.receiptSource, gone); err != nil {
		w.logger.Warn("retire SMS receipts failed; will reconcile on next poll", "error", err)
		w.receipts = nil
	}
}
