package worker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Recheck on heartbeats because network drivers and udev permissions can
// arrive after the serial port. Network failures must not interrupt SMS.
func (w *DeviceWorker) enforceWWAN() {
	if !w.cfg.DisableWWAN {
		return
	}
	disabled, err := disableWWAN("/", w.cfg.Port, w.connectedNode)
	if len(disabled) > 0 {
		w.logger.Info("disabled USB WWAN interfaces", "interfaces", disabled)
	}
	if err != nil && !w.loggedWWANError {
		w.logger.Warn("disable_wwan failed; continuing SMS service and retrying on heartbeat", "error", err)
	}
	w.loggedWWANError = err != nil
}

// disableWWAN deauthorizes individual Linux USB network interfaces. Never
// write the device's own authorized attribute: that would drop every TTY.
func disableWWAN(root, port string, connected NodeIdentity) ([]string, error) {
	tty, err := filepath.EvalSymlinks(port)
	if err != nil {
		return nil, err
	}
	if filepath.Dir(tty) != filepath.Join(root, "dev") {
		return nil, fmt.Errorf("unexpected TTY path %q", tty)
	}
	path, err := filepath.EvalSymlinks(filepath.Join(root, "sys/class/tty", filepath.Base(tty), "device"))
	if err != nil {
		return nil, err
	}
	// ttyACM points directly to the interface; ttyUSB has an extra
	// usb-serial port directory beneath it. Stop before reaching the hub.
	if filepath.Base(path) == filepath.Base(tty) {
		path = filepath.Dir(path)
	}
	serial := filepath.Base(path)
	prefix := filepath.Base(filepath.Dir(path)) + ":"
	if !strings.HasPrefix(serial, prefix) {
		return nil, fmt.Errorf("%s is not a USB serial interface", tty)
	}
	if _, err := os.Stat(filepath.Join(path, "bInterfaceNumber")); err != nil {
		return nil, err
	}

	// Pin the physical device before rechecking the serial node. If the
	// modem is unplugged, writes must not follow a replacement at this path.
	dev, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer dev.Close()
	if current, err := DefaultNodeInspector(tty); err != nil || current != connected {
		return nil, errors.New("TTY changed during WWAN discovery")
	}
	entries, err := fs.ReadDir(dev.FS(), ".")
	if err != nil {
		return nil, err
	}
	var disabled []string
	var failures []error
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || name == serial || !strings.HasPrefix(name, prefix) {
			continue
		}
		driver, err := dev.Readlink(name + "/driver")
		if errors.Is(err, fs.ErrNotExist) {
			continue // unbound, including previously disabled interfaces
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		driver = filepath.Base(driver)
		switch driver {
		case "qmi_wwan", "qmi_wwan_q", "GobiNet", "sierra_net", "cdc_mbim",
			"cdc_ncm", "huawei_cdc_ncm", "cdc_ether", "rndis_host":
			if err := deauthorizeInterface(dev, name); err != nil {
				failures = append(failures, fmt.Errorf("%s (%s): %w", name, driver, err))
			} else {
				disabled = append(disabled, name+" ("+driver+")")
			}
		default:
			if _, err := dev.Stat(name + "/net"); err == nil {
				failures = append(failures, fmt.Errorf("%s: unsupported network driver %s", name, driver))
			}
		}
	}
	return disabled, errors.Join(failures...)
}

func deauthorizeInterface(dev *os.Root, name string) error {
	f, err := dev.OpenFile(name+"/authorized", os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString("0\n")
	return err
}
