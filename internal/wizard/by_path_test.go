package wizard

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/control"
	"github.com/luuray/gammu_go/internal/gammu"
)

func TestSerialByPathDiscovery(t *testing.T) {
	dev, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ttyUSB2", "ttyUSB10", "ttyOther"} {
		if err := os.WriteFile(filepath.Join(dev, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(name, target string) string {
		t.Helper()
		path := filepath.Join(dev, "serial", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../"+target, path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	tty := filepath.Join(dev, "ttyUSB2")
	id := link("by-id/usb-modem", "ttyUSB2")
	path := link("by-path/pci-usb-0:2:1.0-port0", "ttyUSB2")
	alternate := link("by-path/pci-usbv2-0:2:1.0-port0", "ttyUSB2")
	other := link("by-path/platform-uart", "ttyOther")
	link("by-path/broken", "missing")

	got := serialCandidates(dev, nil, false)
	if len(got) != 3 || got[0].ByPath != other || got[1] != (PortCandidate{Port: tty, ByIDPath: id, ByPath: path}) || got[2].ByPath != "" {
		t.Fatalf("unexpected discovery: %+v", got)
	}
	got = serialCandidates(dev, []string{alternate, tty, id}, false)
	if len(got) != 3 || got[1].ByPath != alternate {
		t.Fatalf("configured by-path variant not retained: %+v", got)
	}

	probes := 0
	results, _ := ScanPorts(t.Context(), ScanOptions{OnlyPorts: []string{path, tty, id}}, Dependencies{
		ProbePort: func(context.Context, string, string, string, string) (gammu.ATPortProbeInfo, error) {
			probes++
			return gammu.ATPortProbeInfo{}, nil
		},
	})
	if probes != 1 || len(results) != 1 || results[0].Port != path {
		t.Fatalf("explicit aliases: %d probes, %+v", probes, results)
	}

	deps := &Dependencies{
		DiscoverCandidates: func(extra []string) []PortCandidate { return serialCandidates(dev, extra, false) },
		FetchDaemonDevices: func(context.Context, string) ([]control.DeviceDTO, error) {
			return []control.DeviceDTO{{Port: alternate, State: "online"}}, nil
		},
		ProbePort: func(_ context.Context, port, _, _, _ string) (gammu.ATPortProbeInfo, error) {
			if port == tty {
				t.Fatal("probed a port already open via by-path")
			}
			return gammu.ATPortProbeInfo{}, nil
		},
	}
	var out bytes.Buffer
	code := RunScanCLI(t.Context(), []string{"-json", "-socket", "mock"}, &out, io.Discard, deps)
	if code != 0 || !strings.Contains(out.String(), `"by_path": "`+alternate+`"`) {
		t.Fatalf("scan -json returned %d: %s", code, out.String())
	}
}

func TestWizardByPathSelection(t *testing.T) {
	tty := filepath.Join(t.TempDir(), "ttyUSB0")
	if err := os.WriteFile(tty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(tty), "pci-usb-0:2:1.0-port0")
	if err := os.Symlink(tty, path); err != nil {
		t.Fatal(err)
	}
	const id = "/dev/serial/by-id/usb-modem"
	const iccid = "89860012345678900001"
	deps := Dependencies{
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{{Port: tty, ByPath: path, ByIDPath: id}, {Port: "/dev/ttyUSB1"}}
		},
		ProbePort: func(context.Context, string, string, string, string) (gammu.ATPortProbeInfo, error) {
			return gammu.ATPortProbeInfo{ATResponsive: true, ICCID: iccid}, nil
		},
	}
	for _, tc := range []struct {
		name, existing, input, want string
	}{
		{"prefer physical port", tty, "1,2\nby-path\n", path},
		{"keep configured path", path, "1,2\n\n", path},
		{"explicit link and duplicate index", tty, path + ",1,2\n", path},
		{"prefer serial number", path, "1,2\nby-id\n", id},
		{"switch to tty", path, "1,2\ntty\n", tty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Devices: []config.DeviceConfig{{Port: tc.existing, Label: "slot"}}}
			var out bytes.Buffer
			p := newPrompter(strings.NewReader("\n"+tc.input), &out, 0, nil)
			defer p.close()
			selected, _, err := runDeviceScanAndSelect(t.Context(), p, &out, cfg, "", "", deps)
			if err != nil || !strings.Contains(out.String(), path) {
				t.Fatalf("wizard: %v\n%s", err, out.String())
			}
			if len(cfg.Devices) != 2 || cfg.Devices[0].Port != tc.want || cfg.Devices[0].Label != "slot" || cfg.Devices[1].Port != "/dev/ttyUSB1" {
				t.Fatalf("unexpected devices: %+v", cfg.Devices)
			}
			if len(selected) != 2 || selected[0].ICCID != iccid || selected[0].Port != tc.want {
				t.Fatalf("unexpected SIM selection: %+v", selected)
			}
		})
	}
}
