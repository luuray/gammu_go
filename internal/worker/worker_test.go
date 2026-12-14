package worker

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
)

type memStore struct {
	mu           sync.Mutex
	savedSMS     []store.IncomingSMSRecord
	sentSMS      []store.SentSMSRecord
	alerts       []store.DeviceAlertRecord
	simAliases   map[string]store.SIMAliasRecord
	onlineCalls  map[string]int
	offlineCalls map[string]int
	failNextSave atomic.Bool
	receipts     map[string]map[store.PartKey]bool
}

func newMemStore() *memStore {
	return &memStore{
		simAliases:   make(map[string]store.SIMAliasRecord),
		onlineCalls:  make(map[string]int),
		offlineCalls: make(map[string]int),
		receipts:     make(map[string]map[store.PartKey]bool),
	}
}

func (m *memStore) UpsertSIMAlias(_ context.Context, rec store.SIMAliasRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, existing := range m.simAliases {
		if strings.EqualFold(existing.Alias, rec.Alias) && k != rec.SIMKey {
			delete(m.simAliases, k)
		}
	}
	m.simAliases[rec.SIMKey] = rec
	return nil
}

func (m *memStore) ListSIMAliases(_ context.Context) ([]store.SIMAliasRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.SIMAliasRecord, 0, len(m.simAliases))
	for _, r := range m.simAliases {
		out = append(out, r)
	}
	return out, nil
}

func (m *memStore) SaveIncomingSMS(_ context.Context, rec store.IncomingSMSRecord) (int64, int64, error) {
	if m.failNextSave.CompareAndSwap(true, false) {
		return 0, 0, errors.New("simulated mysql timeout")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.receipts[rec.SIMKey] == nil {
		m.receipts[rec.SIMKey] = make(map[store.PartKey]bool)
	}
	for _, key := range rec.PartKeys {
		m.receipts[rec.SIMKey][key] = true
	}
	m.savedSMS = append(m.savedSMS, rec)
	id := int64(len(m.savedSMS))
	return id, id * 10, nil
}

func (m *memStore) ListSMSReceipts(_ context.Context, source string) (map[store.PartKey]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	copy := make(map[store.PartKey]bool)
	for k := range m.receipts[source] {
		copy[k] = true
	}
	return copy, nil
}

func (m *memStore) ForgetSMSReceipts(_ context.Context, source string, keys []store.PartKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.receipts[source], k)
	}
	return nil
}

func (m *memStore) RecordSentSMS(_ context.Context, rec store.SentSMSRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentSMS = append(m.sentSMS, rec)
	return nil
}

func (m *memStore) GetQueueStats(context.Context) (store.QueueStats, error) {
	return store.QueueStats{}, nil
}
func (m *memStore) DBHealth() store.DBHealthSnapshot {
	return store.DBHealthSnapshot{Online: true, Migrated: true}
}

func (m *memStore) UpsertPhoneOnline(_ context.Context, st store.PhoneStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onlineCalls[st.PhoneID]++
	return nil
}

func (m *memStore) MarkPhoneOffline(_ context.Context, phoneID, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offlineCalls[phoneID]++
	return nil
}

func (m *memStore) EnqueueDeviceAlert(_ context.Context, alert store.DeviceAlertRecord) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.alerts = append(m.alerts, alert)
	return int64(len(m.alerts)), nil
}

func (m *memStore) Close() error { return nil }

type mockModem struct {
	mu          sync.Mutex
	info        gammu.DeviceInfo
	groups      []gammu.LinkedSMSGroup
	pollErr     error
	sendErr     error
	sentCalls   []string
	deletedLocs []int
	closed      bool
}

func (m *mockModem) SendSMS(recipient, text string, _ time.Duration) (gammu.SendSMSResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sendErr != nil {
		return gammu.SendSMSResult{}, m.sendErr
	}
	m.sentCalls = append(m.sentCalls, recipient+":"+text)
	parts := 1
	if len([]rune(text)) > 70 {
		parts = 2
	}
	return gammu.SendSMSResult{PartsCount: parts, MessageRef: 77}, nil
}

func (m *mockModem) ReadDeviceInfo() (gammu.DeviceInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.info, nil
}

func (m *mockModem) ReadSIMIdentity(context.Context) (gammu.SIMIdentity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return gammu.SIMIdentity{ICCID: m.info.ICCID, PhoneNumber: m.info.PhoneNumber}, nil
}

func (m *mockModem) ReadFullSIMIdentity(ctx context.Context) (gammu.SIMIdentity, error) {
	return m.ReadSIMIdentity(ctx)
}

func TestProbeSIMReadsHardwareAndDisconnectsOnSwap(t *testing.T) {
	node := NodeIdentity{Dev: 1, Ino: 2}
	w := NewDeviceWorker(config.DeviceConfig{Port: "tty1", PollInterval: time.Hour, HeartbeatInterval: time.Hour},
		nil, newMemStore(), nil, WorkerOptions{NodeInspector: func(string) (NodeIdentity, error) { return node, nil }})
	w.connectedNode = node
	w.modem = &mockModem{info: gammu.DeviceInfo{ICCID: "89860000000000000002"}}
	w.status.State = StateOnline
	w.status.ICCID = "89860000000000000001"
	w.lastInfo.ICCID = w.status.ICCID
	mgr := &Manager{workers: []*DeviceWorker{w}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.runConnectedLoop(ctx)
	}()
	live, err := mgr.ProbeSIM(ctx, "tty1")
	if err != nil || live.ICCID != "89860000000000000002" {
		t.Fatalf("expected new SIM, got %+v: %v", live, err)
	}
	<-done
	if w.Snapshot().State != StateOffline || w.modem != nil {
		t.Fatal("worker continued to poll under the old identity")
	}
}

func TestSendChecksCancellationAndLiveSIM(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
		live   string
	}{
		{"canceled while queued", true, "89860000000000000001"},
		{"hot swap without disconnect", false, "89860000000000000002"},
		{"unreadable SIM", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newMemStore()
			w := NewDeviceWorker(config.DeviceConfig{Port: "mock"}, nil, st, nil, WorkerOptions{})
			m := &mockModem{info: gammu.DeviceInfo{ICCID: tc.live}}
			w.modem = m
			w.lastInfo = gammu.DeviceInfo{ICCID: "89860000000000000001"}
			w.status.State = StateOnline
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			res := make(chan error, 1)
			go func() {
				_, err := w.SendSMS(ctx, SendSMSRequest{ExpectedICCID: w.lastInfo.ICCID, Recipient: "123", Text: "test"})
				res <- err
			}()
			job := <-w.sendCh
			if tc.cancel {
				cancel()
				if err := <-res; !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			}
			w.executeSendJob(t.Context(), job)
			if !tc.cancel && <-res == nil {
				t.Fatal("unverified SIM accepted")
			}
			if len(m.sentCalls) != 0 || len(st.sentSMS) != 0 {
				t.Fatal("unexpected physical submission or archive")
			}
		})
	}
}

func (m *mockModem) PollSMSGroups() ([]gammu.LinkedSMSGroup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pollErr != nil {
		return nil, m.pollErr
	}
	out := make([]gammu.LinkedSMSGroup, len(m.groups))
	copy(out, m.groups)
	return out, nil
}

func (m *mockModem) DeleteSMSLocation(loc int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletedLocs = append(m.deletedLocs, loc)
	var remaining []gammu.LinkedSMSGroup
	for _, g := range m.groups {
		var parts []gammu.RawSMSPart
		for _, p := range g.Parts {
			if p.Location != loc {
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			g.Parts = parts
			remaining = append(remaining, g)
		}
	}
	m.groups = remaining
	return nil
}

func (m *mockModem) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func TestRetainedPartsSurviveRestartAndSlotReuse(t *testing.T) {
	ctx := t.Context()
	st := newMemStore()
	keep := false
	cfg := config.DeviceConfig{Port: "mock", DeleteAfterStore: &keep, MultipartTimeout: time.Second}
	now := time.Now()
	modem := &mockModem{groups: []gammu.LinkedSMSGroup{{Parts: []gammu.RawSMSPart{
		{Location: 1, HasUDH: true, PartNumber: 1, AllParts: 2, Text: "A"},
		{Location: 2, HasUDH: true, PartNumber: 2, AllParts: 2, Text: "B"},
	}}}}
	newWorker := func() *DeviceWorker {
		w := NewDeviceWorker(cfg, nil, st, nil, WorkerOptions{
			NowFunc: func() time.Time { return now }, EnqueueSMSPush: true,
		})
		w.modem = modem
		w.receiptSource = "iccid:89860000000000000001"
		return w
	}
	w := newWorker()
	w.pollOnce(ctx)
	w.pollOnce(ctx)
	if len(st.savedSMS) != 1 || st.savedSMS[0].FullText != "AB" || len(modem.deletedLocs) != 0 {
		t.Fatalf("retained message: %+v", st.savedSMS)
	}
	// A restart after a partial delete leaves just one committed slot.
	modem.DeleteSMSLocation(1)
	w = newWorker()
	w.pollOnce(ctx)
	now = now.Add(2 * time.Second)
	w.pollOnce(ctx)
	if len(st.savedSMS) != 1 || w.assembler.PendingCount() != 0 {
		t.Fatal("replayed a fragment after restart")
	}
	modem.groups[0].Parts = []gammu.RawSMSPart{{Location: 2, Text: "new"}}
	w.pollOnce(ctx)
	if len(st.savedSMS) != 2 || st.savedSMS[1].FullText != "new" {
		t.Fatalf("lost SMS in reused slot: %+v", st.savedSMS)
	}
	keep = true // enable deletion of the previously retained message
	w.pollOnce(ctx)
	if len(st.savedSMS) != 2 || len(modem.groups) != 0 || len(st.receipts[w.receiptSource]) != 0 {
		t.Fatal("cleanup replayed SMS or failed to release receipts")
	}
}

type mockFactory struct {
	mu      sync.Mutex
	openFn  func(opts gammu.OpenOptions) (gammu.Modem, error)
	opened  map[string]int
	created []*mockModem
}

func (f *mockFactory) Open(opts gammu.OpenOptions) (gammu.Modem, error) {
	f.mu.Lock()
	if f.opened == nil {
		f.opened = make(map[string]int)
	}
	f.opened[opts.Port]++
	fn := f.openFn
	f.mu.Unlock()
	m, err := fn(opts)
	if err == nil {
		if mm, ok := m.(*mockModem); ok {
			f.mu.Lock()
			f.created = append(f.created, mm)
			f.mu.Unlock()
		}
	}
	return m, err
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for condition: %s", msg)
}

// TestStartupPartialTTYFailureAndLaterRecovery verifies:
// 1. When 1 of 2 TTYs is missing at startup, the daemon still starts cleanly and the healthy TTY receives SMS.
// 2. Manager emits a startup degraded alert for the missing TTY.
// 3. When the missing TTY appears later, its worker auto-connects, sends a recovery alert, and drains offline SMS.
func TestStartupPartialTTYFailureAndLaterRecovery(t *testing.T) {
	st := newMemStore()

	var nodeMu sync.Mutex
	nodes := map[string]NodeIdentity{
		"/dev/ttyUSB0": {Dev: 1, Ino: 100},
		// /dev/ttyUSB2 intentionally missing at startup!
	}

	inspector := func(path string) (NodeIdentity, error) {
		nodeMu.Lock()
		defer nodeMu.Unlock()
		n, ok := nodes[path]
		if !ok {
			return NodeIdentity{}, os.ErrNotExist
		}
		return n, nil
	}

	modem0 := &mockModem{
		info: gammu.DeviceInfo{IMEI: "IMEI-0", Signal: 90, NetName: "CMCC"},
		groups: []gammu.LinkedSMSGroup{
			{
				DecodedText: "健康端口短信",
				Parts:       []gammu.RawSMSPart{{Location: 1, SenderNumber: "10086", Text: "健康端口短信"}},
			},
		},
	}
	modem2 := &mockModem{
		info: gammu.DeviceInfo{IMEI: "IMEI-2", Signal: 80, NetName: "CUCC"},
		groups: []gammu.LinkedSMSGroup{
			{
				DecodedText: "离线期间到达的短信",
				Parts:       []gammu.RawSMSPart{{Location: 5, SenderNumber: "10010", Text: "离线期间到达的短信"}},
			},
		},
	}

	factory := &mockFactory{
		openFn: func(opts gammu.OpenOptions) (gammu.Modem, error) {
			if opts.Port == "/dev/ttyUSB0" {
				return modem0, nil
			}
			return modem2, nil
		},
	}

	cfg := &config.Config{
		Service: config.ServiceConfig{StartupCheckTimeout: 200 * time.Millisecond},
		Devices: []config.DeviceConfig{
			{
				PhoneID:              "sim1",
				Label:                "主卡",
				Port:                 "/dev/ttyUSB0",
				Connection:           "at115200",
				PollInterval:         25 * time.Millisecond,
				HeartbeatInterval:    200 * time.Millisecond,
				ReconnectBackoff:     25 * time.Millisecond,
				MaxReconnectBackoff:  50 * time.Millisecond,
				MaxConsecutiveErrors: 3,
				MultipartTimeout:     time.Second,
			},
			{
				PhoneID:              "sim2",
				Label:                "副卡",
				Port:                 "/dev/ttyUSB2",
				Connection:           "at115200",
				PollInterval:         25 * time.Millisecond,
				HeartbeatInterval:    200 * time.Millisecond,
				ReconnectBackoff:     25 * time.Millisecond,
				MaxReconnectBackoff:  50 * time.Millisecond,
				MaxConsecutiveErrors: 3,
				MultipartTimeout:     time.Second,
			},
		},
	}

	mgr := NewManager(cfg, factory, st, nil, WorkerOptions{
		EnqueueSMSPush:      true,
		NotifyDeviceEvents:  true,
		DeviceAlertCooldown: 10 * time.Millisecond,
		NodeInspector:       inspector,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)

	// 1. Healthy sim1 receives its SMS immediately AND startup degraded alert is emitted for sim2.
	waitUntil(t, 2*time.Second, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.savedSMS) == 1 && len(st.alerts) >= 1
	}, "sim1 SMS saved and startup degraded alert enqueued")

	st.mu.Lock()
	if st.savedSMS[0].FullText != "健康端口短信" || st.savedSMS[0].DevicePort != "/dev/ttyUSB0" {
		t.Fatalf("unexpected sim1 SMS: %+v", st.savedSMS[0])
	}
	if !strings.Contains(st.alerts[0].Content, "未能成功监听") || !strings.Contains(st.alerts[0].Content, "/dev/ttyUSB2") {
		t.Fatalf("unexpected startup degraded alert content: %s", st.alerts[0].Content)
	}
	st.mu.Unlock()

	// 2. Plug in /dev/ttyUSB2 later -> sim2 auto-connects, sends recovery alert, and drains offline SMS!
	nodeMu.Lock()
	nodes["/dev/ttyUSB2"] = NodeIdentity{Dev: 1, Ino: 200}
	nodeMu.Unlock()

	waitUntil(t, 2*time.Second, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.savedSMS) == 2 && len(st.alerts) >= 2
	}, "sim2 recovered and drained offline SMS")

	cancel()
	mgr.Wait()

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.savedSMS[1].FullText != "离线期间到达的短信" || st.savedSMS[1].DevicePort != "/dev/ttyUSB2" {
		t.Fatalf("unexpected recovered sim2 SMS: %+v", st.savedSMS[1])
	}
	foundRecovery := false
	for _, a := range st.alerts {
		if a.DevicePort == "/dev/ttyUSB2" && strings.Contains(a.Content, "恢复连接") {
			foundRecovery = true
		}
	}
	if !foundRecovery {
		t.Fatalf("expected recovery alert for /dev/ttyUSB2, got alerts=%+v", st.alerts)
	}
}

// TestRuntimeDisconnectByInodeChangeAndAutoReconnect verifies that when a USB TTY
// drops and re-enumerates with a new (Dev, Ino), the worker detects it immediately,
// closes the stale modem handle, marks phones offline, reconnects, and resumes polling.
func TestRuntimeDisconnectByInodeChangeAndAutoReconnect(t *testing.T) {
	st := newMemStore()

	var nodeMu sync.Mutex
	curNode := NodeIdentity{Dev: 1, Ino: 500}
	nodePresent := true

	inspector := func(path string) (NodeIdentity, error) {
		nodeMu.Lock()
		defer nodeMu.Unlock()
		if !nodePresent {
			return NodeIdentity{}, os.ErrNotExist
		}
		return curNode, nil
	}

	var openCount atomic.Int32
	modemFirst := &mockModem{info: gammu.DeviceInfo{IMEI: "IMEI-HOTPLUG", Signal: 85}}
	modemSecond := &mockModem{
		info: gammu.DeviceInfo{IMEI: "IMEI-HOTPLUG", Signal: 92},
		groups: []gammu.LinkedSMSGroup{
			{
				DecodedText: "重连后的新短信",
				Parts:       []gammu.RawSMSPart{{Location: 7, SenderNumber: "95555", Text: "重连后的新短信"}},
			},
		},
	}

	factory := &mockFactory{
		openFn: func(opts gammu.OpenOptions) (gammu.Modem, error) {
			if openCount.Add(1) == 1 {
				return modemFirst, nil
			}
			return modemSecond, nil
		},
	}

	devCfg := config.DeviceConfig{
		PhoneID:              "sim_hotplug",
		Label:                "热插拔测试卡",
		Port:                 "/dev/serial/by-id/usb-test-modem",
		Connection:           "at115200",
		PollInterval:         20 * time.Millisecond,
		HeartbeatInterval:    100 * time.Millisecond,
		ReconnectBackoff:     20 * time.Millisecond,
		MaxReconnectBackoff:  50 * time.Millisecond,
		MaxConsecutiveErrors: 2,
		MultipartTimeout:     time.Second,
	}

	w := NewDeviceWorker(devCfg, factory, st, nil, WorkerOptions{
		EnqueueSMSPush:      true,
		NotifyDeviceEvents:  true,
		DeviceAlertCooldown: 10 * time.Millisecond,
		NodeInspector:       inspector,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()

	// Wait until initially online.
	waitUntil(t, 2*time.Second, func() bool {
		return w.Snapshot().State == StateOnline
	}, "worker initially online")

	// Simulate USB momentary drop & re-enumeration (new Ino 501).
	nodeMu.Lock()
	curNode = NodeIdentity{Dev: 1, Ino: 501}
	nodeMu.Unlock()

	// Worker must close modemFirst, mark phone offline, open modemSecond, and ingest new SMS.
	waitUntil(t, 2*time.Second, func() bool {
		modemFirst.mu.Lock()
		firstClosed := modemFirst.closed
		modemFirst.mu.Unlock()

		st.mu.Lock()
		saved := len(st.savedSMS)
		offlineCount := st.offlineCalls["IMEI-HOTPLUG"] + st.offlineCalls["sim_hotplug"]
		st.mu.Unlock()

		return firstClosed && offlineCount >= 1 && saved == 1
	}, "stale handle closed, offline recorded, reconnected and received SMS")

	cancel()
	<-done

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.savedSMS[0].FullText != "重连后的新短信" {
		t.Fatalf("unexpected SMS after reconnect: %+v", st.savedSMS[0])
	}
	var sawDisconnect, sawRecover bool
	for _, a := range st.alerts {
		if strings.Contains(a.Content, "串口连接已断开") {
			sawDisconnect = true
		}
		if strings.Contains(a.Content, "恢复连接") {
			sawRecover = true
		}
	}
	if !sawDisconnect || !sawRecover {
		t.Fatalf("expected both disconnect and recovery alerts, got %+v", st.alerts)
	}
}

// TestDBFailurePreventsSIMDeletionAndConsecutiveErrorReconnect verifies:
// 1. If MySQL SaveIncomingSMS fails, the SMS slot is NOT deleted from SIM and succeeds on the next poll.
// 2. Consecutive transient AT errors reach MaxConsecutiveErrors and trigger full modem close & reconnect.
func TestDBFailurePreventsSIMDeletionAndConsecutiveErrorReconnect(t *testing.T) {
	st := newMemStore()
	st.failNextSave.Store(true)

	modem1 := &mockModem{
		info: gammu.DeviceInfo{IMEI: "IMEI-RETRY"},
		groups: []gammu.LinkedSMSGroup{
			{
				DecodedText: "不能丢失的验证码",
				Parts:       []gammu.RawSMSPart{{Location: 3, SenderNumber: "10086", Text: "不能丢失的验证码"}},
			},
		},
	}
	modem2 := &mockModem{info: gammu.DeviceInfo{IMEI: "IMEI-RETRY"}}

	var opens atomic.Int32
	factory := &mockFactory{
		openFn: func(opts gammu.OpenOptions) (gammu.Modem, error) {
			if opens.Add(1) == 1 {
				return modem1, nil
			}
			return modem2, nil
		},
	}

	devCfg := config.DeviceConfig{
		PhoneID:              "sim_safe",
		Label:                "安全测试",
		Port:                 "/dev/ttyUSB9",
		Connection:           "at115200",
		PollInterval:         20 * time.Millisecond,
		HeartbeatInterval:    200 * time.Millisecond,
		ReconnectBackoff:     20 * time.Millisecond,
		MaxReconnectBackoff:  50 * time.Millisecond,
		MaxConsecutiveErrors: 2,
		MultipartTimeout:     time.Second,
	}

	w := NewDeviceWorker(devCfg, factory, st, nil, WorkerOptions{
		EnqueueSMSPush:     true,
		NotifyDeviceEvents: false,
		NodeInspector: func(string) (NodeIdentity, error) {
			return NodeIdentity{Dev: 1, Ino: 999}, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()

	// First save fails -> slot 3 stays on SIM -> second poll saves & deletes slot 3.
	waitUntil(t, 2*time.Second, func() bool {
		st.mu.Lock()
		saved := len(st.savedSMS)
		st.mu.Unlock()
		modem1.mu.Lock()
		deleted := len(modem1.deletedLocs)
		modem1.mu.Unlock()
		return saved == 1 && deleted == 1
	}, "SMS retried after DB error and deleted only after commit")

	// Now inject transient AT timeout errors -> after 2 consecutive errors worker must close modem1 & open modem2.
	modem1.mu.Lock()
	modem1.pollErr = &gammu.ModemError{Op: "poll_sms", Message: "AT timeout", Category: gammu.ErrCategoryTransient}
	modem1.mu.Unlock()

	waitUntil(t, 2*time.Second, func() bool {
		return opens.Load() >= 2 && w.Snapshot().State == StateOnline
	}, "consecutive transient errors triggered modem reconnect")

	cancel()
	<-done
}

// TestManagerSendSMSOnlineOfflineUnknownAndDisconnect verifies:
// 1. Sending SMS via a specified online phone_id succeeds, records into sentitems, and returns parts/MR.
// 2. Unknown phone_id and offline phone_id fail fast with descriptive errors.
// 3. A disconnect error during SendSMS immediately closes the stale handle and triggers auto-reconnect.
func TestManagerSendSMSOnlineOfflineUnknownAndDisconnect(t *testing.T) {
	st := newMemStore()

	var nodeMu sync.Mutex
	nodes := map[string]NodeIdentity{
		"/dev/ttyUSB0": {Dev: 1, Ino: 100},
		// /dev/ttyUSB2 offline
	}
	inspector := func(path string) (NodeIdentity, error) {
		nodeMu.Lock()
		defer nodeMu.Unlock()
		n, ok := nodes[path]
		if !ok {
			return NodeIdentity{}, os.ErrNotExist
		}
		return n, nil
	}

	var openCount atomic.Int32
	modem1 := &mockModem{info: gammu.DeviceInfo{IMEI: "IMEI-SEND-1", Signal: 88, NetName: "CMCC"}}
	modem2 := &mockModem{info: gammu.DeviceInfo{IMEI: "IMEI-SEND-1", Signal: 91, NetName: "CMCC"}}

	factory := &mockFactory{
		openFn: func(opts gammu.OpenOptions) (gammu.Modem, error) {
			if openCount.Add(1) == 1 {
				return modem1, nil
			}
			return modem2, nil
		},
	}

	cfg := &config.Config{
		Service: config.ServiceConfig{StartupCheckTimeout: 100 * time.Millisecond},
		Devices: []config.DeviceConfig{
			{
				PhoneID:              "sim1",
				Label:                "主卡",
				Port:                 "/dev/ttyUSB0",
				Connection:           "at115200",
				PollInterval:         25 * time.Millisecond,
				HeartbeatInterval:    200 * time.Millisecond,
				ReconnectBackoff:     20 * time.Millisecond,
				MaxReconnectBackoff:  50 * time.Millisecond,
				MaxConsecutiveErrors: 2,
				MultipartTimeout:     time.Second,
				SendTimeout:          5 * time.Second,
			},
			{
				PhoneID:              "sim2",
				Label:                "副卡",
				Port:                 "/dev/ttyUSB2",
				Connection:           "at115200",
				PollInterval:         25 * time.Millisecond,
				HeartbeatInterval:    200 * time.Millisecond,
				ReconnectBackoff:     20 * time.Millisecond,
				MaxReconnectBackoff:  50 * time.Millisecond,
				MaxConsecutiveErrors: 2,
				MultipartTimeout:     time.Second,
				SendTimeout:          5 * time.Second,
			},
		},
	}

	mgr := NewManager(cfg, factory, st, nil, WorkerOptions{
		EnqueueSMSPush:     true,
		NotifyDeviceEvents: false,
		NodeInspector:      inspector,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)

	waitUntil(t, 2*time.Second, func() bool {
		snaps := mgr.Snapshots()
		return len(snaps) == 2 && snaps[0].State == StateOnline && snaps[1].State == StateOffline
	}, "sim1 online and sim2 offline")

	// 1. Send SMS through online sim1 (by SlotID)
	outcome, err := mgr.SendSMS(ctx, "sim1", "+8613800138000", "你好，测试发送", "telegram:chat=1")
	if err != nil {
		t.Fatalf("Manager.SendSMS(sim1) failed: %v", err)
	}
	if outcome.PartsCount != 1 || outcome.MessageRef != 77 || outcome.Port != "/dev/ttyUSB0" {
		t.Fatalf("unexpected SendSMS outcome: %+v", outcome)
	}
	st.mu.Lock()
	if len(st.sentSMS) != 1 || !st.sentSMS[0].Success || st.sentSMS[0].DestinationNumber != "+8613800138000" {
		t.Fatalf("expected sentSMS archived, got %+v", st.sentSMS)
	}
	st.mu.Unlock()

	// 2. Send SMS through unknown device -> error lists currently online targets
	if _, err := mgr.SendSMS(ctx, "sim99", "10086", "hi", "tg"); err == nil || !strings.Contains(err.Error(), "/dev/ttyUSB0") {
		t.Fatalf("expected unknown device error listing online target, got %v", err)
	}

	// 3. Send SMS through offline sim2 -> fast error
	if _, err := mgr.SendSMS(ctx, "sim2", "10086", "hi", "tg"); err == nil || !strings.Contains(err.Error(), "当前不在线") {
		t.Fatalf("expected offline device error, got %v", err)
	}

	// 4. Inject disconnect error during SendSMS on sim1 -> triggers disconnect & reconnect to modem2
	modem1.mu.Lock()
	modem1.sendErr = &gammu.ModemError{Op: "send_sms", Message: "device write error", Category: gammu.ErrCategoryDisconnect}
	modem1.mu.Unlock()

	if _, err := mgr.SendSMS(ctx, "sim1", "10086", "trigger disconnect", "tg"); err == nil {
		t.Fatalf("expected error on simulated disconnect during SendSMS")
	}

	waitUntil(t, 2*time.Second, func() bool {
		return openCount.Load() >= 2 && mgr.Snapshots()[0].State == StateOnline
	}, "sim1 reconnected after disconnect error during SendSMS")

	cancel()
	mgr.Wait()
}

// TestSIMIdentityCaptureAndReconnectRefresh verifies that ICCID and PhoneNumber queried on
// TTY connect are stored in DeviceStatusSnapshot, attached to incoming SMS DeviceLabel,
// and refreshed if the TTY reconnects with a different SIM card.
func TestSIMIdentityCaptureAndReconnectRefresh(t *testing.T) {
	st := newMemStore()

	var nodeMu sync.Mutex
	curNode := NodeIdentity{Dev: 1, Ino: 700}
	inspector := func(string) (NodeIdentity, error) {
		nodeMu.Lock()
		defer nodeMu.Unlock()
		return curNode, nil
	}

	modemFirst := &mockModem{
		info: gammu.DeviceInfo{
			IMEI:        "IMEI-SIM",
			ICCID:       "89860011112222333344",
			PhoneNumber: "+8613800138000",
			Signal:      82,
			NetName:     "CMCC",
		},
		groups: []gammu.LinkedSMSGroup{
			{
				DecodedText: "带本机号标识的短信",
				Parts:       []gammu.RawSMSPart{{Location: 1, SenderNumber: "10086", Text: "带本机号标识的短信"}},
			},
		},
	}
	modemSecond := &mockModem{
		info: gammu.DeviceInfo{
			IMEI:        "IMEI-SIM",
			ICCID:       "89860499998888777766",
			PhoneNumber: "", // Simulates IoT SIM without MSISDN programmed
			Signal:      90,
			NetName:     "CMCC",
		},
		groups: []gammu.LinkedSMSGroup{
			{
				DecodedText: "仅带ICCID标识的短信",
				Parts:       []gammu.RawSMSPart{{Location: 2, SenderNumber: "10086", Text: "仅带ICCID标识的短信"}},
			},
		},
	}

	var opens atomic.Int32
	factory := &mockFactory{
		openFn: func(opts gammu.OpenOptions) (gammu.Modem, error) {
			if opens.Add(1) == 1 {
				return modemFirst, nil
			}
			return modemSecond, nil
		},
	}

	devCfg := config.DeviceConfig{
		PhoneID:              "sim_id_test",
		Label:                "测试卡槽",
		Port:                 "/dev/ttyUSB5",
		Connection:           "at115200",
		PollInterval:         20 * time.Millisecond,
		HeartbeatInterval:    200 * time.Millisecond,
		ReconnectBackoff:     20 * time.Millisecond,
		MaxReconnectBackoff:  50 * time.Millisecond,
		MaxConsecutiveErrors: 2,
		MultipartTimeout:     time.Second,
	}

	w := NewDeviceWorker(devCfg, factory, st, nil, WorkerOptions{
		EnqueueSMSPush:      true,
		NotifyDeviceEvents:  true,
		DeviceAlertCooldown: 5 * time.Millisecond,
		NodeInspector:       inspector,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()

	waitUntil(t, 2*time.Second, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.savedSMS) == 1
	}, "first SIM SMS received")

	snap1 := w.Snapshot()
	if snap1.ICCID != "89860011112222333344" || snap1.PhoneNumber != "+8613800138000" || snap1.PhoneID != "+8613800138000" {
		t.Fatalf("unexpected first SIM snapshot: %+v", snap1)
	}
	st.mu.Lock()
	if st.savedSMS[0].SIMNumber != "+8613800138000" || st.savedSMS[0].SIMICCID != "89860011112222333344" || st.savedSMS[0].PhoneID != "+8613800138000" {
		t.Fatalf("expected SIMNumber/SIMICCID/PhoneID captured, got %+v", st.savedSMS[0])
	}
	st.mu.Unlock()

	// Trigger USB re-enumeration -> worker reconnects and picks up the swapped SIM's ICCID.
	nodeMu.Lock()
	curNode = NodeIdentity{Dev: 1, Ino: 701}
	nodeMu.Unlock()

	waitUntil(t, 2*time.Second, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.savedSMS) == 2
	}, "second SIM SMS received after reconnect")

	snap2 := w.Snapshot()
	if snap2.ICCID != "89860499998888777766" || snap2.PhoneNumber != "" || snap2.PhoneID != "89860499998888777766" {
		t.Fatalf("expected refreshed SIM snapshot after reconnect, got %+v", snap2)
	}
	st.mu.Lock()
	if st.savedSMS[1].SIMICCID != "89860499998888777766" || st.savedSMS[1].SIMNumber != "" || st.savedSMS[1].PhoneID != "89860499998888777766" {
		t.Fatalf("expected ICCID fallback PhoneID on IoT SIM, got %+v", st.savedSMS[1])
	}
	st.mu.Unlock()

	cancel()
	<-done
}

// TestTTYOrderSwapDynamicSIMRoutingAndStorage verifies end-to-end that when USB TTY port order
// swaps (/dev/ttyUSB0 <-> /dev/ttyUSB2):
//  1. Incoming SMS always persist with the SIM's stable EffectiveID (inbox.RecipientID), SIMICCID, and SIMNumber.
//  2. Outbound Manager.SendSMS by alias ("yd"), supplemented phone number ("18600186000"), or ICCID tail
//     dynamically routes to whichever TTY currently hosts that SIM card.
//  3. Runtime BindSIMAlias persists to store and immediately enables `/send <new_alias> ...`.
//  4. Ambiguous tail suffixes matching >=2 online SIMs are rejected safely.
func TestTTYOrderSwapDynamicSIMRoutingAndStorage(t *testing.T) {
	st := newMemStore()

	var nodeMu sync.Mutex
	nodes := map[string]NodeIdentity{
		"/dev/ttyUSB0": {Dev: 1, Ino: 1000},
		"/dev/ttyUSB2": {Dev: 1, Ino: 2000},
	}
	swapped := false

	inspector := func(port string) (NodeIdentity, error) {
		nodeMu.Lock()
		defer nodeMu.Unlock()
		return nodes[port], nil
	}

	simAInfo := gammu.DeviceInfo{
		IMEI:        "IMEI-A",
		ICCID:       "89860011112222339999", // 20-char ICCID ending in 9999
		PhoneNumber: "+8613800138000",
		Signal:      90,
		NetName:     "CMCC",
	}
	simBInfo := gammu.DeviceInfo{
		IMEI:        "IMEI-B",
		ICCID:       "89860155556666779999", // Also ends in 9999 to test ambiguity rejection!
		PhoneNumber: "",                     // Empty on SIM -> supplemented from sims[] config (+8618600186000)
		Signal:      85,
		NetName:     "CUCC",
	}

	modemA1 := &mockModem{
		info: simAInfo,
		groups: []gammu.LinkedSMSGroup{
			{DecodedText: "换口前主卡短信", Parts: []gammu.RawSMSPart{{Location: 1, SenderNumber: "10086", Text: "换口前主卡短信"}}},
		},
	}
	modemB1 := &mockModem{info: simBInfo}

	modemA2 := &mockModem{
		info: simAInfo,
		groups: []gammu.LinkedSMSGroup{
			{DecodedText: "换口后主卡短信", Parts: []gammu.RawSMSPart{{Location: 2, SenderNumber: "10086", Text: "换口后主卡短信"}}},
		},
	}
	modemB2 := &mockModem{info: simBInfo}

	factory := &mockFactory{
		openFn: func(opts gammu.OpenOptions) (gammu.Modem, error) {
			nodeMu.Lock()
			isSwapped := swapped
			nodeMu.Unlock()
			if !isSwapped {
				if opts.Port == "/dev/ttyUSB0" {
					return modemA1, nil
				}
				return modemB1, nil
			}
			// After swap: SIM B moved to /dev/ttyUSB0, SIM A moved to /dev/ttyUSB2!
			if opts.Port == "/dev/ttyUSB0" {
				return modemB2, nil
			}
			return modemA2, nil
		},
	}

	cfg := &config.Config{
		Service: config.ServiceConfig{StartupCheckTimeout: 100 * time.Millisecond},
		Devices: []config.DeviceConfig{
			// Note: NO phone_id / label hardcoded on physical TTY ports!
			{Port: "/dev/ttyUSB0", Connection: "at115200", PollInterval: 20 * time.Millisecond, HeartbeatInterval: 200 * time.Millisecond, ReconnectBackoff: 15 * time.Millisecond, MaxReconnectBackoff: 30 * time.Millisecond, MaxConsecutiveErrors: 2, MultipartTimeout: time.Second, SendTimeout: 5 * time.Second},
			{Port: "/dev/ttyUSB2", Connection: "at115200", PollInterval: 20 * time.Millisecond, HeartbeatInterval: 200 * time.Millisecond, ReconnectBackoff: 15 * time.Millisecond, MaxReconnectBackoff: 30 * time.Millisecond, MaxConsecutiveErrors: 2, MultipartTimeout: time.Second, SendTimeout: 5 * time.Second},
		},
		SIMs: []config.SIMProfileConfig{
			{ID: "cmcc_main", Alias: "yd", Aliases: []string{"yd", "main"}, Label: "移动主卡", ICCID: "89860011112222339999", PhoneNumber: "+8613800138000"},
			{ID: "cucc_sub", Alias: "lt", Aliases: []string{"lt"}, Label: "联通副卡", ICCID: "89860155556666779999", PhoneNumber: "+8618600186000"},
		},
	}

	mgr := NewManager(cfg, factory, st, nil, WorkerOptions{
		EnqueueSMSPush:     true,
		NotifyDeviceEvents: false,
		NodeInspector:      inspector,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)

	// Wait for initial connection & first SMS on SIM A (/dev/ttyUSB0).
	waitUntil(t, 2*time.Second, func() bool {
		st.mu.Lock()
		saved := len(st.savedSMS)
		st.mu.Unlock()
		snaps := mgr.Snapshots()
		return saved == 1 && len(snaps) == 2 && snaps[0].State == StateOnline && snaps[1].State == StateOnline
	}, "initial ports online and SIM A SMS saved")

	// Before swap: `/send yd` routes to /dev/ttyUSB0; ambiguous tail "9999" is rejected!
	outBefore, err := mgr.SendSMS(ctx, "yd", "10086", "before swap", "tg")
	if err != nil {
		t.Fatalf("SendSMS(yd) before swap failed: %v", err)
	}
	if outBefore.Port != "/dev/ttyUSB0" || outBefore.PhoneID != "cmcc_main" {
		t.Fatalf("expected yd on /dev/ttyUSB0 before swap, got %+v", outBefore)
	}
	if _, err := mgr.SendSMS(ctx, "9999", "10086", "ambiguous", "tg"); err == nil || !strings.Contains(err.Error(), "同时匹配到 2 张") {
		t.Fatalf("expected ambiguity error for tail 9999, got %v", err)
	}

	// Simulate USB hub reset swapping /dev/ttyUSB0 <-> /dev/ttyUSB2!
	nodeMu.Lock()
	swapped = true
	nodes["/dev/ttyUSB0"] = NodeIdentity{Dev: 1, Ino: 1001}
	nodes["/dev/ttyUSB2"] = NodeIdentity{Dev: 1, Ino: 2001}
	nodeMu.Unlock()

	// Wait until SIM A reconnects on /dev/ttyUSB2 and drains its second SMS.
	waitUntil(t, 2*time.Second, func() bool {
		st.mu.Lock()
		saved := len(st.savedSMS)
		st.mu.Unlock()
		snaps := mgr.Snapshots()
		return saved == 2 &&
			snaps[0].State == StateOnline && snaps[0].PhoneID == "cucc_sub" &&
			snaps[1].State == StateOnline && snaps[1].PhoneID == "cmcc_main"
	}, "ports swapped and SIM A SMS saved from /dev/ttyUSB2")

	// Verify incoming SMS after swap STILL saved under stable RecipientID "cmcc_main", with updated physical port /dev/ttyUSB2!
	st.mu.Lock()
	if st.savedSMS[1].PhoneID != "cmcc_main" || st.savedSMS[1].DevicePort != "/dev/ttyUSB2" || st.savedSMS[1].SIMICCID != "89860011112222339999" {
		t.Fatalf("unexpected swapped incoming SMS record: %+v", st.savedSMS[1])
	}
	st.mu.Unlock()

	// After swap: `/send yd` automatically follows SIM A to /dev/ttyUSB2!
	outAfterA, err := mgr.SendSMS(ctx, "yd", "10086", "after swap A", "tg")
	if err != nil {
		t.Fatalf("SendSMS(yd) after swap failed: %v", err)
	}
	if outAfterA.Port != "/dev/ttyUSB2" || outAfterA.PhoneID != "cmcc_main" {
		t.Fatalf("expected yd to follow SIM A onto /dev/ttyUSB2, got %+v", outAfterA)
	}

	// After swap: `/send 18600186000` (supplemented phone number, without +86!) follows SIM B onto /dev/ttyUSB0!
	outAfterB, err := mgr.SendSMS(ctx, "18600186000", "10010", "after swap B", "tg")
	if err != nil {
		t.Fatalf("SendSMS(18600186000) after swap failed: %v", err)
	}
	if outAfterB.Port != "/dev/ttyUSB0" || outAfterB.PhoneID != "cucc_sub" {
		t.Fatalf("expected 18600186000 to follow SIM B onto /dev/ttyUSB0, got %+v", outAfterB)
	}

	// Test runtime BindSIMAlias: bind new shortcut "boss" to SIM A via its current port /dev/ttyUSB2, then send via "boss"!
	bound, boundPort, err := mgr.BindSIMAlias(ctx, "/dev/ttyUSB2", "boss", "老板专线")
	if err != nil {
		t.Fatalf("BindSIMAlias failed: %v", err)
	}
	if bound.PrimaryAlias != "boss" || boundPort != "/dev/ttyUSB2" {
		t.Fatalf("unexpected BindSIMAlias result: sim=%+v port=%q", bound, boundPort)
	}
	outBoss, err := mgr.SendSMS(ctx, "boss", "10086", "via runtime alias", "tg")
	if err != nil || outBoss.Port != "/dev/ttyUSB2" || outBoss.DeviceLabel != "老板专线" {
		t.Fatalf("SendSMS(boss) failed: out=%+v err=%v", outBoss, err)
	}

	cancel()
	mgr.Wait()
}
