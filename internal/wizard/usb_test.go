package wizard

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
	"github.com/luuray/gammu_go/internal/worker"
)

func TestUSBRescanLegacyOfflinePool(t *testing.T) {
	const a, b, c = "8986001234567890001", "8986001234567890002", "8986001234567890003"
	cfg := &config.Config{
		Devices:  []config.DeviceConfig{{Port: "ttyUSB0"}, {Port: "ttyUSB1"}, {Port: "ttyUSB2", PhoneID: "main", Connection: "at9600"}},
		SIMs:     []config.SIMProfileConfig{{ID: "main", ICCID: a}, {ID: "secondary", ICCID: b}},
		MySQL:    config.MySQLConfig{DSN: "smsd@/test"},
		Telegram: config.TelegramConfig{Enabled: new(bool)},
	}
	path := filepath.Join(t.TempDir(), "custom.yaml")
	raw, err := config.MarshalCommentedYAML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	file := config.NewBindingFile(path, cfg)
	// The original paths have disappeared. Keep modem opens offline even
	// after discovery to verify that a failed reconnect preserves the match.
	mgr := worker.NewManager(cfg, nil, nil, nil, worker.WorkerOptions{
		NodeInspector: func(string) (worker.NodeIdentity, error) { return worker.NodeIdentity{}, os.ErrNotExist },
		SIMResolver: worker.NewSIMResolver(cfg.SIMs, []store.SIMAliasRecord{
			{SIMKey: "iccid:" + c, Alias: "third", ICCID: c},
		}),
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer mgr.Wait()
	defer cancel()
	mgr.Start(ctx)
	ids := map[string]string{"ttyUSB3": "8986001234567890999", "ttyUSB4": c, "ttyUSB5": a + "F", "ttyUSB6": b}
	deps := &Dependencies{
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{{Port: "ttyUSB3"}, {Port: "ttyUSB4"}, {Port: "ttyUSB5"}, {Port: "ttyUSB6"}}
		},
		InspectNode: func(port string) (worker.NodeIdentity, error) {
			if ids[port] == "" {
				return worker.NodeIdentity{}, os.ErrNotExist
			}
			return worker.NodeIdentity{Ino: uint64(port[len(port)-1])}, nil
		},
		ProbePort: func(_ context.Context, port, _, _, _ string) (gammu.ATPortProbeInfo, error) {
			return gammu.ATPortProbeInfo{ATResponsive: true, ICCID: ids[port]}, nil
		},
	}
	scan := func(ctx context.Context, slots []worker.USBSlot, known map[string]bool) ([]worker.USBBinding, error) {
		return scanUSB(ctx, slots, known, deps)
	}
	for _, want := range [][]string{{"ttyUSB4", "ttyUSB6", "ttyUSB5"}, {"ttyUSB6", "ttyUSB4", "ttyUSB5"}} {
		got, err := mgr.RescanUSB(ctx, scan, file.Save)
		if err != nil {
			t.Fatal(err)
		}
		reloaded, err := config.Load(path)
		if err != nil || reloaded.SIMs[0].LastPort != want[2] || reloaded.SIMs[1].LastPort != want[1] {
			t.Fatalf("incorrect persisted SIMs: %+v, %v", reloaded, err)
		}
		for i, port := range want {
			if got[i].Skipped != "" || got[i].Port != port || mgr.Snapshots()[i].Port != port || reloaded.Devices[i].Port != port {
				t.Fatalf("want %v, got %+v", want, got)
			}
		}
		ids["ttyUSB4"], ids["ttyUSB6"] = ids["ttyUSB6"], ids["ttyUSB4"]
	}
}

func TestLegacyUSBSlotsReserveKnownCardsAndRejectAmbiguity(t *testing.T) {
	const a, b = "8986001234567890001", "8986001234567890002"
	n1, n2 := worker.NodeIdentity{Ino: 1}, worker.NodeIdentity{Ino: 2}
	ports := []ScannedPort{{node: n1, ATResponsive: true, ICCID: a}, {node: n2, ATResponsive: true, ICCID: b}}
	known := map[string]bool{a: true, b: true}
	slots := []worker.USBSlot{
		{Device: config.DeviceConfig{Port: "ttyUSB0"}, LastICCID: a, LiveICCID: a, OwnedNode: &n1},
		{Device: config.DeviceConfig{Port: "ttyUSB1"}, ExpectedICCID: a},
	}
	missing := func(string) (worker.NodeIdentity, error) { return worker.NodeIdentity{}, os.ErrNotExist }
	got := matchUSBSlots(slots, ports, known, missing)
	if got[0].ICCID != b || got[1].ICCID != a {
		t.Fatalf("startup reading stole an explicit association: %+v", got)
	}
	slots[0] = worker.USBSlot{Device: config.DeviceConfig{Port: "ttyUSB0", Connection: "at9600"}}
	slots[1].ExpectedICCID = ""
	got = matchUSBSlots(slots, ports, known, missing)
	if got[0].Skipped == "" || got[1].Skipped == "" {
		t.Fatalf("assigned cards to non-equivalent devices: %+v", got)
	}
	if got := matchUSBSlots(slots[:1], ports, known, missing); got[0].Skipped == "" {
		t.Fatalf("guessed one of two known cards: %+v", got)
	}
	if got := matchUSBSlots(slots[:1], ports, nil, missing); got[0].Skipped == "" {
		t.Fatalf("assigned an unknown SIM to an offline device: %+v", got)
	}
}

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
