package gammu

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrorCategory classifies libgammu / modem errors for disconnect and retry decisions.
type ErrorCategory int

const (
	ErrCategoryTransient ErrorCategory = iota
	ErrCategoryDisconnect
)

// ModemError wraps a libgammu error code with its disconnect classification.
type ModemError struct {
	Op       string
	Code     int
	Message  string
	Category ErrorCategory
}

func (e *ModemError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("gammu %s failed (code=%d): %s", e.Op, e.Code, e.Message)
	}
	return fmt.Sprintf("gammu %s failed: %s", e.Op, e.Message)
}

// IsImmediateDisconnect reports whether err indicates the TTY / modem link is broken
// and should be closed and reconnected immediately rather than waiting for retries.
func IsImmediateDisconnect(err error) bool {
	if err == nil {
		return false
	}
	var me *ModemError
	if errors.As(err, &me) {
		return me.Category == ErrCategoryDisconnect
	}
	return false
}

// OpenOptions configures how libgammu opens a TTY serial modem.
type OpenOptions struct {
	Port        string
	Connection  string
	Model       string
	Debug       bool
	ICCIDATCmd  string
	NumberATCmd string
}

// DeviceInfo holds hardware, SIM, and cellular network metrics for Gammu's `phones` table.
type DeviceInfo struct {
	IMEI        string
	IMSI        string
	ICCID       string
	PhoneNumber string
	NetCode     string
	NetName     string
	Battery     int
	Signal      int
}

// RawSMSPart represents one physical PDU slot stored on SIM/modem memory.
type RawSMSPart struct {
	Location      int
	Folder        int
	SenderNumber  string
	SMSCNumber    string
	ReceivingTime time.Time
	Coding        string
	Class         int
	UDH           []byte
	HasUDH        bool
	UDHRef        int
	PartNumber    int
	AllParts      int
	Text          string
}

// LinkedSMSGroup represents one logical SMS (single-part or UDH-linked multipart)
// returned by libgammu's GSM_LinkSMS + GSM_DecodeMultiPartSMS pipeline.
type LinkedSMSGroup struct {
	DecodedText string
	Parts       []RawSMSPart
}

// SendSMSResult reports transmission details returned by libgammu after GSM_SendSMS completes.
type SendSMSResult struct {
	PartsCount int
	MessageRef int
}

// Modem abstracts a single libgammu GSM_StateMachine connection bound to one TTY port.
type Modem interface {
	ReadDeviceInfo() (DeviceInfo, error)
	// ReadSIMIdentity must query the hardware, never the connection snapshot.
	ReadSIMIdentity(ctx context.Context) (SIMIdentity, error)
	// ReadFullSIMIdentity also requests the number when ICCID is available.
	ReadFullSIMIdentity(ctx context.Context) (SIMIdentity, error)
	PollSMSGroups() ([]LinkedSMSGroup, error)
	DeleteSMSLocation(location int) error
	SendSMS(recipient, text string, partTimeout time.Duration) (SendSMSResult, error)
	Close() error
}

// ModemFactory opens new Modem connections.
type ModemFactory interface {
	Open(opts OpenOptions) (Modem, error)
}
