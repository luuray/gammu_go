//go:build linux && cgo

package gammu

/*
#cgo pkg-config: gammu
#include "cgo_bridge.h"
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var globalInitOnce sync.Once

// InitGlobal initializes libgammu global locales once on startup.
func InitGlobal() {
	globalInitOnce.Do(func() {
		C.gammu_go_global_init()
	})
}

// LibGammuFactory opens real libgammu state machines over Linux TTY serial devices.
type LibGammuFactory struct{}

// NewFactory returns the platform-native libgammu ModemFactory.
func NewFactory() ModemFactory {
	InitGlobal()
	return &LibGammuFactory{}
}

type cgoSerialATExecutor struct {
	fd       C.int
	ctx      context.Context
	cancelFD C.int
}

func serialExecutor(ctx context.Context, fd C.int) (*cgoSerialATExecutor, func(), error) {
	exec := &cgoSerialATExecutor{fd: fd, ctx: ctx, cancelFD: -1}
	if ctx.Done() == nil {
		return exec, func() {}, nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	exec.cancelFD = C.int(r.Fd())
	stop := context.AfterFunc(ctx, func() { w.Close() })
	return exec, func() {
		if stop() {
			w.Close()
		}
		r.Close()
	}, nil
}

func (e *cgoSerialATExecutor) ExecAT(cmd string, timeout time.Duration) (string, error) {
	if err := e.ctx.Err(); err != nil {
		return "", err
	}
	cCmd := C.CString(cmd)
	defer C.free(unsafe.Pointer(cCmd))

	timeoutMs := int(timeout.Milliseconds())
	if timeoutMs <= 0 {
		timeoutMs = 800
	}

	var buf [4096]C.char
	n := C.gammu_go_serial_exec_at(e.fd, e.cancelFD, cCmd, C.int(timeoutMs), &buf[0], C.size_t(len(buf)))
	if err := e.ctx.Err(); err != nil {
		return "", err
	}
	if n < 0 {
		return "", fmt.Errorf("serial AT exec %q failed", cmd)
	}
	return C.GoStringN(&buf[0], n), nil
}

// ProbeATPort opens a Linux TTY device briefly via POSIX termios, probes AT responsiveness,
// modem model/IMEI, SIM state, ICCID, and MSISDN, and closes the file descriptor immediately.
func ProbeATPort(ctx context.Context, port, connection, iccidATCmd, numberATCmd string) (ATPortProbeInfo, error) {
	if err := ctx.Err(); err != nil {
		return ATPortProbeInfo{}, err
	}
	baud := ParseBaudFromConnection(connection)
	if baud <= 0 {
		baud = 115200
	}

	cDevice := C.CString(port)
	defer C.free(unsafe.Pointer(cDevice))

	fd, errno := C.gammu_go_serial_open(cDevice, C.int(baud))
	if fd < 0 {
		if errors.Is(errno, syscall.EACCES) || errors.Is(errno, syscall.EPERM) {
			return ATPortProbeInfo{}, fmt.Errorf("打开串口 %s 权限不足（请使用 sudo 或将当前用户加入 dialout 组）: %w", port, errno)
		}
		if errno != nil && errno != syscall.Errno(0) {
			return ATPortProbeInfo{}, fmt.Errorf("打开串口 %s 失败: %w", port, errno)
		}
		return ATPortProbeInfo{}, fmt.Errorf("打开串口 %s 失败", port)
	}
	defer C.gammu_go_serial_close(fd)

	exec, closeExec, err := serialExecutor(ctx, fd)
	if err != nil {
		return ATPortProbeInfo{}, err
	}
	defer closeExec()
	info := ProbeATModem(exec, iccidATCmd, numberATCmd)
	return info, ctx.Err()
}

// Open obtains a verification descriptor before libgammu requests TIOCEXCL.
// Both descriptors belong to the same worker and must never be used concurrently.
func (f *LibGammuFactory) Open(opts OpenOptions) (Modem, error) {
	InitGlobal()

	cDevice := C.CString(opts.Port)
	defer C.free(unsafe.Pointer(cDevice))

	cConn := C.CString(opts.Connection)
	defer C.free(unsafe.Pointer(cConn))

	cModel := C.CString(opts.Model)
	defer C.free(unsafe.Pointer(cModel))

	// Phase 1: Best-effort AT probe for SIM ICCID & MSISDN before handing the TTY to libgammu.
	var simIdent SIMIdentity
	fd := C.int(-1)
	if baud := ParseBaudFromConnection(opts.Connection); baud > 0 {
		fd = C.gammu_go_serial_open(cDevice, C.int(baud))
		if fd >= 0 {
			exec := &cgoSerialATExecutor{fd: fd, ctx: context.Background(), cancelFD: -1}
			simIdent = ProbeSIMIdentity(exec, opts.ICCIDATCmd, opts.NumberATCmd)
		}
	}

	debugFlag := C.int(0)
	if opts.Debug {
		debugFlag = 1
	}

	var sm *C.GSM_StateMachine
	errCode := C.gammu_go_open(cDevice, cConn, cModel, debugFlag, &sm)
	if errCode != C.ERR_NONE {
		C.gammu_go_serial_close(fd)
		return nil, wrapGammuError("open", errCode)
	}

	return &cgoModem{
		sm:       sm,
		simIdent: simIdent,
		probeFD:  fd,
		opts:     opts,
	}, nil
}

type cgoModem struct {
	sm       *C.GSM_StateMachine
	simIdent SIMIdentity
	probeFD  C.int
	opts     OpenOptions
}

func (m *cgoModem) ReadSIMIdentity(ctx context.Context) (SIMIdentity, error) {
	return m.readSIMIdentity(ctx, false)
}

func (m *cgoModem) ReadFullSIMIdentity(ctx context.Context) (SIMIdentity, error) {
	return m.readSIMIdentity(ctx, true)
}

func (m *cgoModem) readSIMIdentity(ctx context.Context, full bool) (SIMIdentity, error) {
	var live SIMIdentity
	if m.sm == nil {
		return live, errors.New("modem already closed")
	}
	if m.probeFD >= 0 {
		exec, release, err := serialExecutor(ctx, m.probeFD)
		if err != nil {
			return live, err
		}
		defer release()
		if !full && m.simIdent.ICCID != "" {
			live.ICCID = queryICCID(exec, m.opts.ICCIDATCmd)
			return live, ctx.Err()
		}
		live = ProbeSIMIdentity(exec, m.opts.ICCIDATCmd, m.opts.NumberATCmd)
	}
	if live.PhoneNumber == "" && ctx.Err() == nil {
		// MEM_ON fallback: use only the freshly read number, not m.simIdent.
		var info C.gammu_device_info_t
		if code := C.gammu_go_read_info(m.sm, &info); code != C.ERR_NONE {
			if full && live.ICCID != "" {
				return live, ctx.Err()
			}
			return live, wrapGammuError("read_sim", code)
		}
		live.PhoneNumber = C.GoString(&info.phone_number[0])
	}
	return live, ctx.Err()
}

func (m *cgoModem) ReadDeviceInfo() (DeviceInfo, error) {
	if m.sm == nil {
		return DeviceInfo{}, &ModemError{
			Op:       "read_info",
			Message:  "modem already closed",
			Category: ErrCategoryDisconnect,
		}
	}

	var cInfo C.gammu_device_info_t
	errCode := C.gammu_go_read_info(m.sm, &cInfo)
	if errCode != C.ERR_NONE {
		return DeviceInfo{}, wrapGammuError("read_info", errCode)
	}

	phoneNum := m.simIdent.PhoneNumber
	if phoneNum == "" {
		phoneNum = C.GoString(&cInfo.phone_number[0])
	}

	return DeviceInfo{
		IMEI:        C.GoString(&cInfo.imei[0]),
		IMSI:        C.GoString(&cInfo.imsi[0]),
		ICCID:       m.simIdent.ICCID,
		PhoneNumber: phoneNum,
		NetCode:     C.GoString(&cInfo.net_code[0]),
		NetName:     C.GoString(&cInfo.net_name[0]),
		Battery:     int(cInfo.battery_percent),
		Signal:      int(cInfo.signal_percent),
	}, nil
}

func (m *cgoModem) PollSMSGroups() ([]LinkedSMSGroup, error) {
	if m.sm == nil {
		return nil, &ModemError{
			Op:       "poll_sms",
			Message:  "modem already closed",
			Category: ErrCategoryDisconnect,
		}
	}

	var batch C.gammu_sms_batch_t
	errCode := C.gammu_go_poll_sms(m.sm, &batch)
	if errCode != C.ERR_NONE {
		return nil, wrapGammuError("poll_sms", errCode)
	}
	defer C.gammu_go_free_sms_batch(&batch)

	if batch.group_count <= 0 || batch.groups == nil {
		return nil, nil
	}

	cGroups := unsafe.Slice(batch.groups, int(batch.group_count))
	groups := make([]LinkedSMSGroup, 0, len(cGroups))

	for i := range cGroups {
		cg := &cGroups[i]
		grp := LinkedSMSGroup{}
		if cg.decoded_text != nil {
			grp.DecodedText = C.GoString(cg.decoded_text)
		}
		if cg.part_count > 0 && cg.parts != nil {
			cParts := unsafe.Slice(cg.parts, int(cg.part_count))
			grp.Parts = make([]RawSMSPart, 0, len(cParts))
			for j := range cParts {
				cp := &cParts[j]
				var recvTime time.Time
				if cp.year >= 2000 && cp.month >= 1 && cp.month <= 12 && cp.day >= 1 && cp.day <= 31 {
					recvTime = time.Date(
						int(cp.year),
						time.Month(cp.month),
						int(cp.day),
						int(cp.hour),
						int(cp.minute),
						int(cp.second),
						0,
						time.Local,
					)
				}

				part := RawSMSPart{
					Location:      int(cp.location),
					Folder:        int(cp.folder),
					ReceivingTime: recvTime,
					Coding:        C.GoString(&cp.coding[0]),
					Class:         int(cp.sms_class),
					HasUDH:        cp.has_udh != 0,
					UDHRef:        int(cp.udh_ref),
					PartNumber:    int(cp.part_number),
					AllParts:      int(cp.all_parts),
				}
				if cp.sender != nil {
					part.SenderNumber = C.GoString(cp.sender)
				}
				if cp.smsc != nil {
					part.SMSCNumber = C.GoString(cp.smsc)
				}
				if cp.text != nil {
					part.Text = C.GoString(cp.text)
				}
				if cp.udh_len > 0 {
					part.UDH = C.GoBytes(unsafe.Pointer(&cp.udh[0]), cp.udh_len)
				}
				grp.Parts = append(grp.Parts, part)
			}
		}
		groups = append(groups, grp)
	}

	return groups, nil
}

func (m *cgoModem) DeleteSMSLocation(location int) error {
	if m.sm == nil {
		return &ModemError{
			Op:       "delete_sms",
			Message:  "modem already closed",
			Category: ErrCategoryDisconnect,
		}
	}
	errCode := C.gammu_go_delete_sms(m.sm, C.int(location))
	if errCode != C.ERR_NONE {
		return wrapGammuError("delete_sms", errCode)
	}
	return nil
}

func (m *cgoModem) SendSMS(recipient, text string, partTimeout time.Duration) (SendSMSResult, error) {
	if m.sm == nil {
		return SendSMSResult{}, &ModemError{
			Op:       "send_sms",
			Message:  "modem already closed",
			Category: ErrCategoryDisconnect,
		}
	}

	cRecipient := C.CString(recipient)
	defer C.free(unsafe.Pointer(cRecipient))

	cText := C.CString(text)
	defer C.free(unsafe.Pointer(cText))

	timeoutSec := int(partTimeout.Seconds())
	if timeoutSec <= 0 {
		timeoutSec = 30
	}

	var outParts C.int
	var outMR C.int
	errCode := C.gammu_go_send_sms(m.sm, cRecipient, cText, C.int(timeoutSec), &outParts, &outMR)
	if errCode != C.ERR_NONE {
		return SendSMSResult{}, wrapGammuError("send_sms", errCode)
	}

	return SendSMSResult{
		PartsCount: int(outParts),
		MessageRef: int(outMR),
	}, nil
}

func (m *cgoModem) Close() error {
	if m.sm != nil {
		C.gammu_go_serial_close(m.probeFD)
		m.probeFD = -1
		C.gammu_go_close(m.sm)
		m.sm = nil
	}
	return nil
}

func wrapGammuError(op string, code C.GSM_Error) error {
	cat := ErrCategoryTransient
	if C.gammu_go_is_disconnect_error(code) != 0 {
		cat = ErrCategoryDisconnect
	}
	return &ModemError{
		Op:       op,
		Code:     int(code),
		Message:  C.GoString(C.gammu_go_error_string(code)),
		Category: cat,
	}
}
