package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const bindingYAML = `# local settings
devices:
  - {port: /dev/ttyUSB0, connection: at9600}
  - port: /dev/ttyUSB1 # secondary
  - port: /dev/ttyUSB2
sims:
  - {id: second, iccid: "8986000000000000002", last_port: /dev/ttyUSB1}
  - {id: first, iccid: "8986000000000000001F"}
  - {id: third, iccid: "8986000000000000003"}
mysql: {dsn: smsd@/test}
telegram: {enabled: false}
custom: keep-me
`

func TestBindingFileSwapAndBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom.yaml")
	if err := os.WriteFile(path, []byte(bindingYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	file := NewBindingFile(path, cfg)
	edited := strings.Replace(bindingYAML, "smsd@/test", "smsd@/other", 1)
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	bindings := []PortBinding{
		{ICCID: "8986000000000000001", OldPort: "/dev/ttyUSB0", Port: "/dev/ttyUSB1"},
		{ICCID: "8986000000000000002", OldPort: "/dev/ttyUSB1", Port: "/dev/ttyUSB0"},
		{ICCID: "8986000000000000003", OldPort: "/dev/ttyUSB2", Port: "/dev/ttyUSB2", Skipped: "offline"},
	}
	if err := file.Save(t.Context(), bindings); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Devices[0].Port != "/dev/ttyUSB1" || got.Devices[0].Connection != "at9600" || got.Devices[1].Port != "/dev/ttyUSB0" ||
		got.SIMs[0].LastPort != "/dev/ttyUSB0" || got.SIMs[1].LastPort != "/dev/ttyUSB1" || got.SIMs[2].LastPort != "" ||
		!bindings[0].Saved || !bindings[1].Saved || bindings[2].Saved || cfg.Devices[0].Port != "/dev/ttyUSB0" {
		t.Fatalf("incorrect swap: %+v %+v %+v", got.Devices, got.SIMs, bindings)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "# secondary") || !strings.Contains(string(raw), "custom: keep-me") ||
		got.MySQL.DSN != "smsd@/other" || strings.Contains(string(raw), "poll_interval") {
		t.Fatalf("unrelated settings changed: %s (%v)", raw, err)
	}
	for i := range bindings {
		bindings[i].OldPort = bindings[i].Port
		bindings[i].Saved = false
	}
	if err := file.Save(t.Context(), bindings); err != nil || bindings[0].Saved {
		t.Fatalf("identical scan: %v %+v", err, bindings)
	}
	backups, err := filepath.Glob(path + ".bak.*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected a single backup: %v, %v", backups, err)
	}
	if data, err := os.ReadFile(backups[0]); err != nil || string(data) != edited {
		t.Fatalf("unexpected backup: %s, %v", data, err)
	}
	for _, name := range []string{path, backups[0]} {
		if st, err := os.Stat(name); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("permissions changed: %s, %v", name, err)
		}
	}
	// Matching a missing last_port also needs a save if the TTY didn't move.
	bindings[2].Skipped = ""
	if err := file.Save(t.Context(), bindings); err != nil || !bindings[2].Saved {
		t.Fatalf("backfill: %v %+v", err, bindings)
	}
	if got, err := Load(path); err != nil || got.SIMs[2].LastPort != "/dev/ttyUSB2" {
		t.Fatalf("missing last_port after reload: %v", err)
	}
}

func TestBindingFileRejectsCancellationAndStaleMapping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(bindingYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	file := NewBindingFile(path, cfg)
	bindings := []PortBinding{
		{ICCID: "8986000000000000001", OldPort: "/dev/ttyUSB0", Port: "/dev/ttyUSB9"},
		{Skipped: "offline"}, {Skipped: "offline"},
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := file.Save(ctx, bindings); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	edited := strings.Replace(bindingYAML, "at9600", "at19200", 1)
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := file.Save(t.Context(), bindings); err == nil {
		t.Fatal("overwrote external device settings")
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != edited {
		t.Fatalf("lost external edit: %s %v", raw, err)
	}
	if backups, _ := filepath.Glob(path + ".bak.*"); len(backups) != 0 {
		t.Fatal("unexpected backup on failure")
	}
}
