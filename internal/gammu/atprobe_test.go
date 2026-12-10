package gammu

import (
	"errors"
	"testing"
	"time"
)

type fakeATExecutor struct {
	responses map[string]string
	calls     []string
}

func (f *fakeATExecutor) ExecAT(cmd string, _ time.Duration) (string, error) {
	f.calls = append(f.calls, cmd)
	if resp, ok := f.responses[cmd]; ok {
		return resp, nil
	}
	return "\r\nERROR\r\n", nil
}

func TestParseBaudFromConnection(t *testing.T) {
	cases := []struct {
		conn string
		want int
	}{
		{"at115200", 115200},
		{"AT9600", 9600},
		{"at19200", 19200},
		{"at", 115200},
		{"fbus", 0},
		{"", 0},
	}
	for _, tc := range cases {
		if got := ParseBaudFromConnection(tc.conn); got != tc.want {
			t.Errorf("ParseBaudFromConnection(%q) = %d, want %d", tc.conn, got, tc.want)
		}
	}
}

func TestParseICCIDResponses(t *testing.T) {
	cases := []struct {
		name string
		resp string
		want string
	}{
		{
			name: "Quectel +QCCID",
			resp: "AT+QCCID\r\n+QCCID: 898600D21120F0123456\r\n\r\nOK\r\n",
			want: "898600D21120F0123456",
		},
		{
			name: "LuatOS/Fibocom +ICCID with URC noise",
			resp: "+CREG: 1\r\n+ICCID: \"898604A1102180123456\"\r\nOK\r\n",
			want: "898604A1102180123456",
		},
		{
			name: "SIMCom bare AT+CCID",
			resp: "AT+CCID\r\n8986001234567890123f\r\n\r\nOK\r\n",
			want: "8986001234567890123F",
		},
		{
			name: "Huawei ^ICCID",
			resp: "^ICCID: 89860118802012345678\r\nOK\r\n",
			want: "89860118802012345678",
		},
		{
			name: "3GPP AT+CRSM EF_ICCID BCD nibble swap",
			resp: "+CRSM: 144,0,\"986800140212901234F5\"\r\nOK\r\n",
			want: "8986004120210921435",
		},
		{
			name: "Error response returns empty",
			resp: "+CME ERROR: 10\r\n",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseICCIDResponse(tc.resp); got != tc.want {
				t.Errorf("ParseICCIDResponse = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParsePhoneNumberResponses(t *testing.T) {
	cases := []struct {
		name         string
		resp         string
		allowGeneric bool
		want         string
	}{
		{
			name: "CNUM international type 145 without plus",
			resp: "+CNUM: \"My Card\",\"8613800138000\",145\r\nOK\r\n",
			want: "+8613800138000",
		},
		{
			name: "CNUM with comma inside alpha tag",
			resp: "+CNUM: \"SIM, Primary\",\"+8613900139000\",145,7,4\r\nOK\r\n",
			want: "+8613900139000",
		},
		{
			name: "CNUM with UCS2 hex encoded phone number",
			resp: "+CNUM: \"672C673A\",\"002B0038003600310038003600300030003000310032003300340035\",145\r\nOK\r\n",
			want: "+8618600012345",
		},
		{
			name: "CPBR Own Numbers slot",
			resp: "+CPBR: 1,\"13712345678\",129,\"Own\"\r\nOK\r\n",
			want: "13712345678",
		},
		{
			name: "Empty CNUM on IoT SIM",
			resp: "AT+CNUM\r\nOK\r\n",
			want: "",
		},
		{
			name:         "Custom AT number command",
			resp:         "+MYNUM: \"+8615012345678\"\r\nOK\r\n",
			allowGeneric: true,
			want:         "+8615012345678",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParsePhoneNumberResponse(tc.resp, tc.allowGeneric); got != tc.want {
				t.Errorf("ParsePhoneNumberResponse = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProbeSIMIdentityFallbackAndRestoreCPBS(t *testing.T) {
	// Simulates a modem where AT+ICCID/QCCID/CCID/^ICCID fail, AT+CRSM succeeds for ICCID,
	// AT+CNUM is empty, and AT+CPBS="ON" + AT+CPBR=1,5 yields the phone number (must restore AT+CPBS="SM").
	exec := &fakeATExecutor{
		responses: map[string]string{
			"AT":                       "AT\r\nOK\r\n",
			"AT+CRSM=176,12258,0,0,10": "+CRSM: 144,0,\"98684011223344556677\"\r\nOK\r\n",
			"AT+CNUM":                  "OK\r\n",
			`AT+CPBS="ON"`:             "OK\r\n",
			"AT+CPBR=1,5":              "+CPBR: 1,\"+8613811112222\",145,\"Self\"\r\nOK\r\n",
			`AT+CPBS="SM"`:             "OK\r\n",
		},
	}

	ident := ProbeSIMIdentity(exec, "", "")
	if ident.ICCID != "89860411223344556677" {
		t.Errorf("expected CRSM-decoded ICCID 89860411223344556677, got %q", ident.ICCID)
	}
	if ident.PhoneNumber != "+8613811112222" {
		t.Errorf("expected CPBR PhoneNumber +8613811112222, got %q", ident.PhoneNumber)
	}

	restoredSM := false
	for _, cmd := range exec.calls {
		if cmd == `AT+CPBS="SM"` {
			restoredSM = true
		}
	}
	if !restoredSM {
		t.Errorf("expected AT+CPBS=\"SM\" to be restored after probing ON phonebook, calls=%v", exec.calls)
	}
}

func TestProbeSIMIdentityCustomOverridesAndUnresponsive(t *testing.T) {
	exec := &fakeATExecutor{
		responses: map[string]string{
			"AT":          "OK\r\n",
			"AT+XICCID":   "+ICCID: 89860399998888777766\r\nOK\r\n",
			"AT+XMYPHONE": "+XMYPHONE: \"+8619988887777\"\r\nOK\r\n",
		},
	}
	ident := ProbeSIMIdentity(exec, "AT+XICCID", "AT+XMYPHONE")
	if ident.ICCID != "89860399998888777766" || ident.PhoneNumber != "+8619988887777" {
		t.Fatalf("unexpected custom-probed identity: %+v", ident)
	}

	// Unresponsive modem returns empty identity without hanging.
	dead := &failingATExecutor{}
	empty := ProbeSIMIdentity(dead, "", "")
	if empty.ICCID != "" || empty.PhoneNumber != "" {
		t.Fatalf("expected empty identity on unresponsive modem, got %+v", empty)
	}
}

type failingATExecutor struct{}

func (f *failingATExecutor) ExecAT(string, time.Duration) (string, error) {
	return "", errors.New("serial timeout")
}

func TestProbeATModemFullAndNoSIM(t *testing.T) {
	exec := &fakeATExecutor{
		responses: map[string]string{
			"AT":       "AT\r\nOK\r\n",
			"AT+CGMI":  "AT+CGMI\r\nQuectel\r\n\r\nOK\r\n",
			"AT+CGMM":  "+CGMM: EC20F\r\nOK\r\n",
			"AT+CGSN":  "AT+CGSN\r\n861234567890123\r\n\r\nOK\r\n",
			"AT+CPIN?": "+CPIN: READY\r\nOK\r\n",
			"AT+QCCID": "+QCCID: 898600D21120F0123456\r\nOK\r\n",
			"AT+CNUM":  "+CNUM: \"\",\"+8613800138000\",145\r\nOK\r\n",
		},
	}

	got := ProbeATModem(exec, "", "")
	if !got.ATResponsive {
		t.Fatalf("expected ATResponsive=true")
	}
	if got.Manufacturer != "Quectel" || got.Model != "EC20F" {
		t.Errorf("unexpected manufacturer/model: %+v", got)
	}
	if got.IMEI != "861234567890123" {
		t.Errorf("unexpected IMEI: %q", got.IMEI)
	}
	if got.SIMState != "READY" {
		t.Errorf("unexpected SIMState: %q", got.SIMState)
	}
	if got.ICCID != "898600D21120F0123456" || got.PhoneNumber != "+8613800138000" {
		t.Errorf("unexpected SIM identity: %+v", got)
	}

	noSIM := &fakeATExecutor{
		responses: map[string]string{
			"AT":       "OK\r\n",
			"AT+CGMM":  "SIM7600CE\r\nOK\r\n",
			"AT+GSN":   "869999000011112\r\nOK\r\n",
			"AT+CPIN?": "+CME ERROR: 10\r\n",
		},
	}
	gotNoSIM := ProbeATModem(noSIM, "", "")
	if !gotNoSIM.ATResponsive || gotNoSIM.IMEI != "869999000011112" || gotNoSIM.SIMState != "NOT_INSERTED" {
		t.Fatalf("unexpected no-SIM probe info: %+v", gotNoSIM)
	}
	if gotNoSIM.ICCID != "" {
		t.Errorf("expected empty ICCID when SIM is not inserted, got %q", gotNoSIM.ICCID)
	}

	dead := ProbeATModem(&failingATExecutor{}, "", "")
	if dead.ATResponsive {
		t.Fatalf("expected ATResponsive=false for unresponsive port")
	}
}
