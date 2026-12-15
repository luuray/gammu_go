package worker

import "github.com/luuray/gammu_go/internal/config"

// USBSlot distinguishes the card to find from evidence read during this scan.
// An owned node must never be opened a second time, even if the read failed.
type USBSlot struct {
	Device        config.DeviceConfig
	ExpectedICCID string
	OwnedNode     *NodeIdentity
	LiveICCID     string
}

// USBBinding describes one slot after a scan. A skipped slot keeps its old path.
type USBBinding struct {
	ICCID   string `json:"iccid,omitempty"`
	OldPort string `json:"old_port"`
	Port    string `json:"port"`
	Skipped string `json:"skipped,omitempty"`
}
