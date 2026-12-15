package worker

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
)

func startAlertTest(t *testing.T, online ...bool) (*Manager, []*atomic.Bool, func(int, ...string)) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	st := newMemStore()
	cfg := &config.Config{Service: config.ServiceConfig{StartupCheckTimeout: time.Second}}
	var nodes []*atomic.Bool
	byPort := make(map[string]*atomic.Bool)
	for i, initial := range online {
		port := []string{"ttyA", "ttyB"}[i]
		node := new(atomic.Bool)
		node.Store(initial)
		nodes = append(nodes, node)
		byPort[port] = node
		cfg.Devices = append(cfg.Devices, config.DeviceConfig{
			Port: port, PollInterval: time.Second, HeartbeatInterval: time.Hour,
			ReconnectBackoff: time.Second, MaxReconnectBackoff: time.Second,
		})
	}
	factory := &mockFactory{openFn: func(gammu.OpenOptions) (gammu.Modem, error) {
		return &mockModem{}, nil
	}}
	m := NewManager(cfg, factory, st, nil, WorkerOptions{
		NotifyDeviceEvents: true, DeviceAlertDebounce: 5 * time.Second, DeviceAlertCooldown: time.Minute,
		NodeInspector: func(port string) (NodeIdentity, error) {
			if !byPort[port].Load() {
				return NodeIdentity{}, os.ErrNotExist
			}
			return NodeIdentity{Dev: 1, Ino: 2}, nil
		},
	})
	m.Start(ctx)
	t.Cleanup(func() {
		cancel()
		m.Wait()
	})
	synctest.Wait()
	check := func(seconds int, want ...string) {
		t.Helper()
		time.Sleep(time.Duration(seconds) * time.Second)
		synctest.Wait()
		st.mu.Lock()
		got := st.alerts
		st.alerts = nil
		st.mu.Unlock()
		if len(got) != len(want) {
			t.Fatalf("after %ds: expected %v, got %+v", seconds, want, got)
		}
		for i, text := range want {
			if !strings.Contains(got[i].Content, text) {
				t.Fatalf("expected %s in %s", text, got[i].Content)
			}
		}
	}
	return m, nodes, check
}

func TestDeviceAlertDebounce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, nodes, check := startAlertTest(t, true)
		nodes[0].Store(false)
		check(2)
		if m.Snapshots()[0].State != StateOffline {
			t.Fatal("debounce delayed the live status")
		}
		nodes[0].Store(true)
		check(7) // Brief outage: no disconnect or orphan recovery.
		nodes[0].Store(false)
		check(5) // Detected on the first poll, offline for four seconds.
		check(1, "串口连接已断开")
		nodes[0].Store(true)
		check(2)
		nodes[0].Store(false)
		check(7) // Brief recovery: neither recovery nor duplicate disconnect.
		nodes[0].Store(true)
		check(5)
		check(1, "恢复连接")
		nodes[0].Store(false)
		check(44) // Still within the previous disconnect's cooldown.
		check(1, "串口连接已断开")
	})
}

func TestStartupAlertDebounce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, nodes, check := startAlertTest(t, false, false)
		check(2)
		nodes[0].Store(true)
		check(3, "• ttyB")
		nodes[1].Store(true)
		check(5)
		check(1, "恢复连接")
	})
}
