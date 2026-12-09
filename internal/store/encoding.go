package store

import (
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf16"
)

const (
	CodingDefaultNoCompression = "Default_No_Compression"
	CodingUnicodeNoCompression = "Unicode_No_Compression"
	Coding8Bit                 = "8bit"
	CodingDefaultCompression   = "Default_Compression"
	CodingUnicodeCompression   = "Unicode_Compression"
)

// EncodeUCS2Hex encodes a UTF-8 string into uppercase big-endian UTF-16/UCS-2 hex,
// matching Gammu SMSD's `inbox.Text` column representation.
func EncodeUCS2Hex(s string) string {
	if s == "" {
		return ""
	}
	u16 := utf16.Encode([]rune(s))
	var b strings.Builder
	b.Grow(len(u16) * 4)
	for _, code := range u16 {
		fmt.Fprintf(&b, "%04X", code)
	}
	return b.String()
}

// EncodeUDHHex encodes raw UDH bytes as uppercase hexadecimal, matching Gammu `inbox.UDH`.
func EncodeUDHHex(udh []byte) string {
	if len(udh) == 0 {
		return ""
	}
	return strings.ToUpper(hex.EncodeToString(udh))
}

// NormalizeGammuCoding validates and maps a coding label onto Gammu's `inbox.Coding` ENUM values.
func NormalizeGammuCoding(coding string, fallbackText string) string {
	switch strings.TrimSpace(coding) {
	case CodingDefaultNoCompression,
		CodingUnicodeNoCompression,
		Coding8Bit,
		CodingDefaultCompression,
		CodingUnicodeCompression:
		return strings.TrimSpace(coding)
	}
	for _, r := range fallbackText {
		if r > 0x7F {
			return CodingUnicodeNoCompression
		}
	}
	return CodingDefaultNoCompression
}

// PhoneKey returns the primary key used for Gammu's `phones.IMEI` column.
// Falls back to a deterministic synthetic key if the modem did not report an IMEI.
func PhoneKey(phoneID, imei string) string {
	imei = strings.TrimSpace(imei)
	if imei != "" {
		return truncateStr(imei, 35)
	}
	return truncateStr("tty:"+strings.TrimSpace(phoneID), 35)
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
