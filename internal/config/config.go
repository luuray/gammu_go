package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	InboxModeMerged   = "merged"
	InboxModeRawParts = "raw_parts"
)

// Config represents the complete runtime configuration for gammu-smsd-go.
type Config struct {
	Log      LogConfig          `yaml:"log"`
	Service  ServiceConfig      `yaml:"service"`
	Devices  []DeviceConfig     `yaml:"devices"`
	SIMs     []SIMProfileConfig `yaml:"sims"`
	MySQL    MySQLConfig        `yaml:"mysql"`
	Telegram TelegramConfig     `yaml:"telegram"`
}

// LogConfig configures structured logging and libgammu debug output.
type LogConfig struct {
	Level      string `yaml:"level"`
	GammuDebug bool   `yaml:"gammu_debug"`
}

// ServiceConfig controls top-level daemon lifecycle parameters.
type ServiceConfig struct {
	// StartupCheckTimeout bounds how long the daemon waits after boot before emitting
	// a consolidated summary / alert for any TTYs that failed initial connection.
	// Workers are never blocked by this timeout and continue reconnecting in the background.
	StartupCheckTimeout time.Duration `yaml:"startup_check_timeout"`
	// ControlSocket specifies the Unix domain socket path exposed for CLI subcommands
	// (status / devices / send / alias). Empty auto-selects /run/gammu-smsd-go/gammu-smsd-go.sock
	// (falling back to /tmp/gammu-smsd-go.sock for non-root dev runs); "none"/"disabled" disables it.
	ControlSocket string `yaml:"control_socket"`
	// ControlSocketMode sets Unix file permissions on the control socket (octal string, default "0660").
	ControlSocketMode string `yaml:"control_socket_mode"`
}

// ParseSocketFileMode parses ControlSocketMode as an octal Unix file mode (e.g. "0660" -> 0o660).
func (s ServiceConfig) ParseSocketFileMode() (os.FileMode, error) {
	raw := strings.TrimSpace(s.ControlSocketMode)
	if raw == "" {
		return 0o660, nil
	}
	cleaned := strings.TrimPrefix(strings.TrimPrefix(raw, "0o"), "0O")
	v, err := strconv.ParseUint(cleaned, 8, 32)
	if err != nil || v == 0 || v > 0o777 {
		return 0, fmt.Errorf("invalid service.control_socket_mode %q (expected octal permissions such as \"0660\")", raw)
	}
	return os.FileMode(v), nil
}

// DeviceConfig defines a single TTY modem monitored by libgammu.
type DeviceConfig struct {
	PhoneID              string        `yaml:"phone_id"`
	Label                string        `yaml:"label"`
	Port                 string        `yaml:"port"`
	Connection           string        `yaml:"connection"`
	Model                string        `yaml:"model"`
	DisableWWAN          bool          `yaml:"disable_wwan"`
	ICCIDATCmd           string        `yaml:"iccid_at_cmd"`
	NumberATCmd          string        `yaml:"number_at_cmd"`
	PollInterval         time.Duration `yaml:"poll_interval"`
	HeartbeatInterval    time.Duration `yaml:"heartbeat_interval"`
	ReconnectBackoff     time.Duration `yaml:"reconnect_backoff"`
	MaxReconnectBackoff  time.Duration `yaml:"max_reconnect_backoff"`
	MaxConsecutiveErrors int           `yaml:"max_consecutive_errors"`
	MultipartTimeout     time.Duration `yaml:"multipart_timeout"`
	SendTimeout          time.Duration `yaml:"send_timeout"`
	DeleteAfterStore     *bool         `yaml:"delete_after_store"`
}

// DeleteAfterStoreEnabled returns whether SMS should be deleted from SIM/modem after MySQL commit.
func (d DeviceConfig) DeleteAfterStoreEnabled() bool {
	if d.DeleteAfterStore == nil {
		return true
	}
	return *d.DeleteAfterStore
}

// MySQLConfig defines MySQL connection and Gammu compatibility options.
type MySQLConfig struct {
	DSN                      string        `yaml:"dsn"`
	MaxOpenConns             int           `yaml:"max_open_conns"`
	MaxIdleConns             int           `yaml:"max_idle_conns"`
	ConnMaxLifetime          time.Duration `yaml:"conn_max_lifetime"`
	ConnMaxIdleTime          time.Duration `yaml:"conn_max_idle_time"`
	ConnectRetries           int           `yaml:"connect_retries"`
	ConnectRetryInterval     time.Duration `yaml:"connect_retry_interval"`
	HealthCheckInterval      time.Duration `yaml:"health_check_interval"`
	OpRetries                int           `yaml:"op_retries"`
	AutoMigrate              *bool         `yaml:"auto_migrate"`
	InboxStorageMode         string        `yaml:"inbox_storage_mode"`
	MarkInboxProcessedOnPush bool          `yaml:"mark_inbox_processed_on_push"`
}

// AutoMigrateEnabled returns whether missing Gammu/queue tables should be created automatically.
func (m MySQLConfig) AutoMigrateEnabled() bool {
	if m.AutoMigrate == nil {
		return true
	}
	return *m.AutoMigrate
}

// TelegramConfig defines Telegram Bot API settings and retry/alert controls.
type TelegramConfig struct {
	Enabled             *bool         `yaml:"enabled"`
	BotToken            string        `yaml:"bot_token"`
	ChatIDs             []string      `yaml:"chat_ids"`
	ProxyURL            string        `yaml:"proxy_url"`
	APIBaseURL          string        `yaml:"api_base_url"`
	Timeout             time.Duration `yaml:"timeout"`
	MaxRetries          int           `yaml:"max_retries"`
	RetryScanInterval   time.Duration `yaml:"retry_scan_interval"`
	NotifyDeviceEvents  *bool         `yaml:"notify_device_events"`
	DeviceAlertCooldown time.Duration `yaml:"device_alert_cooldown"`
	DeviceAlertDebounce time.Duration `yaml:"device_alert_debounce"`
	CommandsEnabled     *bool         `yaml:"commands_enabled"`
	CommandPollTimeout  time.Duration `yaml:"command_poll_timeout"`
	AllowedUserIDs      []int64       `yaml:"allowed_user_ids"`
	DND                 DNDConfig     `yaml:"dnd"`
}

// IsEnabled returns whether Telegram push notifications are enabled.
func (t TelegramConfig) IsEnabled() bool {
	if t.Enabled == nil {
		return true
	}
	return *t.Enabled
}

// CommandsAreEnabled returns whether Telegram Bot command registration and polling are enabled.
func (t TelegramConfig) CommandsAreEnabled() bool {
	if !t.IsEnabled() {
		return false
	}
	if t.CommandsEnabled == nil {
		return true
	}
	return *t.CommandsEnabled
}

// NotifyDeviceEventsEnabled returns whether TTY startup/disconnect/recovery alerts are enabled.
func (t TelegramConfig) NotifyDeviceEventsEnabled() bool {
	if t.NotifyDeviceEvents == nil {
		return true
	}
	return *t.NotifyDeviceEvents
}

func boolPtr(v bool) *bool {
	return &v
}

// Load reads, applies defaults to, and validates a YAML configuration file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %q: %w", path, err)
	}
	return Parse(raw)
}

// Parse unmarshals YAML bytes, applies defaults, and validates the resulting Config.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse yaml config: %w", err)
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ApplyDefaults fills sensible defaults for omitted optional configuration fields.
func (c *Config) ApplyDefaults() {
	if strings.TrimSpace(c.Log.Level) == "" {
		c.Log.Level = "info"
	} else {
		c.Log.Level = strings.ToLower(strings.TrimSpace(c.Log.Level))
	}

	if c.Service.StartupCheckTimeout <= 0 {
		c.Service.StartupCheckTimeout = 8 * time.Second
	}
	c.Service.ControlSocket = strings.TrimSpace(c.Service.ControlSocket)
	if strings.TrimSpace(c.Service.ControlSocketMode) == "" {
		c.Service.ControlSocketMode = "0660"
	} else {
		c.Service.ControlSocketMode = strings.TrimSpace(c.Service.ControlSocketMode)
	}

	for i := range c.Devices {
		d := &c.Devices[i]
		d.PhoneID = strings.TrimSpace(d.PhoneID)
		d.Label = strings.TrimSpace(d.Label)
		d.Port = strings.TrimSpace(d.Port)
		d.Connection = strings.TrimSpace(d.Connection)
		d.Model = strings.TrimSpace(d.Model)
		d.ICCIDATCmd = strings.TrimSpace(d.ICCIDATCmd)
		d.NumberATCmd = strings.TrimSpace(d.NumberATCmd)

		if d.Label == "" && d.PhoneID != "" {
			d.Label = d.PhoneID
		}
		if d.Connection == "" {
			d.Connection = "at115200"
		}
		if d.PollInterval <= 0 {
			d.PollInterval = 3 * time.Second
		}
		if d.HeartbeatInterval <= 0 {
			d.HeartbeatInterval = 30 * time.Second
		}
		if d.ReconnectBackoff <= 0 {
			d.ReconnectBackoff = 3 * time.Second
		}
		if d.MaxReconnectBackoff <= 0 {
			d.MaxReconnectBackoff = 60 * time.Second
		}
		if d.MaxReconnectBackoff < d.ReconnectBackoff {
			d.MaxReconnectBackoff = d.ReconnectBackoff
		}
		if d.MaxConsecutiveErrors <= 0 {
			d.MaxConsecutiveErrors = 3
		}
		if d.MultipartTimeout <= 0 {
			d.MultipartTimeout = 30 * time.Second
		}
		if d.SendTimeout <= 0 {
			d.SendTimeout = 30 * time.Second
		}
		if d.DeleteAfterStore == nil {
			d.DeleteAfterStore = boolPtr(true)
		}
	}

	for i := range c.SIMs {
		s := &c.SIMs[i]
		s.ID = strings.TrimSpace(s.ID)
		s.Alias = strings.TrimSpace(s.Alias)
		s.Label = strings.TrimSpace(s.Label)
		s.ICCID = strings.ToUpper(strings.TrimSpace(s.ICCID))
		s.PhoneNumber = strings.TrimSpace(s.PhoneNumber)
		s.LastPort = strings.TrimSpace(s.LastPort)
		aliases := s.AllAliases()
		s.Aliases = aliases
		if s.Alias == "" && len(aliases) > 0 {
			s.Alias = aliases[0]
		}
		if s.ID == "" && len(aliases) > 0 {
			s.ID = aliases[0]
		}
		if s.Label == "" && s.ID != "" {
			s.Label = s.ID
		}
	}

	if c.MySQL.MaxOpenConns <= 0 {
		c.MySQL.MaxOpenConns = 10
	}
	if c.MySQL.MaxIdleConns <= 0 {
		c.MySQL.MaxIdleConns = 5
	}
	if c.MySQL.ConnMaxLifetime <= 0 {
		c.MySQL.ConnMaxLifetime = 5 * time.Minute
	}
	if c.MySQL.ConnMaxIdleTime <= 0 {
		c.MySQL.ConnMaxIdleTime = 2 * time.Minute
	}
	if c.MySQL.ConnectRetries <= 0 {
		c.MySQL.ConnectRetries = 5
	}
	if c.MySQL.ConnectRetryInterval <= 0 {
		c.MySQL.ConnectRetryInterval = 3 * time.Second
	}
	if c.MySQL.HealthCheckInterval <= 0 {
		c.MySQL.HealthCheckInterval = 15 * time.Second
	}
	if c.MySQL.OpRetries <= 0 {
		c.MySQL.OpRetries = 3
	}
	if c.MySQL.AutoMigrate == nil {
		c.MySQL.AutoMigrate = boolPtr(true)
	}
	if strings.TrimSpace(c.MySQL.InboxStorageMode) == "" {
		c.MySQL.InboxStorageMode = InboxModeMerged
	} else {
		c.MySQL.InboxStorageMode = strings.ToLower(strings.TrimSpace(c.MySQL.InboxStorageMode))
	}

	c.Telegram.DND.ApplyDefaults()
	if c.Telegram.Enabled == nil {
		c.Telegram.Enabled = boolPtr(true)
	}
	c.Telegram.BotToken = strings.TrimSpace(c.Telegram.BotToken)
	c.Telegram.ProxyURL = strings.TrimSpace(c.Telegram.ProxyURL)
	if strings.TrimSpace(c.Telegram.APIBaseURL) == "" {
		c.Telegram.APIBaseURL = "https://api.telegram.org"
	} else {
		c.Telegram.APIBaseURL = strings.TrimRight(strings.TrimSpace(c.Telegram.APIBaseURL), "/")
	}
	if c.Telegram.Timeout <= 0 {
		c.Telegram.Timeout = 15 * time.Second
	}
	if c.Telegram.MaxRetries < 0 {
		c.Telegram.MaxRetries = 0
	}
	if c.Telegram.RetryScanInterval <= 0 {
		c.Telegram.RetryScanInterval = 10 * time.Second
	}
	if c.Telegram.NotifyDeviceEvents == nil {
		c.Telegram.NotifyDeviceEvents = boolPtr(true)
	}
	if c.Telegram.DeviceAlertCooldown <= 0 {
		c.Telegram.DeviceAlertCooldown = 1 * time.Minute
	}
	if c.Telegram.CommandsEnabled == nil {
		c.Telegram.CommandsEnabled = boolPtr(true)
	}
	if c.Telegram.CommandPollTimeout <= 0 {
		c.Telegram.CommandPollTimeout = 25 * time.Second
	} else if c.Telegram.CommandPollTimeout > 50*time.Second {
		c.Telegram.CommandPollTimeout = 50 * time.Second
	}
}

// Validate checks configuration invariants and returns descriptive errors on misconfiguration.
func (c *Config) Validate() error {
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("invalid log.level %q (expected debug, info, warn, or error)", c.Log.Level)
	}

	if _, err := c.Service.ParseSocketFileMode(); err != nil {
		return err
	}

	if len(c.Devices) == 0 {
		return errors.New("at least one TTY device must be configured under devices")
	}

	seenPhoneIDs := make(map[string]struct{}, len(c.Devices))
	seenPorts := make(map[string]struct{}, len(c.Devices))
	for i, d := range c.Devices {
		if d.Port == "" {
			return fmt.Errorf("devices[%d].port is required", i)
		}
		if d.PhoneID != "" {
			if _, dup := seenPhoneIDs[d.PhoneID]; dup {
				return fmt.Errorf("duplicate devices phone_id %q", d.PhoneID)
			}
			seenPhoneIDs[d.PhoneID] = struct{}{}
		}

		if _, dup := seenPorts[d.Port]; dup {
			return fmt.Errorf("duplicate devices port %q", d.Port)
		}
		seenPorts[d.Port] = struct{}{}
	}

	seenSIMIDs := make(map[string]struct{}, len(c.SIMs))
	seenICCIDs := make(map[string]struct{}, len(c.SIMs))
	seenSIMNumbers := make(map[string]struct{}, len(c.SIMs))
	seenAliases := make(map[string]struct{}, len(c.SIMs))
	for i, s := range c.SIMs {
		canonICCID := CanonicalICCID(s.ICCID)
		canonNum := CanonicalPhoneDigits(s.PhoneNumber)
		if canonICCID == "" && canonNum == "" {
			return fmt.Errorf("sims[%d] must specify at least one of iccid or phone_number", i)
		}
		if s.ID != "" {
			key := strings.ToLower(s.ID)
			if _, dup := seenSIMIDs[key]; dup {
				return fmt.Errorf("duplicate sims id %q", s.ID)
			}
			seenSIMIDs[key] = struct{}{}
		}
		if canonICCID != "" {
			if _, dup := seenICCIDs[canonICCID]; dup {
				return fmt.Errorf("duplicate sims iccid %q", s.ICCID)
			}
			seenICCIDs[canonICCID] = struct{}{}
		}
		if canonNum != "" {
			if _, dup := seenSIMNumbers[canonNum]; dup {
				return fmt.Errorf("duplicate sims phone_number %q", s.PhoneNumber)
			}
			seenSIMNumbers[canonNum] = struct{}{}
		}
		for _, alias := range s.AllAliases() {
			if strings.ContainsAny(alias, " \t\r\n") || strings.HasPrefix(alias, "/") {
				return fmt.Errorf("sims[%d] invalid alias %q (must not contain whitespace or start with '/')", i, alias)
			}
			key := strings.ToLower(alias)
			if _, dup := seenAliases[key]; dup {
				return fmt.Errorf("duplicate sims alias %q", alias)
			}
			seenAliases[key] = struct{}{}
		}
	}

	if strings.TrimSpace(c.MySQL.DSN) == "" {
		return errors.New("mysql.dsn is required")
	}
	switch c.MySQL.InboxStorageMode {
	case InboxModeMerged, InboxModeRawParts:
	default:
		return fmt.Errorf("invalid mysql.inbox_storage_mode %q (expected %q or %q)", c.MySQL.InboxStorageMode, InboxModeMerged, InboxModeRawParts)
	}

	if c.Telegram.DeviceAlertDebounce < 0 {
		return errors.New("telegram.device_alert_debounce must not be negative")
	}
	if _, err := c.Telegram.DND.Schedule(); err != nil {
		return fmt.Errorf("telegram.dnd: %w", err)
	}
	if c.Telegram.IsEnabled() {
		if c.Telegram.BotToken == "" {
			return errors.New("telegram.bot_token is required when telegram.enabled is true")
		}
		validChats := 0
		for _, id := range c.Telegram.ChatIDs {
			if strings.TrimSpace(id) != "" {
				validChats++
			}
		}
		if validChats == 0 {
			return errors.New("telegram.chat_ids must contain at least one chat ID when telegram.enabled is true")
		}
		if c.Telegram.ProxyURL != "" {
			u, err := url.Parse(c.Telegram.ProxyURL)
			if err != nil {
				return fmt.Errorf("invalid telegram.proxy_url %q: %w", c.Telegram.ProxyURL, err)
			}
			switch strings.ToLower(u.Scheme) {
			case "http", "https", "socks5", "socks5h":
			default:
				return fmt.Errorf("unsupported telegram.proxy_url scheme %q (supported: http, https, socks5, socks5h)", u.Scheme)
			}
		}
	}

	return nil
}
