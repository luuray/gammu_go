//go:build linux && cgo

package gammu

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// Use a private pseudo-terminal so the real libgammu AT driver can run without hardware.
func testTTY(t *testing.T) (*os.File, string) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() })
	var n uint32
	for _, op := range []uintptr{syscall.TIOCSPTLCK, syscall.TIOCGPTN} {
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), op, uintptr(unsafe.Pointer(&n))); e != 0 {
			t.Fatal(e)
		}
	}
	path := fmt.Sprintf("/dev/pts/%d", n)
	slave, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	return master, path
}

func serveAT(master *os.File, response func(string) string) {
	reader := bufio.NewReader(master)
	for {
		line, err := reader.ReadString('\r')
		if err != nil {
			return
		}
		if cmd := strings.TrimSpace(line); cmd != "" {
			fmt.Fprintf(master, "%s\r\r\n%s\r\n", cmd, response(cmd))
		}
	}
}

func testATResponse(cmd string) string {
	const pdu = "00040B912143658709F100004221015100000005E8329BFD06"
	switch cmd {
	case "AT+CGMI", "AT+GMI":
		return "Quectel\r\nOK"
	case "AT+CGMM", "AT+GMM":
		return "EC25\r\nOK"
	case "AT+CGMR", "AT+GMR":
		return "1.0\r\nOK"
	case "AT+CGSN", "AT+GSN":
		return "860000000000001\r\nOK"
	case "AT+CIMI":
		return "460000000000001\r\nOK"
	case "AT+CSQ":
		return "+CSQ: 22,99\r\nOK"
	case "AT+CBC":
		return "+CBC: 0,90,4200\r\nOK"
	case "AT+CSCS=?":
		return "+CSCS: (\"GSM\",\"IRA\",\"UCS2\")\r\nOK"
	case "AT+CSCS?":
		return "+CSCS: \"GSM\"\r\nOK"
	case "AT+CPIN?":
		return "+CPIN: READY\r\nOK"
	case "AT+CPMS=?":
		return "+CPMS: (\"SM\"),(\"SM\"),(\"SM\")\r\nOK"
	case "AT+CPMS?":
		return "+CPMS: \"SM\",2,30,\"SM\",2,30,\"SM\",2,30\r\nOK"
	case "AT+CMGF?":
		return "+CMGF: 0\r\nOK"
	case "AT+CMGF=?":
		return "+CMGF: (0,1)\r\nOK"
	case "AT+ICCID":
		return "+ICCID: 89860000000000000001\r\nOK"
	case "AT+CNUM":
		return "+CNUM: \"\",\"+1234567890\",145\r\nOK"
	case "AT+CMGR=1", "AT+CMGR=3":
		return "+CMGR: 0,,24\r\n" + pdu + "\r\nOK"
	}
	switch {
	case strings.HasPrefix(cmd, "AT+MODE="):
		// The simulated EC25 does not implement proprietary mode switching.
		return "ERROR"
	case strings.HasPrefix(cmd, `AT+CPMS="ME"`), strings.HasSuffix(cmd, "?"):
		return "ERROR"
	case strings.HasPrefix(cmd, "AT+CPMS="):
		return "+CPMS: 2,30,2,30,2,30\r\nOK"
	case strings.HasPrefix(cmd, "AT+CMGL="):
		return "+CMGL: 1,0,,24\r\n" + pdu + "\r\n+CMGL: 3,0,,24\r\n" + pdu + "\r\nOK"
	case strings.HasPrefix(cmd, "AT+CMGR="):
		return "+CMS ERROR: 321"
	}
	return "OK"
}

func TestPollSMSPreservesCursor(t *testing.T) {
	master, path := testTTY(t)
	var swapped atomic.Bool
	go serveAT(master, func(cmd string) string {
		if swapped.Load() && cmd == "AT+ICCID" {
			return "+ICCID: 89860000000000000002\r\nOK"
		}
		if swapped.Load() && cmd == "AT+CNUM" {
			return "+CNUM: \"\",\"+1234567899\",145\r\nOK"
		}
		return testATResponse(cmd)
	})
	modem, err := NewFactory().Open(OpenOptions{Port: path, Connection: "at115200", Model: "at"})
	if err != nil {
		t.Fatal(err)
	}
	defer modem.Close()
	// Match the daemon's initialization order before the first poll.
	info, err := modem.ReadDeviceInfo()
	if err != nil || info.ICCID != "89860000000000000001" || info.IMSI != "460000000000001" {
		t.Fatalf("initial SIM identity: %+v, err=%v", info, err)
	}
	groups, err := modem.PollSMSGroups()
	if err != nil || len(groups) != 2 {
		t.Fatalf("expected two deliveries: %+v, err=%v", groups, err)
	}
	for i, loc := range []int{1, 3} {
		if len(groups[i].Parts) != 1 || groups[i].Parts[0].Location != loc || groups[i].DecodedText != "hello" {
			t.Fatalf("expected hello at slot %d, got %+v", loc, groups[i])
		}
	}
	swapped.Store(true)
	live, err := modem.ReadSIMIdentity(t.Context())
	if err != nil || live.ICCID != "89860000000000000002" {
		t.Fatalf("expected new SIM on the same open modem: %+v, err=%v", live, err)
	}
	live, err = modem.ReadFullSIMIdentity(t.Context())
	if err != nil || live.ICCID != "89860000000000000002" || live.PhoneNumber != "+1234567899" {
		t.Fatalf("expected fresh ICCID and phone number: %+v, err=%v", live, err)
	}
}

func TestProbeCancellationInterruptsSerialRead(t *testing.T) {
	master, path := testTTY(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := ProbeATPort(ctx, path, "at115200", "", "")
		result <- err
	}()
	// Do not respond to the handshake; cancellation must wake the pending read.
	if _, err := bufio.NewReader(master).ReadString('\r'); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("probe returned %v", err)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("probe waited for the AT timeout")
	}
}
