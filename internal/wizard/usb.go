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
func ScanUSB(ctx context.Context, slots []worker.USBSlot, knownICCIDs map[string]bool) ([]worker.USBBinding, error) {
	return scanUSB(ctx, slots, knownICCIDs, nil)
}

func scanUSB(ctx context.Context, slots []worker.USBSlot, knownICCIDs map[string]bool, rawDeps *Dependencies) ([]worker.USBBinding, error) {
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
	bindings := matchUSBSlots(slots, ports, knownICCIDs, deps.InspectNode)
	var checks []bindingCheck
	for i, slot := range slots {
		old := slot.Device.Port
		b := &bindings[i]
		matches := byID[b.ICCID]
		switch {
		case b.Skipped != "":
			continue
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

// Older configurations describe a pool of ports and a separate list of SIMs.
// Reserve existing associations first, then fill interchangeable empty slots
// with known cards actually seen on USB. Never pair the YAML lists by index.
func matchUSBSlots(slots []worker.USBSlot, ports []ScannedPort, known map[string]bool, inspect worker.NodeInspector) []worker.USBBinding {
	live := make(map[worker.NodeIdentity]string)
	for _, p := range ports {
		if p.ATResponsive {
			live[p.node] = config.CanonicalICCID(p.ICCID)
		}
	}
	bindings := make([]worker.USBBinding, len(slots))
	reserved := make(map[string]bool)
	for i, slot := range slots {
		old := slot.Device.Port
		id := config.CanonicalICCID(slot.ExpectedICCID)
		bindings[i] = worker.USBBinding{ICCID: id, OldPort: old, Port: old}
		if id != "" {
			reserved[id] = true
		}
	}
	// A card may have moved onto a port with no prior association. Its
	// configured owner takes priority over the new port's startup reading.
	var free []int
	for i, slot := range slots {
		b := &bindings[i]
		if b.ICCID != "" {
			continue
		}
		current := config.CanonicalICCID(slot.LiveICCID)
		if slot.OwnedNode == nil {
			if node, err := inspect(b.OldPort); err == nil {
				current = live[node]
			}
		}
		last := config.CanonicalICCID(slot.LastICCID)
		switch {
		case last != "" && !reserved[last]:
			b.ICCID = last
		case current != "" && !reserved[current]:
			b.ICCID = current
		case current == "" && slot.OwnedNode != nil:
			b.Skipped = "在线串口未读到 ICCID"
			continue
		default:
			free = append(free, i)
			continue
		}
		reserved[b.ICCID] = true
	}
	if len(free) == 0 {
		return bindings
	}

	// Keep discovery order deterministic, counting dual AT ports only once.
	var available []string
	for _, p := range ports {
		id := live[p.node]
		if id != "" && known[id] && !reserved[id] {
			available = append(available, id)
			reserved[id] = true
		}
	}
	reason := "未发现可分配的已知 SIM，请检查 sims.iccid 和 USB 连接"
	if len(available) > len(free) {
		reason = "可用 SIM 多于空闲设备，请用 sims.last_port 指定对应关系"
		available = nil
	}
	for _, i := range free[1:] {
		if len(available) > 0 && !equivalentUSBSlots(slots[free[0]].Device, slots[i].Device) {
			reason = "空闲设备参数不同，请用 sims.last_port 指定对应关系"
			available = nil
			break
		}
	}
	for j, i := range free {
		if j < len(available) {
			bindings[i].ICCID = available[j]
		} else {
			bindings[i].Skipped = reason
		}
	}
	return bindings
}

func equivalentUSBSlots(a, b config.DeviceConfig) bool {
	if a.DeleteAfterStoreEnabled() != b.DeleteAfterStoreEnabled() || usbInterface(a.Port) != usbInterface(b.Port) {
		return false
	}
	a.Port, b.Port = "", ""
	a.DeleteAfterStore, b.DeleteAfterStore = nil, nil
	return a == b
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
