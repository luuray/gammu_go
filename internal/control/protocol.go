package control

import (
	"os"
	"path/filepath"
	"time"
)

const (
	// DefaultSystemSocketPath is the standard Linux systemd RuntimeDirectory socket path.
	DefaultSystemSocketPath = "/run/gammu-smsd-go/gammu-smsd-go.sock"
)

// FallbackTempSocketPath returns the temp-dir socket path used when running non-root outside systemd.
func FallbackTempSocketPath() string {
	return filepath.Join(os.TempDir(), "gammu-smsd-go.sock")
}

// StatusResponse is returned by GET /v1/status.
type StatusResponse struct {
	Version          string         `json:"version"`
	PID              int            `json:"pid"`
	StartedAt        time.Time      `json:"started_at"`
	UptimeSeconds    int64          `json:"uptime_seconds"`
	SocketPath       string         `json:"socket_path"`
	InboxStorageMode string         `json:"inbox_storage_mode"`
	Database         DBStatusDTO    `json:"database"`
	Queue            QueueStatusDTO `json:"queue"`
	OnlineDevices    int            `json:"online_devices"`
	TotalDevices     int            `json:"total_devices"`
	Devices          []DeviceDTO    `json:"devices"`
}

// DBStatusDTO represents live MySQL connection health.
type DBStatusDTO struct {
	Online         bool   `json:"online"`
	Migrated       bool   `json:"migrated"`
	ReconnectCount int    `json:"reconnect_count"`
	LastError      string `json:"last_error,omitempty"`
}

// QueueStatusDTO summarizes Telegram notification queue counts.
type QueueStatusDTO struct {
	Pending    int    `json:"pending"`
	Sent       int    `json:"sent"`
	Failed     int    `json:"failed"`
	QueryError string `json:"query_error,omitempty"`
}

// DeviceDTO describes the live mapping between a physical TTY port and its currently mounted SIM card.
type DeviceDTO struct {
	Port             string     `json:"port"`
	SlotID           string     `json:"slot_id"`
	State            string     `json:"state"`
	SIMID            string     `json:"sim_id"`
	Label            string     `json:"label"`
	PrimaryAlias     string     `json:"primary_alias"`
	Aliases          []string   `json:"aliases,omitempty"`
	PhoneNumber      string     `json:"phone_number,omitempty"`
	ICCID            string     `json:"iccid,omitempty"`
	IMEI             string     `json:"imei,omitempty"`
	NetName          string     `json:"net_name,omitempty"`
	Signal           int        `json:"signal"`
	ConnectedSince   *time.Time `json:"connected_since,omitempty"`
	UptimeSeconds    int64      `json:"uptime_seconds,omitempty"`
	ReconnectCount   int        `json:"reconnect_count"`
	PendingMultipart int        `json:"pending_multipart"`
	LastError        string     `json:"last_error,omitempty"`
}

// SendRequest is the JSON payload for POST /v1/send.
type SendRequest struct {
	Selector  string `json:"selector"`
	Recipient string `json:"recipient"`
	Text      string `json:"text"`
	CreatorID string `json:"creator_id,omitempty"`
}

// SendResponse is returned by POST /v1/send on successful transmission.
type SendResponse struct {
	PhoneID      string `json:"phone_id"`
	DeviceLabel  string `json:"device_label"`
	PrimaryAlias string `json:"primary_alias"`
	SIMICCID     string `json:"sim_iccid,omitempty"`
	SIMNumber    string `json:"sim_number,omitempty"`
	Port         string `json:"port"`
	Recipient    string `json:"recipient"`
	PartsCount   int    `json:"parts_count"`
	MessageRef   int    `json:"message_ref"`
	DurationMs   int64  `json:"duration_ms"`
}

// AliasRequest is the JSON payload for POST /v1/alias.
type AliasRequest struct {
	Selector string `json:"selector"`
	Alias    string `json:"alias"`
	Label    string `json:"label,omitempty"`
}

// AliasResponse is returned by POST /v1/alias.
type AliasResponse struct {
	EffectiveID  string   `json:"effective_id"`
	Label        string   `json:"label"`
	PrimaryAlias string   `json:"primary_alias"`
	Aliases      []string `json:"aliases,omitempty"`
	PhoneNumber  string   `json:"phone_number,omitempty"`
	ICCID        string   `json:"iccid,omitempty"`
	Port         string   `json:"port,omitempty"`
}

// ErrorResponse is returned on 4xx/5xx API errors.
type ErrorResponse struct {
	Error string `json:"error"`
}
