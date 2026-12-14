//go:build !linux || !cgo

package gammu

import (
	"context"
	"fmt"
)

// InitGlobal is a no-op on non-Linux or non-CGo builds.
func InitGlobal() {}

type stubFactory struct{}

// NewFactory returns a stub ModemFactory on non-Linux or non-CGo builds.
func NewFactory() ModemFactory {
	return &stubFactory{}
}

// ProbeATPort is only available on Linux CGo builds.
func ProbeATPort(_ context.Context, port, _, _, _ string) (ATPortProbeInfo, error) {
	return ATPortProbeInfo{}, fmt.Errorf("AT serial port probing is only available on linux with CGO_ENABLED=1 (port=%s)", port)
}

func (s *stubFactory) Open(opts OpenOptions) (Modem, error) {
	return nil, &ModemError{
		Op:       "open",
		Message:  fmt.Sprintf("libgammu CGo backend is only available on linux with CGO_ENABLED=1 (port=%s)", opts.Port),
		Category: ErrCategoryDisconnect,
	}
}
