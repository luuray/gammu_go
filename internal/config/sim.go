package config

import (
	"path/filepath"
	"strings"
)

// SIMProfileConfig binds a stable logical ID, convenient send aliases, display label,
// and optional fallback phone number to a physical SIM card identified by ICCID or phone number.
// Because Linux TTY enumeration order (/dev/ttyUSB0, /dev/ttyUSB2, ...) can shift across reboots
// or USB resets, binding aliases and IDs to SIM identity guarantees consistent MySQL archiving
// and accurate Telegram `/send` routing regardless of which TTY port the SIM lands on.
type SIMProfileConfig struct {
	ID          string   `yaml:"id"`
	Alias       string   `yaml:"alias"`
	Aliases     []string `yaml:"aliases"`
	Label       string   `yaml:"label"`
	ICCID       string   `yaml:"iccid"`
	PhoneNumber string   `yaml:"phone_number"`
	// LastPort associates this profile with a devices entry for serial rebinding
	// only. Runtime SIM identification always follows the card.
	LastPort string `yaml:"last_port,omitempty"`
}

// AllAliases returns the deduplicated, trimmed list of aliases configured for this SIM profile.
func (s SIMProfileConfig) AllAliases() []string {
	seen := make(map[string]struct{}, len(s.Aliases)+1)
	var out []string
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	add(s.Alias)
	for _, a := range s.Aliases {
		add(a)
	}
	return out
}

// SlotID returns the physical fallback identifier for a configured TTY port.
// Prefers explicit devices[].phone_id if set; otherwise uses the port basename (e.g. "ttyUSB0").
func (d DeviceConfig) SlotID() string {
	if strings.TrimSpace(d.PhoneID) != "" {
		return strings.TrimSpace(d.PhoneID)
	}
	if strings.TrimSpace(d.Port) != "" {
		return filepath.Base(strings.TrimSpace(d.Port))
	}
	return ""
}

// CanonicalICCID normalizes an ICCID for comparison: uppercases hex characters and
// strips a 20th trailing 'F' BCD filler nibble on standard "89..." telecom ICCIDs
// so 19-digit printed card numbers and 20-char modem responses match identically.
func CanonicalICCID(s string) string {
	cleaned := strings.ToUpper(strings.TrimSpace(s))
	if cleaned == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(cleaned))
	for i := 0; i < len(cleaned); i++ {
		c := cleaned[i]
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'F') {
			b.WriteByte(c)
		}
	}
	out := b.String()
	if len(out) == 20 && strings.HasPrefix(out, "89") && strings.HasSuffix(out, "F") {
		out = out[:19]
	}
	return out
}

// CanonicalPhoneDigits extracts digits from a phone number for comparison and strips
// a leading "86" country prefix from standard 13-digit Chinese mobile numbers (861xxxxxxxxxx)
// so "+8613800138000", "8613800138000", and "13800138000" match identically.
func CanonicalPhoneDigits(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c >= '0' && c <= '9' {
			b.WriteByte(c)
		}
	}
	digits := b.String()
	if len(digits) == 13 && strings.HasPrefix(digits, "861") {
		digits = digits[2:]
	}
	return digits
}
