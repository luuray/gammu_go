package gammu

import (
	"strconv"
	"strings"
	"time"
)

// ATExecutor sends a single AT command (without trailing CRLF) over an open serial link
// and returns the raw modem response text up to OK/ERROR or timeout.
type ATExecutor interface {
	ExecAT(cmd string, timeout time.Duration) (string, error)
}

// SIMIdentity stores SIM card identifiers obtained via AT commands on TTY connect.
type SIMIdentity struct {
	ICCID       string `json:"iccid"`
	PhoneNumber string `json:"phone_number"`
}

// ATPortProbeInfo holds hardware, SIM presence, ICCID, and MSISDN metadata gathered
// from a fast standalone AT probe (used by the interactive config wizard and `scan` CLI).
type ATPortProbeInfo struct {
	ATResponsive bool   `json:"at_responsive"`
	Manufacturer string `json:"manufacturer,omitempty"`
	Model        string `json:"model,omitempty"`
	IMEI         string `json:"imei,omitempty"`
	SIMState     string `json:"sim_state,omitempty"`
	ICCID        string `json:"iccid,omitempty"`
	PhoneNumber  string `json:"phone_number,omitempty"`
}

var defaultICCIDCommands = []string{
	"AT+ICCID",
	"AT+QCCID",
	"AT+CCID",
	"AT^ICCID?",
	"AT+CRSM=176,12258,0,0,10",
}

// ParseBaudFromConnection extracts the serial baud rate from a libgammu connection string
// (e.g. "at115200" -> 115200, "at9600" -> 9600, "at" -> 115200). Returns 0 for non-AT connections.
func ParseBaudFromConnection(conn string) int {
	c := strings.ToLower(strings.TrimSpace(conn))
	if !strings.HasPrefix(c, "at") {
		return 0
	}
	suffix := strings.TrimPrefix(c, "at")
	if suffix == "" {
		return 115200
	}
	// Strip any non-digit prefix/suffix such as "at115200" or "at-19200".
	digits := strings.TrimLeftFunc(suffix, func(r rune) bool { return r < '0' || r > '9' })
	end := 0
	for end < len(digits) && digits[end] >= '0' && digits[end] <= '9' {
		end++
	}
	if end == 0 {
		return 115200
	}
	baud, err := strconv.Atoi(digits[:end])
	if err != nil || baud <= 0 {
		return 115200
	}
	return baud
}

// ProbeSIMIdentity queries the connected AT modem for SIM ICCID (serial number)
// and MSISDN (subscriber phone number) using standard & multi-vendor AT commands.
func ProbeSIMIdentity(exec ATExecutor, customICCIDCmd, customNumberCmd string) SIMIdentity {
	if exec == nil {
		return SIMIdentity{}
	}

	// Verify AT responsiveness (up to 2 attempts to flush stale echo/startup URC).
	ready := false
	for i := 0; i < 2; i++ {
		resp, err := exec.ExecAT("AT", 600*time.Millisecond)
		if err == nil && responseHasOK(resp) {
			ready = true
			break
		}
	}
	if !ready {
		return SIMIdentity{}
	}

	return probeSIMIdentityAfterHandshake(exec, customICCIDCmd, customNumberCmd)
}

// ProbeATModem performs a fast standalone AT handshake and queries modem manufacturer,
// model, IMEI, SIM CPIN state, SIM ICCID, and subscriber phone number (MSISDN).
// Non-AT ports (e.g. diagnostic or NMEA GPS interfaces) return ATResponsive=false quickly.
func ProbeATModem(exec ATExecutor, customICCIDCmd, customNumberCmd string) ATPortProbeInfo {
	if exec == nil {
		return ATPortProbeInfo{}
	}

	ready := false
	for i := 0; i < 2; i++ {
		resp, err := exec.ExecAT("AT", 450*time.Millisecond)
		if err == nil && responseHasOK(resp) {
			ready = true
			break
		}
	}
	if !ready {
		return ATPortProbeInfo{}
	}

	info := ATPortProbeInfo{ATResponsive: true}

	if resp, err := exec.ExecAT("AT+CGMI", 500*time.Millisecond); err == nil {
		info.Manufacturer = ParseModelTextResponse(resp)
	}
	if resp, err := exec.ExecAT("AT+CGMM", 500*time.Millisecond); err == nil {
		info.Model = ParseModelTextResponse(resp)
	}
	for _, cmd := range []string{"AT+CGSN", "AT+GSN"} {
		if resp, err := exec.ExecAT(cmd, 500*time.Millisecond); err == nil {
			if imei := ParseIMEIResponse(resp); imei != "" {
				info.IMEI = imei
				break
			}
		}
	}
	if resp, err := exec.ExecAT("AT+CPIN?", 600*time.Millisecond); err == nil {
		info.SIMState = ParseCPINResponse(resp)
	}

	// Probe ICCID & MSISDN even when CPIN state is unknown (some modules return ICCID early),
	// skipping only if modem explicitly reported SIM not inserted.
	if info.SIMState != "NOT_INSERTED" {
		ident := probeSIMIdentityAfterHandshake(exec, customICCIDCmd, customNumberCmd)
		info.ICCID = ident.ICCID
		info.PhoneNumber = ident.PhoneNumber
	}

	return info
}

func queryICCID(exec ATExecutor, customICCIDCmd string) string {
	iccidCmds := make([]string, 0, len(defaultICCIDCommands)+1)
	if custom := strings.TrimSpace(customICCIDCmd); custom != "" {
		iccidCmds = append(iccidCmds, custom)
	}
	iccidCmds = append(iccidCmds, defaultICCIDCommands...)

	for _, cmd := range iccidCmds {
		resp, err := exec.ExecAT(cmd, 800*time.Millisecond)
		if err != nil {
			continue
		}
		if iccid := ParseICCIDResponse(resp); iccid != "" {
			return iccid
		}
	}
	return ""
}

func probeSIMIdentityAfterHandshake(exec ATExecutor, customICCIDCmd, customNumberCmd string) SIMIdentity {
	ident := SIMIdentity{ICCID: queryICCID(exec, customICCIDCmd)}
	if custom := strings.TrimSpace(customNumberCmd); custom != "" {
		if resp, err := exec.ExecAT(custom, 800*time.Millisecond); err == nil {
			if num := ParsePhoneNumberResponse(resp, true); num != "" {
				ident.PhoneNumber = num
			}
		}
	}

	if ident.PhoneNumber == "" {
		if resp, err := exec.ExecAT("AT+CNUM", 800*time.Millisecond); err == nil {
			if num := ParsePhoneNumberResponse(resp, false); num != "" {
				ident.PhoneNumber = num
			}
		}
	}

	if ident.PhoneNumber == "" {
		if resp, err := exec.ExecAT(`AT+CPBS="ON"`, 800*time.Millisecond); err == nil && responseHasOK(resp) {
			if cpbrResp, err := exec.ExecAT("AT+CPBR=1,5", 800*time.Millisecond); err == nil {
				if num := ParsePhoneNumberResponse(cpbrResp, false); num != "" {
					ident.PhoneNumber = num
				}
			}
			// Always restore SIM default phonebook storage so libgammu starts cleanly.
			_, _ = exec.ExecAT(`AT+CPBS="SM"`, 600*time.Millisecond)
		}
	}

	return ident
}

// ParseIMEIResponse extracts a 14-17 digit IMEI from AT+CGSN / AT+GSN responses.
func ParseIMEIResponse(resp string) string {
	for _, rawLine := range strings.Split(resp, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "OK" || line == "ERROR" {
			continue
		}
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "AT") || strings.HasPrefix(upper, "+CME ERROR") || strings.HasPrefix(upper, "+CMS ERROR") {
			continue
		}
		if idx := strings.IndexByte(line, ':'); idx >= 0 {
			prefix := strings.ToUpper(strings.TrimSpace(line[:idx]))
			if prefix != "+CGSN" && prefix != "+GSN" && prefix != "IMEI" {
				continue
			}
			line = strings.TrimSpace(line[idx+1:])
		}
		cleaned := strings.Trim(strings.TrimSpace(line), `"`)
		if len(cleaned) >= 14 && len(cleaned) <= 17 && isDecimalDigits(cleaned) {
			return cleaned
		}
	}
	return ""
}

// ParseCPINResponse extracts SIM readiness state from AT+CPIN? responses.
func ParseCPINResponse(resp string) string {
	for _, rawLine := range strings.Split(resp, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "OK" {
			continue
		}
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "+CPIN:") {
			val := strings.TrimSpace(line[len("+CPIN:"):])
			return strings.Trim(val, `"`)
		}
		if strings.HasPrefix(upper, "+CME ERROR:") {
			detail := strings.ToUpper(strings.TrimSpace(line[len("+CME ERROR:"):]))
			if detail == "10" || strings.Contains(detail, "NOT INSERTED") {
				return "NOT_INSERTED"
			}
			if detail == "11" || strings.Contains(detail, "SIM PIN") {
				return "SIM PIN"
			}
			if detail == "12" || strings.Contains(detail, "SIM PUK") {
				return "SIM PUK"
			}
			return "ERROR:" + strings.TrimSpace(line[len("+CME ERROR:"):])
		}
	}
	return ""
}

// ParseModelTextResponse extracts the first clean text line from AT+CGMI / AT+CGMM responses.
func ParseModelTextResponse(resp string) string {
	for _, rawLine := range strings.Split(resp, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "OK" || line == "ERROR" {
			continue
		}
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "AT") || strings.HasPrefix(upper, "+CME ERROR") || strings.HasPrefix(upper, "+CMS ERROR") {
			continue
		}
		if idx := strings.IndexByte(line, ':'); idx >= 0 {
			prefix := strings.ToUpper(strings.TrimSpace(line[:idx]))
			if prefix == "+CGMI" || prefix == "+CGMM" || prefix == "+GMI" || prefix == "+GMM" {
				line = strings.TrimSpace(line[idx+1:])
			} else {
				// Skip unrelated URC lines such as +CREG:, ^BOOT:
				continue
			}
		}
		cleaned := strings.Trim(strings.TrimSpace(line), `"`)
		if cleaned != "" {
			return cleaned
		}
	}
	return ""
}

func isDecimalDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func responseHasOK(resp string) bool {
	for _, rawLine := range strings.Split(resp, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "OK" {
			return true
		}
	}
	return false
}

// ParseICCIDResponse extracts a valid SIM ICCID (18-22 hex/digit string) from AT responses:
// +ICCID:, +QCCID:, +CCID:, ^ICCID:, +CRSM: 144,0,"<BCD>", or SIMCom bare ICCID line.
func ParseICCIDResponse(resp string) string {
	for _, rawLine := range strings.Split(resp, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "OK" || line == "ERROR" || strings.HasPrefix(strings.ToUpper(line), "AT") {
			continue
		}
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "+CME ERROR") || strings.HasPrefix(upper, "+CMS ERROR") {
			continue
		}

		if strings.HasPrefix(upper, "+CRSM:") {
			if iccid := DecodeCRSMICCID(line); iccid != "" {
				return iccid
			}
			continue
		}

		// Handle prefixed vendor lines: +ICCID:, +QCCID:, +CCID:, ^ICCID:
		if strings.HasPrefix(upper, "+ICCID:") ||
			strings.HasPrefix(upper, "+QCCID:") ||
			strings.HasPrefix(upper, "+CCID:") ||
			strings.HasPrefix(upper, "^ICCID:") {
			if idx := strings.IndexByte(line, ':'); idx >= 0 {
				val := strings.TrimSpace(line[idx+1:])
				if iccid := extractICCIDToken(val, false); iccid != "" {
					return iccid
				}
			}
			continue
		}

		// Ignore unrelated URC/prefixed lines (e.g. +CREG:, +CGREG:, ^BOOT:, RDY).
		if strings.ContainsAny(line, ":=") {
			continue
		}

		// SIMCom AT+CCID often returns a bare ICCID line without prefix (always starts with "89").
		if iccid := extractICCIDToken(line, true); iccid != "" {
			return iccid
		}
	}
	return ""
}

// DecodeCRSMICCID parses a 3GPP TS 27.007 `+CRSM: 144,0,"9868..."` EF_ICCID response
// by swapping BCD nibbles in each octet pair and stripping trailing 'F' padding.
func DecodeCRSMICCID(line string) string {
	idx := strings.IndexByte(line, ':')
	if idx < 0 {
		return ""
	}
	fields := splitATCSV(strings.TrimSpace(line[idx+1:]))
	if len(fields) < 3 {
		return ""
	}
	sw1, err1 := strconv.Atoi(strings.TrimSpace(fields[0]))
	sw2, err2 := strconv.Atoi(strings.TrimSpace(fields[1]))
	if err1 != nil || err2 != nil || sw1 != 144 || sw2 != 0 {
		return ""
	}
	hexStr := strings.ToUpper(strings.Trim(strings.TrimSpace(fields[2]), `"`))
	if len(hexStr) < 18 || len(hexStr)%2 != 0 || !isHexString(hexStr) {
		return ""
	}

	var b strings.Builder
	b.Grow(len(hexStr))
	for i := 0; i < len(hexStr); i += 2 {
		b.WriteByte(hexStr[i+1])
		b.WriteByte(hexStr[i])
	}
	decoded := strings.TrimRight(b.String(), "F")
	if len(decoded) >= 18 && len(decoded) <= 22 && strings.HasPrefix(decoded, "89") {
		return decoded
	}
	return ""
}

func extractICCIDToken(raw string, require89Prefix bool) string {
	// Clean quotes, spaces, and optional trailing metadata after comma.
	cleaned := strings.TrimSpace(raw)
	if comma := strings.IndexByte(cleaned, ','); comma >= 0 {
		cleaned = strings.TrimSpace(cleaned[:comma])
	}
	cleaned = strings.ToUpper(strings.Trim(cleaned, `"`))
	// Keep only contiguous hex chars from start (handles trailing spaces/units).
	token := strings.Fields(cleaned)
	if len(token) == 0 {
		return ""
	}
	cand := strings.Trim(token[0], `"`)
	if len(cand) < 18 || len(cand) > 22 || !isHexString(cand) {
		return ""
	}
	if require89Prefix && !strings.HasPrefix(cand, "89") {
		return ""
	}
	return cand
}

// ParsePhoneNumberResponse extracts a subscriber phone number from +CNUM or +CPBR responses.
// If allowGeneric is true, also accepts custom AT command responses containing a phone number.
func ParsePhoneNumberResponse(resp string, allowGeneric bool) string {
	for _, rawLine := range strings.Split(resp, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "OK" || line == "ERROR" || strings.HasPrefix(strings.ToUpper(line), "AT") {
			continue
		}
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "+CME ERROR") || strings.HasPrefix(upper, "+CMS ERROR") {
			continue
		}

		// +CNUM: "<alpha>","<number>",<type>[,...]
		// +CPBR: <index>,"<number>",<type>,"<text>"
		if strings.HasPrefix(upper, "+CNUM:") || strings.HasPrefix(upper, "+CPBR:") {
			idx := strings.IndexByte(line, ':')
			fields := splitATCSV(strings.TrimSpace(line[idx+1:]))
			if len(fields) >= 2 {
				numRaw := strings.Trim(strings.TrimSpace(fields[1]), `"`)
				numType := 0
				if len(fields) >= 3 {
					numType, _ = strconv.Atoi(strings.TrimSpace(fields[2]))
				}
				if normalized := normalizeSIMPhoneNumber(numRaw, numType); normalized != "" {
					return normalized
				}
			}
			continue
		}

		if allowGeneric {
			candidate := line
			if idx := strings.IndexByte(line, ':'); idx >= 0 {
				candidate = strings.TrimSpace(line[idx+1:])
			}
			for _, f := range splitATCSV(candidate) {
				if normalized := normalizeSIMPhoneNumber(strings.Trim(strings.TrimSpace(f), `"`), 0); normalized != "" {
					return normalized
				}
			}
		}
	}
	return ""
}

// normalizeSIMPhoneNumber decodes optional UCS-2 hex phone numbers (when modem CSCS="UCS2"),
// validates digit count, and adds leading '+' when TON/NPI type is 145 (international).
func normalizeSIMPhoneNumber(raw string, numType int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if decoded, ok := tryDecodeUCS2HexPhone(s); ok {
		s = decoded
	}

	var b strings.Builder
	digitCount := 0
	for i, r := range s {
		if r == '+' && i == 0 {
			b.WriteRune(r)
			continue
		}
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
			digitCount++
			continue
		}
		if r == '-' || r == ' ' {
			continue
		}
		return ""
	}
	if digitCount < 5 || digitCount > 20 {
		return ""
	}
	out := b.String()
	if numType == 145 && !strings.HasPrefix(out, "+") {
		out = "+" + out
	}
	return out
}

func tryDecodeUCS2HexPhone(s string) (string, bool) {
	if len(s) < 20 || len(s)%4 != 0 || !isHexString(s) {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(s) / 4)
	for i := 0; i < len(s); i += 4 {
		v, err := strconv.ParseUint(s[i:i+4], 16, 16)
		if err != nil {
			return "", false
		}
		if v == '+' || (v >= '0' && v <= '9') {
			b.WriteByte(byte(v))
		} else {
			return "", false
		}
	}
	return b.String(), true
}

func splitATCSV(s string) []string {
	var fields []string
	var cur strings.Builder
	inQuotes := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch ch {
		case '"':
			inQuotes = !inQuotes
			cur.WriteByte(ch)
		case ',':
			if inQuotes {
				cur.WriteByte(ch)
			} else {
				fields = append(fields, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(ch)
		}
	}
	fields = append(fields, cur.String())
	return fields
}

func isHexString(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isUpperHex := c >= 'A' && c <= 'F'
		isLowerHex := c >= 'a' && c <= 'f'
		if !isDigit && !isUpperHex && !isLowerHex {
			return false
		}
	}
	return true
}
