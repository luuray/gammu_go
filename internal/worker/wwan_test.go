package worker

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
)

func TestDisableWWANUSBIsolation(t *testing.T) {
	for _, tty := range []string{"ttyUSB2", "ttyACM0"} {
		t.Run(tty, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			write := func(path, data string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			link := func(target, path string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			check := func(dir, want string) {
				t.Helper()
				data, err := os.ReadFile(dir + "/authorized")
				if err != nil || string(data) != want+"\n" {
					t.Fatalf("%s: authorized=%q, want %s, err=%v", dir, data, want, err)
				}
			}
			usb := root + "/sys/devices/usb1/1-3/1-3.2"
			addInterface := func(path, driver string) string {
				write(path+"/authorized", "1\n")
				link("../../../../bus/usb/drivers/"+driver, path+"/driver")
				return path
			}
			write(usb+"/authorized", "1\n")
			serial := addInterface(usb+"/1-3.2:1.2", "option")
			write(serial+"/bInterfaceNumber", "02\n")
			otherSerial := addInterface(usb+"/1-3.2:1.3", "cdc_acm")
			network := addInterface(usb+"/1-3.2:1.4", "qmi_wwan")
			otherModem := addInterface(filepath.Dir(usb)+"/1-3.1/1-3.1:1.4", "qmi_wwan")
			device := serial
			if tty == "ttyUSB2" {
				device += "/" + tty
				if err := os.Mkdir(device, 0755); err != nil {
					t.Fatal(err)
				}
			}
			link(device, root+"/sys/class/tty/"+tty+"/device")
			port := root + "/dev/serial/by-path/modem"
			write(root+"/dev/"+tty, "")
			link("../../"+tty, port)
			node, err := DefaultNodeInspector(port)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := disableWWAN(root, port, NodeIdentity{}); err == nil {
				t.Fatal("accepted a stale TTY identity")
			}
			check(network, "1")
			disabled, err := disableWWAN(root, port, node)
			if err != nil || len(disabled) != 1 {
				t.Fatalf("disabled=%v err=%v", disabled, err)
			}
			check(network, "0")
			// Linux releases the driver link on deauthorization. A later
			// heartbeat should pick up a newly bound interface instead.
			if err := os.Remove(network + "/driver"); err != nil {
				t.Fatal(err)
			}
			late := addInterface(usb+"/1-3.2:1.5", "cdc_mbim")
			unknown := addInterface(usb+"/1-3.2:1.6", "vendor_net")
			write(unknown+"/net/wwan0/ifindex", "3")
			link("../../../../bus/usb/drivers/cdc_ncm", usb+"/1-3.2:1.1/driver")
			disabled, err = disableWWAN(root, port, node)
			if len(disabled) != 1 || err == nil || !strings.Contains(err.Error(), "vendor_net") || !strings.Contains(err.Error(), "cdc_ncm") {
				t.Fatalf("partial result: disabled=%v err=%v", disabled, err)
			}
			check(late, "0")
			for _, dir := range []string{usb, serial, otherSerial, otherModem, unknown} {
				check(dir, "1")
			}
		})
	}
}

func TestWWANFailureDoesNotInterruptSMS(t *testing.T) {
	cfg, err := config.Parse([]byte(`
devices:
  - port: missing-first
  - port: missing-second
    disable_wwan: true
mysql: {dsn: "user@tcp(localhost)/test"}
telegram: {enabled: false}
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range cfg.Devices {
		var logs bytes.Buffer
		factory := &mockFactory{openFn: func(gammu.OpenOptions) (gammu.Modem, error) {
			return &mockModem{}, nil
		}}
		w := NewDeviceWorker(device, factory, newMemStore(), slog.New(slog.NewTextHandler(&logs, nil)),
			WorkerOptions{NodeInspector: func(string) (NodeIdentity, error) { return NodeIdentity{Ino: 1}, nil }})
		if err := w.tryConnect(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.heartbeatOnce(t.Context())
		wantWarnings := 0
		if device.Port == "missing-second" {
			wantWarnings = 1
		}
		if w.Snapshot().State != StateOnline || strings.Count(logs.String(), "disable_wwan failed") != wantWarnings {
			t.Fatalf("unexpected status or WWAN warnings for %s: %s", device.Port, logs.String())
		}
		w.shutdownModem()
	}
}
