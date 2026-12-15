package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseMinimalValidAndDefaults(t *testing.T) {
	raw := `
devices:
  - phone_id: "sim1"
    port: "/dev/ttyUSB0"
mysql:
  dsn: "smsd:secret@tcp(127.0.0.1:3306)/smsd?charset=utf8mb4&parseTime=true&loc=Local"
telegram:
  bot_token: "123456:ABCDEF"
  chat_ids:
    - "-1001234567890"
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if cfg.Log.Level != "info" {
		t.Errorf("expected default log level info, got %q", cfg.Log.Level)
	}
	if cfg.Service.StartupCheckTimeout != 8*time.Second {
		t.Errorf("expected default startup_check_timeout 8s, got %v", cfg.Service.StartupCheckTimeout)
	}
	if mode, err := cfg.Service.ParseSocketFileMode(); err != nil || mode != 0o660 {
		t.Errorf("expected default control_socket_mode 0660, got %o err=%v", mode, err)
	}

	d := cfg.Devices[0]
	if d.Label != "sim1" {
		t.Errorf("expected label fallback to phone_id, got %q", d.Label)
	}
	if d.Connection != "at115200" {
		t.Errorf("expected default connection at115200, got %q", d.Connection)
	}
	if d.PollInterval != 3*time.Second || d.HeartbeatInterval != 30*time.Second {
		t.Errorf("unexpected default intervals: poll=%v heartbeat=%v", d.PollInterval, d.HeartbeatInterval)
	}
	if d.ReconnectBackoff != 3*time.Second || d.MaxReconnectBackoff != 60*time.Second {
		t.Errorf("unexpected reconnect backoff defaults: base=%v max=%v", d.ReconnectBackoff, d.MaxReconnectBackoff)
	}
	if d.MaxConsecutiveErrors != 3 || d.MultipartTimeout != 30*time.Second || d.SendTimeout != 30*time.Second {
		t.Errorf("unexpected error/multipart/send defaults: errors=%d multipart=%v send=%v", d.MaxConsecutiveErrors, d.MultipartTimeout, d.SendTimeout)
	}
	if !d.DeleteAfterStoreEnabled() {
		t.Errorf("expected delete_after_store to default to true")
	}

	if cfg.MySQL.InboxStorageMode != InboxModeMerged {
		t.Errorf("expected default inbox_storage_mode merged, got %q", cfg.MySQL.InboxStorageMode)
	}
	if !cfg.MySQL.AutoMigrateEnabled() {
		t.Errorf("expected auto_migrate to default to true")
	}
	if cfg.MySQL.MarkInboxProcessedOnPush {
		t.Errorf("expected mark_inbox_processed_on_push to default to false")
	}
	if cfg.MySQL.ConnMaxLifetime != 5*time.Minute || cfg.MySQL.ConnMaxIdleTime != 2*time.Minute ||
		cfg.MySQL.HealthCheckInterval != 15*time.Second || cfg.MySQL.OpRetries != 3 {
		t.Errorf("unexpected mysql reconnect/pool defaults: %+v", cfg.MySQL)
	}

	if !cfg.Telegram.IsEnabled() || !cfg.Telegram.NotifyDeviceEventsEnabled() {
		t.Errorf("expected telegram enabled and notify_device_events to default to true")
	}
	if cfg.Telegram.APIBaseURL != "https://api.telegram.org" {
		t.Errorf("unexpected default APIBaseURL %q", cfg.Telegram.APIBaseURL)
	}
	if cfg.Telegram.DeviceAlertCooldown != time.Minute {
		t.Errorf("expected default device_alert_cooldown 1m, got %v", cfg.Telegram.DeviceAlertCooldown)
	}
	if !cfg.Telegram.CommandsAreEnabled() || cfg.Telegram.CommandPollTimeout != 25*time.Second {
		t.Errorf("unexpected telegram command defaults: enabled=%v poll=%v", cfg.Telegram.CommandsAreEnabled(), cfg.Telegram.CommandPollTimeout)
	}
}

func TestParseValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "no devices",
			yaml:    `mysql: { dsn: "u:p@tcp(127.0.0.1:3306)/db" }`,
			wantErr: "at least one TTY device",
		},
		{
			name: "duplicate phone_id",
			yaml: `
devices:
  - { phone_id: "sim1", port: "/dev/ttyUSB0" }
  - { phone_id: "sim1", port: "/dev/ttyUSB2" }
mysql: { dsn: "u:p@tcp(127.0.0.1:3306)/db" }
telegram: { enabled: false }
`,
			wantErr: "duplicate devices phone_id",
		},
		{
			name: "duplicate port",
			yaml: `
devices:
  - { phone_id: "sim1", port: "/dev/ttyUSB0" }
  - { phone_id: "sim2", port: "/dev/ttyUSB0" }
mysql: { dsn: "u:p@tcp(127.0.0.1:3306)/db" }
telegram: { enabled: false }
`,
			wantErr: "duplicate devices port",
		},
		{
			name: "invalid inbox_storage_mode",
			yaml: `
devices:
  - { phone_id: "sim1", port: "/dev/ttyUSB0" }
mysql:
  dsn: "u:p@tcp(127.0.0.1:3306)/db"
  inbox_storage_mode: "unknown"
telegram: { enabled: false }
`,
			wantErr: "invalid mysql.inbox_storage_mode",
		},
		{
			name: "missing bot_token when telegram enabled",
			yaml: `
devices:
  - { phone_id: "sim1", port: "/dev/ttyUSB0" }
mysql: { dsn: "u:p@tcp(127.0.0.1:3306)/db" }
telegram:
  enabled: true
  chat_ids: ["123"]
`,
			wantErr: "telegram.bot_token is required",
		},
		{
			name: "invalid proxy scheme",
			yaml: `
devices:
  - { phone_id: "sim1", port: "/dev/ttyUSB0" }
mysql: { dsn: "u:p@tcp(127.0.0.1:3306)/db" }
telegram:
  enabled: true
  bot_token: "tok"
  chat_ids: ["123"]
  proxy_url: "ftp://127.0.0.1:21"
`,
			wantErr: "unsupported telegram.proxy_url scheme",
		},
		{
			name: "negative device alert debounce",
			yaml: `
devices: [{port: "/dev/ttyUSB0"}]
mysql: {dsn: "u:p@tcp(127.0.0.1:3306)/db"}
telegram: {enabled: false, device_alert_debounce: -1s}
`,
			wantErr: "telegram.device_alert_debounce",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

func TestLoadExampleConfigFile(t *testing.T) {
	examplePath := filepath.Join("..", "..", "config.example.yaml")
	if _, err := os.Stat(examplePath); err != nil {
		t.Fatalf("config.example.yaml not found at %s: %v", examplePath, err)
	}
	cfg, err := Load(examplePath)
	if err != nil {
		t.Fatalf("Load(config.example.yaml) failed: %v", err)
	}
	if len(cfg.Devices) < 2 {
		t.Fatalf("expected example config to demonstrate multi-TTY setup, got %d devices", len(cfg.Devices))
	}
}

func TestParseDecoupledPortPoolAndSIMAliases(t *testing.T) {
	raw := `
devices:
  - port: "/dev/ttyUSB0"
  - port: "/dev/ttyUSB2"
sims:
  - iccid: "8986001111222233334F"
    phone_number: "+8613800138000"
    alias: "yd1"
    aliases: ["yd1", "main"]
    label: "移动主卡"
  - id: "cucc_sub"
    phone_number: "18600186000"
    alias: "lt1"
    label: "联通副卡"
mysql:
  dsn: "smsd:secret@tcp(127.0.0.1:3306)/smsd?charset=utf8mb4&parseTime=true&loc=Local"
telegram:
  enabled: false
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse decoupled ports+sims failed: %v", err)
	}
	if cfg.Devices[0].SlotID() != "ttyUSB0" || cfg.Devices[1].SlotID() != "ttyUSB2" {
		t.Fatalf("unexpected SlotIDs: %q, %q", cfg.Devices[0].SlotID(), cfg.Devices[1].SlotID())
	}
	if cfg.SIMs[0].ID != "yd1" || len(cfg.SIMs[0].AllAliases()) != 2 {
		t.Fatalf("unexpected SIM[0] defaults: %+v", cfg.SIMs[0])
	}
	if CanonicalICCID("8986001111222233334F") != CanonicalICCID("8986001111222233334") {
		t.Errorf("expected 19/20 trailing-F ICCID canonicalization to match")
	}
	if CanonicalPhoneDigits("+8613800138000") != CanonicalPhoneDigits("13800138000") {
		t.Errorf("expected +86 and 11-digit phone canonicalization to match")
	}

	// Duplicate alias across SIMs must fail validation.
	dupAlias := `
devices:
  - port: "/dev/ttyUSB0"
sims:
  - id: "card1"
    iccid: "89860011112222333344"
    alias: "simA"
  - id: "card2"
    phone_number: "13900139000"
    alias: "SIMA"
mysql: { dsn: "u:p@tcp(127.0.0.1:3306)/db" }
telegram: { enabled: false }
`
	if _, err := Parse([]byte(dupAlias)); err == nil || !strings.Contains(err.Error(), "duplicate sims alias") {
		t.Fatalf("expected duplicate sims alias error, got %v", err)
	}
}

func TestMarshalCommentedYAMLAndWriteAtomic(t *testing.T) {
	examplePath := filepath.Join("..", "..", "config.example.yaml")
	loaded, err := LoadLenient(examplePath)
	if err != nil {
		t.Fatalf("LoadLenient(config.example.yaml): %v", err)
	}
	if !LooksLikeTemplateConfig(loaded) {
		t.Fatalf("expected config.example.yaml to be detected as template config")
	}
	filtered := FilterPlaceholderSIMs(loaded.SIMs)
	if len(filtered) != 0 {
		t.Fatalf("expected all example placeholder SIMs to be filtered out, got %+v", filtered)
	}

	cfg := &Config{
		Devices: []DeviceConfig{
			{Port: "/dev/ttyUSB2", Connection: "at115200"},
		},
		SIMs: []SIMProfileConfig{
			{
				ID:          "yd1",
				Alias:       "yd1",
				Aliases:     []string{"yd1", "main"},
				Label:       "移动主卡",
				ICCID:       "89860098765432101234",
				PhoneNumber: "+8613800138001",
			},
		},
		MySQL: MySQLConfig{
			DSN: "smsd:s3cr@t@tcp(127.0.0.1:3306)/smsd?charset=utf8mb4&loc=Local&parseTime=true",
		},
		Telegram: TelegramConfig{
			Enabled: boolPtr(false),
		},
	}

	out, err := MarshalCommentedYAML(cfg)
	if err != nil {
		t.Fatalf("MarshalCommentedYAML failed: %v", err)
	}
	if !strings.Contains(string(out), "SIM 卡逻辑档案") {
		t.Errorf("expected Chinese section comments in generated YAML:\n%s", string(out))
	}

	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "config.yaml")
	if err := os.WriteFile(target, []byte("old: true\n"), 0o640); err != nil {
		t.Fatalf("seed target: %v", err)
	}
	backupPath, err := WriteFileAtomic(target, out, true)
	if err != nil {
		t.Fatalf("WriteFileAtomic failed: %v", err)
	}
	if backupPath == "" {
		t.Fatalf("expected backup file path when overwriting existing config")
	}
	if bakBytes, err := os.ReadFile(backupPath); err != nil || string(bakBytes) != "old: true\n" {
		t.Fatalf("unexpected backup contents: %q (err=%v)", string(bakBytes), err)
	}
	parsed, err := Load(target)
	if err != nil {
		t.Fatalf("Load(written config) failed: %v", err)
	}
	if len(parsed.SIMs) != 1 || parsed.SIMs[0].ICCID != "89860098765432101234" || parsed.SIMs[0].Alias != "yd1" {
		t.Fatalf("unexpected round-tripped SIMs: %+v", parsed.SIMs)
	}
}
