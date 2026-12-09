//go:build linux && cgo

package gammu

/*
#cgo pkg-config: gammu
#include "cgo_bridge.h"
#include <stdlib.h>
*/
import "C"

import (
	"sync"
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

// Open allocates a dedicated GSM_StateMachine and initializes the TTY connection.
func (f *LibGammuFactory) Open(opts OpenOptions) (Modem, error) {
	InitGlobal()

	cDevice := C.CString(opts.Port)
	defer C.free(unsafe.Pointer(cDevice))

	cConn := C.CString(opts.Connection)
	defer C.free(unsafe.Pointer(cConn))

	cModel := C.CString(opts.Model)
	defer C.free(unsafe.Pointer(cModel))

	debugFlag := C.int(0)
	if opts.Debug {
		debugFlag = 1
	}

	var sm *C.GSM_StateMachine
	errCode := C.gammu_go_open(cDevice, cConn, cModel, debugFlag, &sm)
	if errCode != C.ERR_NONE {
		return nil, wrapGammuError("open", errCode)
	}

	return &cgoModem{sm: sm}, nil
}

type cgoModem struct {
	sm *C.GSM_StateMachine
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

	return DeviceInfo{
		IMEI:    C.GoString(&cInfo.imei[0]),
		IMSI:    C.GoString(&cInfo.imsi[0]),
		NetCode: C.GoString(&cInfo.net_code[0]),
		NetName: C.GoString(&cInfo.net_name[0]),
		Battery: int(cInfo.battery_percent),
		Signal:  int(cInfo.signal_percent),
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
				} else {
					recvTime = time.Now()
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
