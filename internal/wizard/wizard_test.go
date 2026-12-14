package wizard

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/control"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/notifier"
)

func TestWizardFullFlowFromExampleTemplate(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	exampleBytes, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("read config.example.yaml: %v", err)
	}
	if err := os.WriteFile(cfgPath, exampleBytes, 0o640); err != nil {
		t.Fatalf("seed template config.yaml: %v", err)
	}

	var testedMySQLDSN string
	var testedTelegramSent bool

	deps := &Dependencies{
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{
				{Port: "/dev/ttyUSB0"}, // diag port (no AT)
				{Port: "/dev/ttyUSB2"}, // Quectel primary AT (CMCC SIM, no MSISDN burned)
				{Port: "/dev/ttyUSB3"}, // Quectel secondary AT (same IMEI -> duplicate!)
				{Port: "/dev/ttyUSB6"}, // SIMCom primary AT (CUCC SIM, with MSISDN)
			}
		},
		ProbePort: func(_ context.Context, port, conn, _, _ string) (gammu.ATPortProbeInfo, error) {
			switch port {
			case "/dev/ttyUSB0":
				return gammu.ATPortProbeInfo{ATResponsive: false}, nil
			case "/dev/ttyUSB2":
				return gammu.ATPortProbeInfo{
					ATResponsive: true,
					Manufacturer: "Quectel",
					Model:        "EC20F",
					IMEI:         "861234567890111",
					SIMState:     "READY",
					ICCID:        "89860099112233445566",
				}, nil
			case "/dev/ttyUSB3":
				return gammu.ATPortProbeInfo{
					ATResponsive: true,
					Manufacturer: "Quectel",
					Model:        "EC20F",
					IMEI:         "861234567890111",
					SIMState:     "READY",
					ICCID:        "89860099112233445566",
				}, nil
			case "/dev/ttyUSB6":
				return gammu.ATPortProbeInfo{
					ATResponsive: true,
					Manufacturer: "SIMCom",
					Model:        "SIM7600CE",
					IMEI:         "869999000022222",
					SIMState:     "READY",
					ICCID:        "89860188112233445577",
					PhoneNumber:  "+8618600186999",
				}, nil
			default:
				return gammu.ATPortProbeInfo{}, nil
			}
		},
		FetchDaemonDevices: func(context.Context, string) ([]control.DeviceDTO, error) {
			return nil, os.ErrNotExist
		},
		TestMySQL: func(_ context.Context, cfg config.MySQLConfig) error {
			testedMySQLDSN = cfg.DSN
			return nil
		},
		VerifyTelegram: func(_ context.Context, cfg config.TelegramConfig) (notifier.BotIdentity, error) {
			return notifier.BotIdentity{ID: 42, Username: "my_sms_bot", FirstName: "SMS GW"}, nil
		},
		FetchTelegramChats: func(_ context.Context, cfg config.TelegramConfig) ([]notifier.MessageChat, error) {
			return []notifier.MessageChat{
				{ID: -100777888999, Type: "supergroup", Title: "SMS Inbox Group"},
				{ID: 12345678, Type: "private", Username: "admin", FirstName: "Admin"},
			}, nil
		},
		SendTelegramTest: func(_ context.Context, cfg config.TelegramConfig, _ string) error {
			testedTelegramSent = true
			return nil
		},
	}

	// Scripted interactive answers:
	// Mode: 1 (full)
	// Connection: Enter (at115200)
	// Port selection: Enter (auto-selects recommended 2,4 -> ttyUSB2 & ttyUSB6, skipping ttyUSB0 & duplicate ttyUSB3!)
	// SIM #1 (/dev/ttyUSB2 CMCC):
	//   configure? y
	//   ICCID: Enter (89860099112233445566)
	//   phone_number: +8613800138999
	//   alias: Enter (yd1)
	//   extra aliases: main
	//   id: Enter (yd1)
	//   label: 移动主卡
	// SIM #2 (/dev/ttyUSB6 CUCC):
	//   configure? y
	//   ICCID: Enter (89860188112233445577)
	//   phone_number: Enter (+8618600186999)
	//   alias: Enter (lt1)
	//   extra aliases: Enter
	//   id: Enter (lt1)
	//   label: Enter (联通卡1)
	// Add manual SIM? n
	// MySQL:
	//   raw DSN? n
	//   host: 10.0.0.5
	//   port: 3306
	//   user: smsd
	//   pass: p@ss:w/rd?1
	//   db: gammu_db
	//   inbox mode: Enter (merged)
	//   auto_migrate: y
	//   test mysql: y
	// Telegram:
	//   enable: y
	//   bot_token: 999888:REAL_SECRET_TOKEN
	//   proxy_url: socks5://127.0.0.1:1080
	//   verify getMe: y
	//   chat_ids: auto
	//   select chat indices: 1
	//   commands_enabled: y
	//   allowed_user_ids: 12345678
	//   send test msg: y
	// Confirm write: y
	inputLines := []string{
		"1",
		"",
		"",
		"y",
		"",
		"+8613800138999",
		"",
		"main",
		"",
		"移动主卡",
		"y",
		"",
		"",
		"",
		"",
		"",
		"",
		"n",
		"n",
		"10.0.0.5",
		"3306",
		"smsd",
		"p@ss:w/rd?1",
		"gammu_db",
		"",
		"y",
		"y",
		"y",
		"999888:REAL_SECRET_TOKEN",
		"socks5://127.0.0.1:1080",
		"y",
		"auto",
		"1",
		"y",
		"12345678",
		"y",
		"y",
	}

	var stdout, stderr bytes.Buffer
	code := RunWizardCLI(
		context.Background(),
		[]string{"-config", cfgPath},
		strings.NewReader(strings.Join(inputLines, "\n")+"\n"),
		&stdout,
		&stderr,
		"test-ver",
		deps,
	)
	if code != 0 {
		t.Fatalf("RunWizardCLI exited %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}

	// Verify backup file created
	backups, err := filepath.Glob(cfgPath + ".bak.*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected 1 backup file, got %v (err=%v)", backups, err)
	}

	// Verify final config loads & validates cleanly
	saved, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load(saved) failed: %v", err)
	}
	if len(saved.Devices) != 2 || saved.Devices[0].Port != "/dev/ttyUSB2" || saved.Devices[1].Port != "/dev/ttyUSB6" {
		t.Fatalf("expected deduplicated devices [/dev/ttyUSB2, /dev/ttyUSB6], got %+v", saved.Devices)
	}
	if len(saved.SIMs) != 2 {
		t.Fatalf("expected 2 real SIMs (placeholders filtered), got %+v", saved.SIMs)
	}
	for i, sim := range saved.SIMs {
		if sim.LastPort != saved.Devices[i].Port {
			t.Fatalf("missing initial binding for %s: %q", sim.ID, sim.LastPort)
		}
	}
	if saved.SIMs[0].ICCID != "89860099112233445566" || saved.SIMs[0].Alias != "yd1" || saved.SIMs[0].PhoneNumber != "+8613800138999" || saved.SIMs[0].Label != "移动主卡" {
		t.Fatalf("unexpected SIM[0]: %+v", saved.SIMs[0])
	}
	if len(saved.SIMs[0].AllAliases()) != 2 {
		t.Fatalf("expected 2 aliases [yd1, main] on SIM[0], got %v", saved.SIMs[0].AllAliases())
	}
	if saved.SIMs[1].ICCID != "89860188112233445577" || saved.SIMs[1].Alias != "lt1" || saved.SIMs[1].PhoneNumber != "+8618600186999" {
		t.Fatalf("unexpected SIM[1]: %+v", saved.SIMs[1])
	}

	// Verify MySQL DSN round-tripped special password characters properly
	parsedDSN, err := mysqldriver.ParseDSN(saved.MySQL.DSN)
	if err != nil {
		t.Fatalf("ParseDSN(%q) failed: %v", saved.MySQL.DSN, err)
	}
	if parsedDSN.Passwd != "p@ss:w/rd?1" || parsedDSN.Addr != "10.0.0.5:3306" || parsedDSN.DBName != "gammu_db" {
		t.Fatalf("unexpected parsed MySQL DSN: %+v", parsedDSN)
	}
	if testedMySQLDSN != saved.MySQL.DSN {
		t.Errorf("expected TestMySQL to be called with saved DSN")
	}

	// Verify Telegram auto-discovered chat_id & test push
	if !testedTelegramSent {
		t.Errorf("expected SendTelegramTest to be invoked")
	}
	if saved.Telegram.BotToken != "999888:REAL_SECRET_TOKEN" || len(saved.Telegram.ChatIDs) != 1 || saved.Telegram.ChatIDs[0] != "-100777888999" {
		t.Fatalf("unexpected Telegram config: %+v", saved.Telegram)
	}
	if len(saved.Telegram.AllowedUserIDs) != 1 || saved.Telegram.AllowedUserIDs[0] != 12345678 {
		t.Fatalf("unexpected AllowedUserIDs: %+v", saved.Telegram.AllowedUserIDs)
	}
}

func TestWizardOnlySIMsIncrementalPreservesMySQLAndTelegram(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	initial := `
devices:
  - port: "/dev/ttyUSB0"
    connection: "at115200"
sims:
  - id: "office"
    alias: "office"
    label: "办公卡"
    iccid: "89860012345678900001"
    phone_number: "+8613900001111"
mysql:
  dsn: "smsd:keepme@tcp(127.0.0.1:3306)/smsd?charset=utf8mb4&loc=Local&parseTime=true"
telegram:
  enabled: true
  bot_token: "111222:KEEP_TOKEN"
  chat_ids: ["-100555666"]
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o640); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	deps := &Dependencies{
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{{Port: "/dev/ttyUSB0"}}
		},
		// Simulate running daemon holding /dev/ttyUSB0 online with the existing SIM!
		FetchDaemonDevices: func(context.Context, string) ([]control.DeviceDTO, error) {
			return []control.DeviceDTO{
				{
					Port:        "/dev/ttyUSB0",
					State:       "online",
					IMEI:        "861111222233334",
					ICCID:       "89860012345678900001",
					PhoneNumber: "+8613900001111",
					NetName:     "China Mobile",
				},
			}, nil
		},
		ProbePort: func(_ context.Context, port, _, _, _ string) (gammu.ATPortProbeInfo, error) {
			t.Fatalf("should not probe %s via raw serial when running daemon already holds it online", port)
			return gammu.ATPortProbeInfo{}, nil
		},
	}

	// -only sims:
	// connection: Enter
	// port selection: Enter (/dev/ttyUSB0)
	// SIM #1 (existing matched): configure y, Enter x6 to keep all existing fields
	// Add manual spare SIM: y -> ICCID 89860355556666777788, phone +8618900189000, alias dx1, extra "", id dx1, label 电信备用卡
	// Add more? n
	// Confirm write: y
	inputLines := []string{
		"",
		"",
		"y",
		"",
		"",
		"",
		"",
		"",
		"",
		"y",
		"89860355556666777788",
		"+8618900189000",
		"dx1",
		"",
		"dx1",
		"电信备用卡",
		"n",
		"y",
	}

	var stdout, stderr bytes.Buffer
	code := RunWizardCLI(
		context.Background(),
		[]string{"-config", cfgPath, "-only", "sims", "-socket", "/tmp/fake.sock"},
		strings.NewReader(strings.Join(inputLines, "\n")+"\n"),
		&stdout,
		&stderr,
		"test-ver",
		deps,
	)
	if code != 0 {
		t.Fatalf("RunWizardCLI(-only sims) exited %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}

	saved, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load(saved): %v", err)
	}
	if len(saved.SIMs) != 2 {
		t.Fatalf("expected 2 SIMs, got %+v", saved.SIMs)
	}
	if saved.SIMs[0].Alias != "office" || saved.SIMs[1].Alias != "dx1" || saved.SIMs[1].ICCID != "89860355556666777788" {
		t.Fatalf("unexpected SIMs: %+v", saved.SIMs)
	}
	if !strings.Contains(saved.MySQL.DSN, "keepme") || saved.Telegram.BotToken != "111222:KEEP_TOKEN" {
		t.Fatalf("expected MySQL and Telegram settings to remain untouched: mysql=%q tg=%q", saved.MySQL.DSN, saved.Telegram.BotToken)
	}
}

func TestRunScanCLIJSONAndDaemonMerge(t *testing.T) {
	deps := &Dependencies{
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{
				{Port: "/dev/ttyUSB2"},
				{Port: "/dev/ttyUSB10"},
			}
		},
		FetchDaemonDevices: func(context.Context, string) ([]control.DeviceDTO, error) {
			return []control.DeviceDTO{
				{Port: "/dev/ttyUSB2", State: "online", IMEI: "860000111122223", ICCID: "89860011112222333399"},
			}, nil
		},
		ProbePort: func(_ context.Context, port, _, _, _ string) (gammu.ATPortProbeInfo, error) {
			return gammu.ATPortProbeInfo{
				ATResponsive: true,
				Model:        "Air780E",
				IMEI:         "860000999988887",
				SIMState:     "READY",
				ICCID:        "89860499887766554433",
			}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	code := RunScanCLI(context.Background(), []string{"-json", "-socket", "/tmp/fake.sock"}, &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("RunScanCLI exited %d: %s", code, stderr.String())
	}

	var scanned []ScannedPort
	if err := json.Unmarshal(stdout.Bytes(), &scanned); err != nil {
		t.Fatalf("decode scan json: %v\nraw:\n%s", err, stdout.String())
	}
	if len(scanned) != 2 {
		t.Fatalf("expected 2 scanned ports, got %d", len(scanned))
	}
	if scanned[0].Port != "/dev/ttyUSB2" || scanned[0].Source != "daemon" || scanned[0].ICCID != "89860011112222333399" {
		t.Fatalf("unexpected scanned[0]: %+v", scanned[0])
	}
	if scanned[1].Port != "/dev/ttyUSB10" || scanned[1].Source != "serial-at" || scanned[1].ICCID != "89860499887766554433" {
		t.Fatalf("unexpected scanned[1]: %+v", scanned[1])
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func TestDoubleInterruptDuringProbe(t *testing.T) {
	signals := make(chan os.Signal, 2)
	deps := &Dependencies{
		SignalCh: signals,
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{{Port: "mock"}}
		},
		FetchDaemonDevices: func(context.Context, string) ([]control.DeviceDTO, error) {
			return nil, os.ErrNotExist
		},
		ProbePort: func(ctx context.Context, _, _, _, _ string) (gammu.ATPortProbeInfo, error) {
			signals <- os.Interrupt
			signals <- os.Interrupt
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
				t.Error("probe did not receive cancellation")
			}
			return gammu.ATPortProbeInfo{}, ctx.Err()
		},
	}
	var stderr bytes.Buffer
	args := []string{"-config", filepath.Join(t.TempDir(), "config.yaml"), "-only", "devices"}
	code := RunWizardCLI(t.Context(), args, strings.NewReader("\n"), io.Discard, &stderr, "test", deps)
	if code != 130 || !strings.Contains(stderr.String(), "两次 Ctrl+C") {
		t.Fatalf("code=%d: %s", code, stderr.String())
	}
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForSubstring(t *testing.T, buf *lockedBuffer, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in output:\n%s", want, buf.String())
}

func TestWizardDoubleCtrlCAbortAndSingleCtrlCContinue(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	origContent := "original: true\n"
	if err := os.WriteFile(cfgPath, []byte(origContent), 0o640); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	pr, pw := io.Pipe()
	defer func() {
		_ = pw.Close()
		_ = pr.Close()
	}()

	sigCh := make(chan os.Signal, 8)
	var stdout, stderr lockedBuffer

	deps := &Dependencies{
		SignalCh:    sigCh,
		CtrlCWindow: 150 * time.Millisecond,
	}

	doneCh := make(chan int, 1)
	go func() {
		doneCh <- RunWizardCLI(
			context.Background(),
			[]string{"-config", cfgPath},
			pr,
			&stdout,
			&stderr,
			"test-ver",
			deps,
		)
	}()

	// Wait until wizard is blocked on mode selection prompt.
	waitForSubstring(t, &stdout, "请输入选项编号", 2*time.Second)

	// 1st Ctrl-C must NOT abort; it should display the double Ctrl-C hint and re-prompt.
	sigCh <- os.Interrupt
	waitForSubstring(t, &stdout, "再按一次 Ctrl+C", 2*time.Second)

	select {
	case code := <-doneCh:
		t.Fatalf("wizard should NOT exit on single Ctrl-C (exited with %d)", code)
	case <-time.After(30 * time.Millisecond):
	}

	// Submitting normal input ("4" -> MySQL only) resets the Ctrl-C state.
	if _, err := io.WriteString(pw, "4\n"); err != nil {
		t.Fatalf("write mode choice: %v", err)
	}
	waitForSubstring(t, &stdout, "是否直接粘贴完整 MySQL DSN", 2*time.Second)

	// A single Ctrl-C after normal input must again only warn.
	sigCh <- os.Interrupt
	time.Sleep(30 * time.Millisecond)
	select {
	case code := <-doneCh:
		t.Fatalf("wizard should NOT exit on single Ctrl-C after normal input (exited with %d)", code)
	default:
	}

	// Wait past CtrlCWindow (150ms) so the first Ctrl-C expires.
	time.Sleep(180 * time.Millisecond)

	// Another single Ctrl-C after expiry starts a new window (still does not exit).
	sigCh <- os.Interrupt
	time.Sleep(25 * time.Millisecond)
	select {
	case code := <-doneCh:
		t.Fatalf("wizard should NOT exit when previous Ctrl-C expired (exited with %d)", code)
	default:
	}

	// Immediate 2nd Ctrl-C within the window must abort immediately (without pressing Enter).
	sigCh <- os.Interrupt
	select {
	case code := <-doneCh:
		if code != 130 {
			t.Fatalf("expected exit code 130 on double Ctrl-C, got %d (stderr=%s)", code, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("wizard did not abort promptly on double Ctrl-C")
	}

	if !strings.Contains(stderr.String(), "两次 Ctrl+C") {
		t.Errorf("expected double Ctrl-C notice in stderr, got:\n%s", stderr.String())
	}

	// Original config file must remain completely untouched.
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config after abort: %v", err)
	}
	if string(after) != origContent {
		t.Fatalf("expected original config to be untouched, got %q", string(after))
	}
}
