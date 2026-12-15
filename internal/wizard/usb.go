package wizard

import (
	"cmp"
	"context"
	"path/filepath"
	"strings"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/worker"
)

func isUSBSerial(c PortCandidate) bool {
	name := filepath.Base(c.Port)
	return strings.HasPrefix(name, "ttyUSB") || strings.HasPrefix(name, "ttyACM") ||
		strings.Contains(filepath.Base(c.ByPath), "-usb") || strings.HasPrefix(filepath.Base(c.ByIDPath), "usb-")
}

// ScanUSB matches only live ICCIDs, including interfaces outside the configured
// pool. The daemon supplies the readings for nodes it already has open.
func ScanUSB(ctx context.Context, slots []worker.USBSlot) ([]worker.USBBinding, error) {
	return scanUSB(ctx, slots, nil)
}

func scanUSB(ctx context.Context, slots []worker.USBSlot, rawDeps *Dependencies) ([]worker.USBBinding, error) {
	deps := rawDeps.withDefaults()
	opts := ScanOptions{LiveSIM: true, usbOwned: make(map[worker.NodeIdentity]string)}
	for _, slot := range slots {
		opts.Devices = append(opts.Devices, slot.Device)
		if slot.OwnedNode != nil {
			opts.usbOwned[*slot.OwnedNode] = slot.LiveICCID
		}
	}
	ports, _ := ScanPorts(ctx, opts, deps)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	byID := make(map[string][]ScannedPort)
	for _, port := range ports {
		if id := config.CanonicalICCID(port.ICCID); port.ATResponsive && id != "" {
			byID[id] = append(byID[id], port)
		}
	}
	var checks []bindingCheck
	bindings := make([]worker.USBBinding, len(slots))
	for i, slot := range slots {
		old := slot.Device.Port
		id := config.CanonicalICCID(slot.ExpectedICCID)
		b := &bindings[i]
		*b = worker.USBBinding{ICCID: id, OldPort: old, Port: old}
		matches := byID[id]
		switch {
		case id == "":
			b.Skipped = "原设备缺少 ICCID 关联，请检查 sims.last_port"
		case len(matches) == 0:
			b.Skipped = "未读到匹配的 ICCID"
		default:
			oldNode, err := deps.InspectNode(old)
			port, ok := selectUSBPort(old, oldNode, err == nil, matches)
			if !ok {
				b.Skipped = "匹配到多个 AT 口，无法确定原 USB 接口"
				continue
			}
			// Preserve custom udev names as well as standard serial links.
			if err != nil || oldNode != port.node {
				// Keep the old link format when available, otherwise prefer
				// the other stable link over a transient tty number.
				link, _ := rebindLink(port, old, "keep")
				b.Port = cmp.Or(link, port.ByPath, port.ByIDPath, port.Port)
			}
			opts.Devices[i].Port = b.Port
			checks = append(checks, bindingCheck{port: port.Port, link: b.Port, node: port.node})
		}
	}
	if err := verifyBindings(checks, opts.Devices, deps.InspectNode); err != nil {
		return nil, err
	}
	return bindings, nil
}

func selectUSBPort(old string, oldNode worker.NodeIdentity, exists bool, matches []ScannedPort) (ScannedPort, bool) {
	if len(matches) == 1 {
		return matches[0], true
	}
	original := usbInterface(old)
	var preferred ScannedPort
	count := 0
	for _, p := range matches {
		if exists && oldNode == p.node {
			return p, true
		}
		if original >= 0 && (usbInterface(p.ByPath) == original || usbInterface(p.ByIDPath) == original) {
			preferred = p
			count++
		}
	}
	return preferred, count == 1
}
