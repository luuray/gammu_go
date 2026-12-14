package wizard

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
)

func TestMixedDeviceProbeSettings(t *testing.T) {
	cfg := &config.Config{Devices: []config.DeviceConfig{
		{Port: "tty1", Connection: "at9600", ICCIDATCmd: "AT+ONE"},
		{Port: "tty2", Connection: "at19200", NumberATCmd: "AT+TWO"},
	}}
	deps := Dependencies{
		DiscoverCandidates: func([]string) []PortCandidate {
			return []PortCandidate{{Port: "tty2"}, {Port: "tty1"}}
		},
		ProbePort: func(_ context.Context, port, conn, iccid, number string) (gammu.ATPortProbeInfo, error) {
			if port == "tty1" && conn == "at9600" && iccid == "AT+ONE" && number == "" {
				return gammu.ATPortProbeInfo{ATResponsive: true, ICCID: "8986000000000000001"}, nil
			}
			if port == "tty2" && conn == "at19200" && iccid == "" && number == "AT+TWO" {
				return gammu.ATPortProbeInfo{ATResponsive: true, ICCID: "8986000000000000002"}, nil
			}
			t.Fatalf("wrong settings: %s %s %s %s", port, conn, iccid, number)
			return gammu.ATPortProbeInfo{}, nil
		},
	}
	p := newPrompter(strings.NewReader("\n\n"), io.Discard, 0, nil)
	defer p.close()
	_, _, err := runDeviceScanAndSelect(t.Context(), p, io.Discard, cfg, "", "", deps)
	if err != nil || len(cfg.Devices) != 2 || cfg.Devices[0].Connection != "at19200" || cfg.Devices[0].ICCIDATCmd != "" ||
		cfg.Devices[1].Connection != "at9600" || cfg.Devices[1].NumberATCmd != "" {
		t.Fatalf("mixed settings lost: %+v %v", cfg.Devices, err)
	}
}

func TestProbeMovedModemAndExplicitOverride(t *testing.T) {
	opts := ScanOptions{
		Devices:   []config.DeviceConfig{{Port: "old", Connection: "at9600", ICCIDATCmd: "AT+CUSTOM"}},
		OnlyPorts: []string{"new"},
	}
	var attempts []string
	deps := Dependencies{ProbePort: func(_ context.Context, port, conn, iccid, number string) (gammu.ATPortProbeInfo, error) {
		attempts = append(attempts, conn+":"+iccid)
		if conn == "at9600" && iccid == "AT+CUSTOM" {
			return gammu.ATPortProbeInfo{ATResponsive: true, ICCID: "8986000000000000003"}, nil
		}
		return gammu.ATPortProbeInfo{}, nil
	}}
	ports, _ := ScanPorts(t.Context(), opts, deps)
	if len(ports) != 1 || ports[0].ICCID == "" || strings.Join(attempts, ",") != "at115200:,at9600:AT+CUSTOM" {
		t.Fatalf("moved modem: %+v %v", ports, attempts)
	}
	opts.OnlyPorts = []string{"old"}
	opts.Connection, opts.ICCIDATCmd = "at57600", "AT+OVERRIDE"
	attempts = nil
	ScanPorts(t.Context(), opts, deps)
	if strings.Join(attempts, ",") != "at57600:AT+OVERRIDE" {
		t.Fatalf("explicit override ignored: %v", attempts)
	}
}
