package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
	"github.com/luuray/gammu_go/internal/worker"
)

// pipeListener is an in-memory net.Listener backed by net.Pipe() so full HTTP
// Server + Client + CLI round-trips run hermetically without opening OS sockets.
type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:     make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, errors.New("listener closed")
	case l.ch <- c2:
		return c1, nil
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	case c := <-l.ch:
		return c, nil
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "mem-pipe", Net: "unix"} }

type fakeCtrl struct {
	startedAt time.Time
	version   string
	inboxMode string
	dbHealth  store.DBHealthSnapshot
	snaps     []worker.DeviceStatusSnapshot
	stats     store.QueueStats

	mu       sync.Mutex
	sentReqs []SendRequest
	sendErr  error
}

func (f *fakeCtrl) StartedAt() time.Time                     { return f.startedAt }
func (f *fakeCtrl) Version() string                          { return f.version }
func (f *fakeCtrl) InboxStorageMode() string                 { return f.inboxMode }
func (f *fakeCtrl) DBHealth() store.DBHealthSnapshot         { return f.dbHealth }
func (f *fakeCtrl) DeviceSnapshots() []worker.DeviceStatusSnapshot { return f.snaps }
func (f *fakeCtrl) RescanUSB(context.Context) ([]worker.USBBinding, error) {
	return []worker.USBBinding{
		{ICCID: "89860011112222333344", OldPort: "/dev/ttyUSB2", Port: "/dev/ttyUSB6", Saved: true},
		{OldPort: "/dev/ttyUSB0", Port: "/dev/ttyUSB0", Skipped: "未读到匹配的 ICCID"},
	}, nil
}
func (f *fakeCtrl) ProbeSIM(_ context.Context, port string) (gammu.SIMIdentity, error) {
	if port != "/dev/serial/by-path/usb-0:2:1.0+1" {
		return gammu.SIMIdentity{}, errors.New("unknown port")
	}
	return gammu.SIMIdentity{ICCID: "8986001234567890001", PhoneNumber: "+8613800000000"}, nil
}
func (f *fakeCtrl) QueueStats(context.Context) (store.QueueStats, error) {
	return f.stats, nil
}
func (f *fakeCtrl) SendSMS(_ context.Context, selector, recipient, text, creatorID string) (worker.SendSMSOutcome, error) {
	f.mu.Lock()
	f.sentReqs = append(f.sentReqs, SendRequest{Selector: selector, Recipient: recipient, Text: text, CreatorID: creatorID})
	err := f.sendErr
	f.mu.Unlock()
	if err != nil {
		return worker.SendSMSOutcome{}, err
	}
	return worker.SendSMSOutcome{
		PhoneID:      "cmcc_main",
		DeviceLabel:  "移动主卡",
		PrimaryAlias: "yd1",
		SIMICCID:     "89860011112222333344",
		SIMNumber:    "+8613800138000",
		Port:         "/dev/ttyUSB2",
		Recipient:    recipient,
		PartsCount:   1,
		MessageRef:   55,
		Duration:     320 * time.Millisecond,
	}, nil
}
func (f *fakeCtrl) BindSIMAlias(_ context.Context, selector, alias, label string) (worker.ResolvedSIM, string, error) {
	if label == "" {
		label = "移动主卡"
	}
	return worker.ResolvedSIM{
		EffectiveID:  "cmcc_main",
		Label:        label,
		PrimaryAlias: alias,
		Aliases:      []string{alias},
		PhoneNumber:  "+8613800138000",
		ICCID:        "89860011112222333344",
	}, "/dev/ttyUSB2", nil
}

func TestUSBRescanCLI(t *testing.T) {
	ln := newPipeListener()
	srv := NewServer(&fakeCtrl{}, "", nil)
	srv.Start(ln)
	defer srv.Shutdown(context.Background())
	var out, stderr bytes.Buffer
	run := func(args ...string) int {
		out.Reset()
		stderr.Reset()
		return RunCLI(t.Context(), args, nil, &out, &stderr, "test", ln.DialContext)
	}
	if code := run("usb", "rescan"); code != 0 || !strings.Contains(out.String(), "/dev/ttyUSB6") ||
		!strings.Contains(out.String(), "跳过") || !strings.Contains(out.String(), "配置已保存") {
		t.Fatalf("usb rescan exit=%d: %s %s", code, out.String(), stderr.String())
	}
	var got []worker.USBBinding
	if code := run("-json", "rescan"); code != 0 || json.Unmarshal(out.Bytes(), &got) != nil ||
		len(got) != 2 || got[0].OldPort != "/dev/ttyUSB2" || !got[0].Saved || got[1].Skipped == "" {
		t.Fatalf("rescan json exit=%d: %s %s", code, out.String(), stderr.String())
	}
	if code := run("usb", "rescan", "unexpected"); code != 2 {
		t.Fatalf("invalid arguments returned %d", code)
	}
}

func TestControlCLIStatusDevicesSendAndAliasEndToEnd(t *testing.T) {
	now := time.Date(2026, 12, 10, 11, 0, 0, 0, time.Local)
	ctrl := &fakeCtrl{
		startedAt: now.Add(-3*time.Hour - 5*time.Minute),
		version:   "v1.5.0",
		inboxMode: "merged",
		dbHealth:  store.DBHealthSnapshot{Online: true, Migrated: true, ReconnectCount: 1},
		stats:     store.QueueStats{Pending: 2, Sent: 99, Failed: 0},
		snaps: []worker.DeviceStatusSnapshot{
			{
				SlotID:         "ttyUSB2",
				PhoneID:        "cmcc_main",
				Label:          "移动主卡",
				PrimaryAlias:   "yd1",
				Aliases:        []string{"yd1", "main"},
				Port:           "/dev/ttyUSB2",
				State:          worker.StateOnline,
				ConnectedSince: now.Add(-1 * time.Hour),
				IMEI:           "860001111111111",
				ICCID:          "89860011112222333344",
				PhoneNumber:    "+8613800138000",
				Signal:         92,
				NetName:        "China Mobile",
			},
			{
				SlotID:         "ttyUSB0",
				PhoneID:        "ttyUSB0",
				Label:          "ttyUSB0",
				PrimaryAlias:   "ttyUSB0",
				Port:           "/dev/ttyUSB0",
				State:          worker.StateOffline,
				LastError:      "TTY device unavailable: file does not exist",
				ReconnectCount: 3,
			},
		},
	}

	ln := newPipeListener()
	srv := NewServer(ctrl, "/run/gammu-smsd-go/gammu-smsd-go.sock", nil)
	srv.now = func() time.Time { return now }
	srv.Start(ln)
	defer func() {
		_ = srv.Shutdown(context.Background())
	}()

	ctx := context.Background()

	live, err := NewClient("mock", ln.DialContext).ProbeSIM(ctx, "/dev/serial/by-path/usb-0:2:1.0+1")
	if err != nil || live.ICCID != "8986001234567890001" || live.PhoneNumber != "+8613800000000" {
		t.Fatalf("probe SIM response: %+v %v", live, err)
	}

	// 1. CLI `status` human output
	var out, errBuf bytes.Buffer
	code := RunCLI(ctx, []string{"status"}, strings.NewReader(""), &out, &errBuf, "v1.5.0", ln.DialContext)
	if code != 0 {
		t.Fatalf("status exit=%d stderr=%s", code, errBuf.String())
	}
	statusText := out.String()
	for _, want := range []string{"v1.5.0", "ONLINE (重连次数: 1)", "待发 2 | 已发 99", "/dev/ttyUSB2", "yd1,main", "89860011112222333344", "offline"} {
		if !strings.Contains(statusText, want) {
			t.Errorf("status output missing %q:\n%s", want, statusText)
		}
	}

	// 2. CLI `devices -json`
	out.Reset()
	errBuf.Reset()
	code = RunCLI(ctx, []string{"devices", "-json"}, strings.NewReader(""), &out, &errBuf, "v1.5.0", ln.DialContext)
	if code != 0 {
		t.Fatalf("devices -json exit=%d stderr=%s", code, errBuf.String())
	}
	var devs []DeviceDTO
	if err := json.Unmarshal(out.Bytes(), &devs); err != nil {
		t.Fatalf("unmarshal devices json: %v\nraw=%s", err, out.String())
	}
	if len(devs) != 2 || devs[0].Port != "/dev/ttyUSB2" || devs[0].PrimaryAlias != "yd1" || devs[0].ICCID != "89860011112222333344" {
		t.Fatalf("unexpected devices json: %+v", devs)
	}

	// 3. CLI `send` positional arguments
	out.Reset()
	errBuf.Reset()
	code = RunCLI(ctx, []string{"send", "yd1", "+8613900139000", "服务器告警", "磁盘已满"}, strings.NewReader(""), &out, &errBuf, "v1.5.0", ln.DialContext)
	if code != 0 {
		t.Fatalf("send positional exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "短信发送成功") || !strings.Contains(out.String(), "/dev/ttyUSB2") {
		t.Fatalf("unexpected send output:\n%s", out.String())
	}

	// 4. CLI `send` reading multiline text from stdin via "-"
	out.Reset()
	errBuf.Reset()
	code = RunCLI(ctx, []string{"send", "yd1", "10086", "-"}, strings.NewReader("第一行\n第二行\n"), &out, &errBuf, "v1.5.0", ln.DialContext)
	if code != 0 {
		t.Fatalf("send stdin exit=%d stderr=%s", code, errBuf.String())
	}

	// 5. CLI `send` with flags and -json
	out.Reset()
	errBuf.Reset()
	code = RunCLI(ctx, []string{"send", "-from", "yd1", "-to", "10010", "-text", "flag hello", "-json"}, strings.NewReader(""), &out, &errBuf, "v1.5.0", ln.DialContext)
	if code != 0 {
		t.Fatalf("send flags -json exit=%d stderr=%s", code, errBuf.String())
	}
	var sendResp SendResponse
	if err := json.Unmarshal(out.Bytes(), &sendResp); err != nil || sendResp.MessageRef != 55 {
		t.Fatalf("unexpected send json: %+v err=%v", sendResp, err)
	}

	ctrl.mu.Lock()
	if len(ctrl.sentReqs) != 3 || ctrl.sentReqs[0].Text != "服务器告警 磁盘已满" || ctrl.sentReqs[1].Text != "第一行\n第二行" || ctrl.sentReqs[2].Text != "flag hello" {
		t.Fatalf("unexpected sentReqs: %+v", ctrl.sentReqs)
	}
	ctrl.mu.Unlock()

	// 6. CLI `send` rejects invalid phone number with exit code 1
	out.Reset()
	errBuf.Reset()
	code = RunCLI(ctx, []string{"send", "yd1", "not-a-number", "hi"}, strings.NewReader(""), &out, &errBuf, "v1.5.0", ln.DialContext)
	if code != 1 || !strings.Contains(errBuf.String(), "invalid recipient") {
		t.Fatalf("expected invalid recipient exit=1, got code=%d stderr=%s", code, errBuf.String())
	}

	// 7. CLI `alias` binds shortcut alias
	out.Reset()
	errBuf.Reset()
	code = RunCLI(ctx, []string{"alias", "/dev/ttyUSB2", "boss", "老板专线"}, strings.NewReader(""), &out, &errBuf, "v1.5.0", ln.DialContext)
	if code != 0 || !strings.Contains(out.String(), "快捷别名: boss") {
		t.Fatalf("alias failed: code=%d out=%s err=%s", code, out.String(), errBuf.String())
	}
}
