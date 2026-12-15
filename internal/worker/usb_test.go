package worker

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
)

func TestRescanUSBHandsOffPortsAndWakesOfflineWorker(t *testing.T) {
	const a, b, c = "8986001234567890001", "8986001234567890002", "8986001234567890003"
	cfg := &config.Config{
		Devices: []config.DeviceConfig{
			{Port: "ttyUSB0", Connection: "at9600"}, {Port: "ttyUSB1"},
			{Port: "ttyUSB2", ReconnectBackoff: time.Hour},
		},
		SIMs: []config.SIMProfileConfig{
			{ICCID: b, LastPort: "ttyUSB1"}, {ICCID: c, LastPort: "ttyUSB2"},
			{ICCID: a, LastPort: "ttyUSB0", Alias: "main"},
		},
	}
	cfg.ApplyDefaults()
	ids := map[string]string{"ttyUSB0": b, "ttyUSB1": a, "ttyUSB3": c}
	original := map[string]*mockModem{}
	factory := &mockFactory{}
	factory.openFn = func(opts gammu.OpenOptions) (gammu.Modem, error) {
		factory.mu.Lock()
		defer factory.mu.Unlock()
		modem := &mockModem{info: gammu.DeviceInfo{ICCID: ids[opts.Port]}}
		if opts.Port != "ttyUSB3" && factory.opened[opts.Port] == 1 {
			original[opts.Port] = modem
		} else {
			for port, old := range original {
				old.mu.Lock()
				if !old.closed {
					t.Errorf("opened %s before closing %s", opts.Port, port)
				}
				old.mu.Unlock()
			}
			if opts.Port == "ttyUSB1" && opts.Connection != "at9600" {
				t.Errorf("lost slot settings: %+v", opts)
			}
		}
		return modem, nil
	}
	mgr := NewManager(cfg, factory, newMemStore(), nil, WorkerOptions{
		NodeInspector: func(path string) (NodeIdentity, error) {
			if ids[path] == "" {
				return NodeIdentity{}, os.ErrNotExist
			}
			return NodeIdentity{Ino: uint64(path[len(path)-1])}, nil
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer mgr.Wait()
	defer cancel()
	mgr.Start(ctx)
	plan := func(_ context.Context, slots []USBSlot, _ map[string]bool) ([]USBBinding, error) {
		if slots[0].LiveICCID != b || slots[0].ExpectedICCID != a || slots[1].LiveICCID != a ||
			slots[1].ExpectedICCID != b || slots[2].ExpectedICCID != c || slots[2].OwnedNode != nil {
			t.Fatalf("wrong scan inputs: %+v", slots)
		}
		return []USBBinding{
			{ICCID: a, OldPort: "ttyUSB0", Port: "ttyUSB1"},
			{ICCID: b, OldPort: "ttyUSB1", Port: "ttyUSB0"},
			{ICCID: c, OldPort: "ttyUSB2", Port: "ttyUSB3"},
		}, nil
	}
	scanCtx, stop := context.WithCancel(ctx)
	_, err := mgr.RescanUSB(scanCtx, func(ctx context.Context, slots []USBSlot, known map[string]bool) ([]USBBinding, error) {
		if _, err := mgr.RescanUSB(ctx, plan, nil); err == nil {
			t.Fatal("concurrent scan accepted")
		}
		stop()
		return plan(ctx, slots, known)
	}, nil)
	if !errors.Is(err, context.Canceled) || mgr.Snapshots()[0].Port != "ttyUSB0" {
		t.Fatalf("cancel changed bindings: %v", err)
	}
	_, err = mgr.RescanUSB(ctx, plan, func(context.Context, []USBBinding) error {
		return os.ErrPermission
	})
	if !errors.Is(err, os.ErrPermission) || mgr.Snapshots()[0].Port != "ttyUSB0" || mgr.Snapshots()[2].Port != "ttyUSB2" {
		t.Fatalf("failed save changed bindings: %v, %+v", err, mgr.Snapshots())
	}
	commitCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	if _, err := mgr.RescanUSB(commitCtx, plan, func(context.Context, []USBBinding) error {
		disconnect() // the client left after the atomic file replacement
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, time.Second, func() bool {
		for _, s := range mgr.Snapshots() {
			if s.State != StateOnline || s.ICCID != ids[s.Port] {
				return false
			}
		}
		return true
	}, "reconnect all three slots")
	snaps := mgr.Snapshots()
	if snaps[0].Port != "ttyUSB1" || snaps[1].Port != "ttyUSB0" || snaps[2].Port != "ttyUSB3" {
		t.Fatalf("unexpected live mapping: %+v", snaps)
	}
	sent, err := mgr.SendSMS(ctx, "main", "10086", "test", "test")
	if err != nil || sent.Port != "ttyUSB1" || sent.SIMICCID != a {
		t.Fatalf("alias routed incorrectly: %+v, %v", sent, err)
	}
}

func TestRescanUSBReadsHotSwapWithoutLastPort(t *testing.T) {
	const old, next = "8986001234567890001", "8986001234567890002"
	cfg := &config.Config{Devices: []config.DeviceConfig{{Port: "ttyUSB0"}}}
	cfg.ApplyDefaults()
	original := &mockModem{info: gammu.DeviceInfo{ICCID: old}}
	factory := &mockFactory{openFn: func(opts gammu.OpenOptions) (gammu.Modem, error) {
		if opts.Port == "ttyUSB0" {
			return original, nil
		}
		return nil, errors.New("new modem not ready")
	}}
	mgr := NewManager(cfg, factory, newMemStore(), nil, WorkerOptions{
		NodeInspector: func(string) (NodeIdentity, error) { return NodeIdentity{Ino: 1}, nil },
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer mgr.Wait()
	defer cancel()
	mgr.Start(ctx)
	waitUntil(t, time.Second, func() bool { return mgr.Snapshots()[0].State == StateOnline }, "first connect")
	original.mu.Lock()
	original.info.ICCID = next
	original.mu.Unlock()
	_, err := mgr.RescanUSB(ctx, func(_ context.Context, slots []USBSlot, _ map[string]bool) ([]USBBinding, error) {
		if slots[0].LastICCID != old || slots[0].LiveICCID != next || mgr.Snapshots()[0].State == StateOnline {
			t.Fatalf("hot swap used stale identity: %+v", slots)
		}
		return []USBBinding{{ICCID: old, OldPort: "ttyUSB0", Port: "ttyUSB4"}}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, time.Second, func() bool { return mgr.Snapshots()[0].State == StateOffline }, "failed reconnect")
	if s := mgr.Snapshots()[0]; s.Port != "ttyUSB4" || s.ICCID != old {
		t.Fatalf("lost moved card identity after failed open: %+v", s)
	}
}
