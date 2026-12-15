package wizard

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/worker"
)

func TestUSBRescanSwapsOwnedPortsAndFindsMovedInterface(t *testing.T) {
	const (
		a   = "8986001234567890001"
		b   = "8986001234567890002"
		c   = "8986001234567890003"
		old = "/dev/serial/by-id/usb-modem-if02"
		at  = "/dev/serial/by-path/pci-usb-0:4:1.2-port0"
	)
	first, second := worker.NodeIdentity{Ino: 1}, worker.NodeIdentity{Ino: 2}
	nodes := map[string]worker.NodeIdentity{
		"ttyUSB0": first, "ttyUSB1": second, "ttyACM0": {Ino: 3}, "ttyACM1": {Ino: 4}, at: {Ino: 4},
		"ttyAMA0": {Ino: 5}, "ttyUSB7": {Ino: 6},
	}
	slots := []worker.USBSlot{
		{Device: config.DeviceConfig{Port: "ttyUSB0"}, ExpectedICCID: a, OwnedNode: &first, LiveICCID: b},
		{Device: config.DeviceConfig{Port: "ttyUSB1"}, ExpectedICCID: b, OwnedNode: &second, LiveICCID: a + "f"},
		{Device: config.DeviceConfig{Port: old}, ExpectedICCID: c},
		{Device: config.DeviceConfig{Port: "ttyUSB7"}, ExpectedICCID: "8986001234567890004", OwnedNode: &worker.NodeIdentity{Ino: 6}},
	}
	deps := &Dependencies{
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{
				{Port: "ttyUSB0"}, {Port: "ttyUSB1"}, {Port: "ttyAMA0"}, {Port: "ttyUSB7"},
				{Port: "ttyACM0", ByPath: "/dev/serial/by-path/pci-usb-0:4:1.3-port0"},
				{Port: "ttyACM1", ByPath: at},
			}
		},
		InspectNode: func(path string) (worker.NodeIdentity, error) {
			if n, ok := nodes[path]; ok {
				return n, nil
			}
			return worker.NodeIdentity{}, os.ErrNotExist
		},
		ProbePort: func(_ context.Context, port, _, _, _ string) (gammu.ATPortProbeInfo, error) {
			if !strings.HasPrefix(port, "ttyACM") {
				t.Fatalf("opened owned or non-USB TTY: %s", port)
			}
			return gammu.ATPortProbeInfo{ATResponsive: true, ICCID: c}, nil
		},
	}
	got, err := scanUSB(t.Context(), slots, nil, deps)
	if err != nil || got[0].Port != "ttyUSB1" || got[1].Port != "ttyUSB0" || got[2].Port != at ||
		got[3].Skipped == "" || got[3].Port != "ttyUSB7" {
		t.Fatalf("bindings: %+v, %v", got, err)
	}

	// Without a known interface number, the two AT ports are ambiguous.
	slots[2].Device.Port = "ttyUSB8"
	got, err = scanUSB(t.Context(), slots, nil, deps)
	if err != nil || got[2].Skipped == "" || got[2].Port != "ttyUSB8" {
		t.Fatalf("ambiguous binding: %+v, %v", got, err)
	}
	slots[2].Device.Port = old
	nodes[at] = first
	if _, err := scanUSB(t.Context(), slots, nil, deps); err == nil {
		t.Fatal("accepted a symlink pointing to another modem")
	}
}

func TestUSBRescanRejectsPartialSwap(t *testing.T) {
	const id = "8986001234567890001"
	owner := worker.NodeIdentity{Ino: 2}
	slots := []worker.USBSlot{
		{Device: config.DeviceConfig{Port: "ttyUSB0"}, ExpectedICCID: id},
		{Device: config.DeviceConfig{Port: "ttyUSB1"}, OwnedNode: &owner, LiveICCID: id, ExpectedICCID: "8986001234567890002"},
	}
	deps := &Dependencies{
		DiscoverCandidates: func([]string) []PortCandidate { return []PortCandidate{{Port: "ttyUSB1"}} },
		InspectNode: func(path string) (worker.NodeIdentity, error) {
			if path == "ttyUSB1" {
				return owner, nil
			}
			return worker.NodeIdentity{}, os.ErrNotExist
		},
	}
	if _, err := scanUSB(t.Context(), slots, nil, deps); err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Fatalf("two workers allowed on one TTY: %v", err)
	}
}
