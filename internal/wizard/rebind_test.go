package wizard

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/control"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/worker"
)

func fakeRebindNode(path string) (worker.NodeIdentity, error) {
	switch filepath.Base(path) {
	case "tty1", "left":
		return worker.NodeIdentity{Dev: 1, Ino: 1}, nil
	case "tty2", "right":
		return worker.NodeIdentity{Dev: 1, Ino: 2}, nil
	case "tty3", "new":
		return worker.NodeIdentity{Dev: 1, Ino: 3}, nil
	}
	return worker.NodeIdentity{}, os.ErrNotExist
}

func TestLiveScanNeverFallsBackToCachedIdentity(t *testing.T) {
	deps := Dependencies{
		InspectNode: fakeRebindNode,
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{{Port: "tty1", ByPath: "/dev/serial/by-path/left"}}
		},
		FetchDaemonDevices: func(context.Context, string) ([]control.DeviceDTO, error) {
			return []control.DeviceDTO{{Port: "tty1", State: "online", ICCID: "8986000000000000001", PhoneNumber: "13800000000"}}, nil
		},
		ProbeDaemonSIM: func(context.Context, string, string) (gammu.SIMIdentity, error) {
			return gammu.SIMIdentity{}, context.DeadlineExceeded
		},
		ProbePort: func(context.Context, string, string, string, string) (gammu.ATPortProbeInfo, error) {
			t.Fatal("must not open a daemon-owned TTY")
			return gammu.ATPortProbeInfo{}, nil
		},
	}
	ports, _ := ScanPorts(t.Context(), ScanOptions{SocketPath: "mock", LiveSIM: true}, deps)
	if len(ports) != 1 || ports[0].ATResponsive || ports[0].ICCID != "" || ports[0].PhoneNumber != "" || ports[0].ProbeError == "" {
		t.Fatalf("failed live probe returned usable identity: %+v", ports)
	}
}

func TestRebindSwapAndPhoneFallback(t *testing.T) {
	const initial = `
devices:
  - {port: /dev/serial/by-path/left, label: first, poll_interval: 7s}
  - {port: /dev/serial/by-path/right, label: second}
  - {port: /dev/serial/by-id/old, label: third}
sims:
  - {id: B, phone_number: "+8613900012345", last_port: /dev/serial/by-path/right}
  - {id: A, iccid: "8986001234567890001", last_port: /dev/serial/by-path/left}
  - {id: C, iccid: "8986010000000000003", last_port: /dev/serial/by-id/old}
mysql: {dsn: smsd@/test}
telegram: {enabled: false}
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := &Dependencies{
		InspectNode: fakeRebindNode,
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{
				{Port: "tty2", ByPath: "/dev/serial/by-path/right"},
				{Port: "tty3", ByPath: "/dev/serial/by-path/new", ByIDPath: "/dev/serial/by-id/new"},
				{Port: "tty1", ByPath: "/dev/serial/by-path/left"},
			}
		},
		FetchDaemonDevices: func(context.Context, string) ([]control.DeviceDTO, error) {
			return []control.DeviceDTO{
				{Port: "tty1", State: "online", ICCID: "8986001234567890001F"},
				{Port: "tty2", State: "online", PhoneNumber: "13900012345"},
			}, nil
		},
		ProbeDaemonSIM: func(_ context.Context, _, port string) (gammu.SIMIdentity, error) {
			if port == "tty1" {
				return gammu.SIMIdentity{PhoneNumber: "13900012345"}, nil
			}
			return gammu.SIMIdentity{ICCID: "8986001234567890001F"}, nil
		},
		ProbePort: func(_ context.Context, port, _, _, _ string) (gammu.ATPortProbeInfo, error) {
			if port != "tty3" {
				t.Fatalf("unexpected probe: %s", port)
			}
			return gammu.ATPortProbeInfo{ATResponsive: true, ICCID: "8986010000000000003"}, nil
		},
	}
	run := func(input string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		args := []string{"-only", "rebind", "-config", path, "-socket", "mock"}
		if code := RunWizardCLI(t.Context(), args, strings.NewReader(input), &out, &errOut, "test", deps); code != 0 {
			t.Fatalf("exit %d: %s\n%s", code, out.String(), errOut.String())
		}
		return out.String()
	}
	if out := run("invalid\n2\nn\n"); !strings.Contains(out, "2) by-path") || !strings.Contains(out, "/dev/serial/by-id/old → /dev/serial/by-path/new") {
		t.Fatalf("expected interactive by-path preview: %s", out)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != initial {
		t.Fatalf("cancel changed config: %v", err)
	}
	run("\ny\n")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if d := cfg.Devices[0]; d.Port != "/dev/serial/by-path/right" || d.Label != "first" || d.PollInterval != 7*time.Second {
		t.Fatalf("lost device settings: %+v", d)
	}
	if cfg.Devices[1].Port != "/dev/serial/by-path/left" || cfg.Devices[2].Port != "/dev/serial/by-id/new" {
		t.Fatalf("incorrect remapping: %+v", cfg.Devices)
	}
	if cfg.SIMs[0].ID != "B" || cfg.SIMs[0].LastPort != cfg.Devices[1].Port || cfg.SIMs[1].LastPort != cfg.Devices[0].Port {
		t.Fatalf("lost SIM associations: %+v", cfg.SIMs)
	}
	if out := run("\n"); !strings.Contains(out, "未写入配置") {
		t.Fatalf("expected second run to be a no-op: %s", out)
	}
	backups, err := filepath.Glob(path + ".bak.*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups: %v, %v", backups, err)
	}
	if data, err := os.ReadFile(backups[0]); err != nil || string(data) != initial {
		t.Fatalf("unexpected backup: %v", err)
	}
	run("by-path\ny\n")
	cfg, err = config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Devices[2].Port != "/dev/serial/by-path/new" || cfg.SIMs[2].LastPort != cfg.Devices[2].Port {
		t.Fatalf("by-path selection not saved: %+v %+v", cfg.Devices[2], cfg.SIMs[2])
	}
}

func TestRebindLegacyMappingAndConflict(t *testing.T) {
	const initial = `
devices:
  - {port: /dev/serial/by-id/old}
  - {port: /dev/serial/by-path/left}
sims:
  - {id: main, phone_number: "13900012345"}
mysql: {dsn: smsd@/test}
telegram: {enabled: false}
`
	deps := &Dependencies{
		InspectNode: func(path string) (worker.NodeIdentity, error) {
			if path == "/dev/serial/by-id/new" {
				path = "tty1"
			}
			return fakeRebindNode(path)
		},
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{{Port: "tty1", ByPath: "/dev/serial/by-path/left", ByIDPath: "/dev/serial/by-id/new"}}
		},
		FetchDaemonDevices: func(context.Context, string) ([]control.DeviceDTO, error) {
			return nil, os.ErrNotExist
		},
		ProbePort: func(context.Context, string, string, string, string) (gammu.ATPortProbeInfo, error) {
			return gammu.ATPortProbeInfo{ATResponsive: true, PhoneNumber: "+8613900012345"}, nil
		},
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-only", "rebind", "-config", path, "-format", "by-path"}
	var out, errOut bytes.Buffer
	code := RunWizardCLI(t.Context(), args, strings.NewReader("1\ny\n"), &out, &errOut, "test", deps)
	if code == 0 || !strings.Contains(errOut.String(), "重绑定冲突") {
		t.Fatalf("expected collision: %d %s %s", code, out.String(), errOut.String())
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != initial {
		t.Fatalf("conflict changed config: %v", err)
	}
	args[len(args)-1] = "by-id"
	code = RunWizardCLI(t.Context(), args, strings.NewReader("2\ny\n"), &out, &errOut, "test", deps)
	if code != 0 {
		t.Fatalf("legacy mapping: %d %s %s", code, out.String(), errOut.String())
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Devices[0].Port != "/dev/serial/by-id/old" || cfg.Devices[1].Port != "/dev/serial/by-id/new" || cfg.SIMs[0].LastPort != cfg.Devices[1].Port {
		t.Fatalf("unexpected legacy mapping: %+v %+v", cfg.Devices, cfg.SIMs)
	}
}

func TestRebindRejectsLinkChangeAtConfirmation(t *testing.T) {
	const initial = `
devices: [{port: /dev/ttyUSB0}]
sims: [{id: main, phone_number: "13900012345"}]
mysql: {dsn: smsd@/test}
telegram: {enabled: false}
`
	dir := t.TempDir()
	path, link := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "link")
	tty, other := filepath.Join(dir, "tty1"), filepath.Join(dir, "tty2")
	for name, data := range map[string]string{path: initial, tty: "", other: ""} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(tty, link); err != nil {
		t.Fatal(err)
	}
	deps := &Dependencies{
		DiscoverCandidates: func([]string) []PortCandidate { return []PortCandidate{{Port: tty, ByPath: link}} },
		FetchDaemonDevices: func(context.Context, string) ([]control.DeviceDTO, error) {
			return nil, os.ErrNotExist
		},
		ProbePort: func(context.Context, string, string, string, string) (gammu.ATPortProbeInfo, error) {
			return gammu.ATPortProbeInfo{ATResponsive: true, PhoneNumber: "13900012345"}, nil
		},
	}
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	var out lockedBuffer
	var errOut bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- RunWizardCLI(t.Context(), []string{"-only", "rebind", "-config", path, "-format", "keep"}, r, &out, &errOut, "test", deps)
	}()
	waitForSubstring(t, &out, "确认写入配置文件", 2*time.Second)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "y\n"); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code == 0 || !strings.Contains(errOut.String(), "重新扫描") {
		t.Fatalf("expected changed link rejection: %d %s", code, errOut.String())
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != initial {
		t.Fatalf("replaced config on changed link: %v", err)
	}
}

func TestRebindRequiresUnambiguousIdentityAndLink(t *testing.T) {
	sim := config.SIMProfileConfig{ICCID: "8986000000000000001", PhoneNumber: "13900012345"}
	weak := ScannedPort{Port: "weak", ATResponsive: true, PhoneNumber: sim.PhoneNumber}
	strong := ScannedPort{Port: "strong", ATResponsive: true, ICCID: sim.ICCID, ByPath: "/dev/serial/by-path/right"}
	conflict := weak
	conflict.ICCID = "8986000000000000002"
	if got, _ := matchingSIMPorts(sim, []ScannedPort{conflict}, nil); len(got) != 0 {
		t.Fatal("number overrode a conflicting ICCID")
	}
	for _, ports := range [][]ScannedPort{{weak, strong}, {strong, weak}} {
		if got, _ := matchingSIMPorts(sim, ports, nil); len(got) != 1 || got[0].Port != strong.Port {
			t.Fatalf("ICCID should win: %v", got)
		}
	}
	other := strong
	other.Port, other.ByPath = "other", "/dev/serial/by-path/other"
	p := newPrompter(strings.NewReader("\n"), io.Discard, 0, nil)
	defer p.close()
	if _, link, err := chooseATPort(p, []ScannedPort{strong, other}, "old", "by-path"); err != nil || link != "" {
		t.Fatal("accepted ambiguous identity")
	}
	if _, err := rebindLink(strong, "/dev/serial/by-id/original", "keep"); err == nil {
		t.Fatal("silently changed link format")
	}
}

func TestChooseATPortAfterUSBMove(t *testing.T) {
	ports := []ScannedPort{
		{Port: "tty2", ByPath: "/dev/serial/by-path/pci-usb-0:5:1.2-port0", ByIDPath: "/dev/serial/by-id/modem-if02-port0"},
		{Port: "tty3", ByPath: "/dev/serial/by-path/pci-usb-0:5:1.10-port0", ByIDPath: "/dev/serial/by-id/modem-if0a-port0"},
	}
	for _, tc := range []struct{ old, format, input, want string }{
		{"/dev/serial/by-path/pci-usb-0:3:1.10-port0", "keep", "", "tty3"},
		{"/dev/serial/by-id/old-if0a-port0", "by-path", "", "tty3"},
		{"/dev/serial/by-path/pci-usb-0:3:1.2-port0", "by-id", "", "tty2"},
		{"missing", "by-path", "invalid\n3\n2\n", "tty3"},
		{"missing", "by-path", "\n", ""},
	} {
		p := newPrompter(strings.NewReader(tc.input), io.Discard, 0, nil)
		got, _, err := chooseATPort(p, ports, tc.old, tc.format)
		p.close()
		if err != nil || got.Port != tc.want {
			t.Fatalf("%+v: got %s, %v", tc, got.Port, err)
		}
	}
}
