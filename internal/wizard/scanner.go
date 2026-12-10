package wizard

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/control"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/notifier"
	"github.com/luuray/gammu_go/internal/store"
)

// IsWizardSubcommand reports whether arg invokes the interactive configuration wizard.
func IsWizardSubcommand(arg string) bool {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "wizard", "init", "setup", "configure":
		return true
	default:
		return false
	}
}

// IsScanSubcommand reports whether arg invokes the standalone TTY/SIM scanner.
func IsScanSubcommand(arg string) bool {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "scan", "probe":
		return true
	default:
		return false
	}
}

// IsSubcommand reports whether arg invokes either the wizard or the scanner.
func IsSubcommand(arg string) bool {
	return IsWizardSubcommand(arg) || IsScanSubcommand(arg)
}

// Dependencies injects hardware, daemon, MySQL, and Telegram hooks for hermetic testing.
type Dependencies struct {
	DiscoverCandidates func(extraPorts []string) []PortCandidate
	ProbePort          func(port, connection, iccidATCmd, numberATCmd string) (gammu.ATPortProbeInfo, error)
	FetchDaemonDevices func(ctx context.Context, socketPath string) ([]control.DeviceDTO, error)
	TestMySQL          func(ctx context.Context, cfg config.MySQLConfig) error
	VerifyTelegram     func(ctx context.Context, cfg config.TelegramConfig) (notifier.BotIdentity, error)
	FetchTelegramChats func(ctx context.Context, cfg config.TelegramConfig) ([]notifier.MessageChat, error)
	SendTelegramTest   func(ctx context.Context, cfg config.TelegramConfig, htmlText string) error
	DefaultConfigPath  func() string
	SignalCh           <-chan os.Signal
	CtrlCWindow        time.Duration
}

func (d *Dependencies) withDefaults() Dependencies {
	var out Dependencies
	if d != nil {
		out = *d
	}
	if out.DiscoverCandidates == nil {
		out.DiscoverCandidates = DiscoverLinuxSerialCandidates
	}
	if out.ProbePort == nil {
		out.ProbePort = gammu.ProbeATPort
	}
	if out.FetchDaemonDevices == nil {
		out.FetchDaemonDevices = defaultFetchDaemonDevices
	}
	if out.TestMySQL == nil {
		out.TestMySQL = defaultTestMySQL
	}
	if out.VerifyTelegram == nil {
		out.VerifyTelegram = defaultVerifyTelegram
	}
	if out.FetchTelegramChats == nil {
		out.FetchTelegramChats = defaultFetchTelegramChats
	}
	if out.SendTelegramTest == nil {
		out.SendTelegramTest = defaultSendTelegramTest
	}
	if out.DefaultConfigPath == nil {
		out.DefaultConfigPath = defaultConfigFilePath
	}
	if out.CtrlCWindow <= 0 {
		out.CtrlCWindow = 5 * time.Second
	}
	return out
}

func defaultFetchDaemonDevices(ctx context.Context, socketPath string) ([]control.DeviceDTO, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, fmt.Errorf("empty socket path")
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	client := control.NewClient(socketPath, nil)
	return client.Devices(qCtx)
}

func defaultTestMySQL(ctx context.Context, cfg config.MySQLConfig) error {
	testCfg := cfg
	testCfg.ConnectRetries = 1
	testCfg.ConnectRetryInterval = time.Second
	tCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	st, err := store.OpenMySQL(tCtx, testCfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	health := st.DBHealth()
	if !health.Online {
		if health.LastError != "" {
			return fmt.Errorf("%s", health.LastError)
		}
		return fmt.Errorf("MySQL 连接未就绪")
	}
	return nil
}

func defaultVerifyTelegram(ctx context.Context, cfg config.TelegramConfig) (notifier.BotIdentity, error) {
	c, err := notifier.NewTelegramClient(cfg)
	if err != nil {
		return notifier.BotIdentity{}, err
	}
	tCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	return c.GetMe(tCtx)
}

func defaultFetchTelegramChats(ctx context.Context, cfg config.TelegramConfig) ([]notifier.MessageChat, error) {
	c, err := notifier.NewTelegramClient(cfg)
	if err != nil {
		return nil, err
	}
	tCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	return c.GetRecentChats(tCtx)
}

func defaultSendTelegramTest(ctx context.Context, cfg config.TelegramConfig, htmlText string) error {
	c, err := notifier.NewTelegramClient(cfg)
	if err != nil {
		return err
	}
	tCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, chatID := range cfg.ChatIDs {
		id := strings.TrimSpace(chatID)
		if id == "" {
			continue
		}
		if err := c.SendReplyHTML(tCtx, id, 0, htmlText); err != nil {
			return fmt.Errorf("chat_id %s: %w", id, err)
		}
	}
	return nil
}

func defaultConfigFilePath() string {
	if _, err := os.Stat("config.yaml"); err == nil {
		return "config.yaml"
	}
	if _, err := os.Stat("/etc/gammu-smsd-go/config.yaml"); err == nil {
		return "/etc/gammu-smsd-go/config.yaml"
	}
	if st, err := os.Stat("/etc/gammu-smsd-go"); err == nil && st.IsDir() {
		return "/etc/gammu-smsd-go/config.yaml"
	}
	return "config.yaml"
}

// PortCandidate represents one discovered Linux serial port and its optional /dev/serial/by-id symlink.
type PortCandidate struct {
	Port     string
	ByIDPath string
}

// ScannedPort holds the combined AT/daemon probe result for a single physical TTY port.
type ScannedPort struct {
	Port         string `json:"port"`
	ByIDPath     string `json:"by_id_path,omitempty"`
	Source       string `json:"source"`
	ATResponsive bool   `json:"at_responsive"`
	Manufacturer string `json:"manufacturer,omitempty"`
	Model        string `json:"model,omitempty"`
	IMEI         string `json:"imei,omitempty"`
	SIMState     string `json:"sim_state,omitempty"`
	ICCID        string `json:"iccid,omitempty"`
	PhoneNumber  string `json:"phone_number,omitempty"`
	DuplicateOf  string `json:"duplicate_of,omitempty"`
	Recommended  bool   `json:"recommended"`
	ProbeError   string `json:"probe_error,omitempty"`
}

// ScanOptions configures TTY port discovery and AT probing.
type ScanOptions struct {
	Connection  string
	ExtraPorts  []string
	OnlyPorts   []string
	ICCIDATCmd  string
	NumberATCmd string
	SocketPath  string
}

// DiscoverLinuxSerialCandidates enumerates /dev/ttyUSB*, /dev/ttyACM*, /dev/ttyAMA*,
// maps unique /dev/serial/by-id/* symlinks, and merges any extra configured ports.
func DiscoverLinuxSerialCandidates(extraPorts []string) []PortCandidate {
	byIDMap := make(map[string]string)
	byIDCount := make(map[string]int)
	if byIDs, err := filepath.Glob("/dev/serial/by-id/*"); err == nil {
		sort.Strings(byIDs)
		for _, link := range byIDs {
			target, err := filepath.EvalSymlinks(link)
			if err != nil || target == "" {
				continue
			}
			byIDCount[target]++
			if byIDCount[target] == 1 {
				byIDMap[target] = link
			} else {
				delete(byIDMap, target)
			}
		}
	}

	seen := make(map[string]struct{})
	var rawPorts []string
	addPort := func(p string) {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return
		}
		resolved := trimmed
		if target, err := filepath.EvalSymlinks(trimmed); err == nil && target != "" {
			resolved = target
			if strings.HasPrefix(trimmed, "/dev/serial/by-id/") && byIDMap[resolved] == "" {
				byIDMap[resolved] = trimmed
			}
		}
		if _, dup := seen[resolved]; dup {
			return
		}
		seen[resolved] = struct{}{}
		rawPorts = append(rawPorts, resolved)
	}

	for _, pattern := range []string{"/dev/ttyUSB*", "/dev/ttyACM*", "/dev/ttyAMA*"} {
		if matches, err := filepath.Glob(pattern); err == nil {
			for _, m := range matches {
				addPort(m)
			}
		}
	}
	for target := range byIDMap {
		addPort(target)
	}
	for _, extra := range extraPorts {
		addPort(extra)
	}

	sort.Slice(rawPorts, func(i, j int) bool {
		return naturalLess(rawPorts[i], rawPorts[j])
	})

	out := make([]PortCandidate, 0, len(rawPorts))
	for _, p := range rawPorts {
		out = append(out, PortCandidate{
			Port:     p,
			ByIDPath: byIDMap[p],
		})
	}
	return out
}

// ScanPorts discovers candidate TTY ports, reuses live snapshots from a running daemon
// (avoiding serial fd contention), probes free ports via AT commands, and flags duplicate
// secondary AT ports sharing the same physical modem IMEI or SIM ICCID.
func ScanPorts(ctx context.Context, opts ScanOptions, deps Dependencies) ([]ScannedPort, bool) {
	conn := strings.TrimSpace(opts.Connection)
	if conn == "" {
		conn = "at115200"
	}

	daemonByPort := make(map[string]control.DeviceDTO)
	daemonRunning := false
	if opts.SocketPath != "" {
		if devs, err := deps.FetchDaemonDevices(ctx, opts.SocketPath); err == nil {
			daemonRunning = true
			for _, d := range devs {
				key := canonicalPortPath(d.Port)
				if key != "" {
					daemonByPort[key] = d
				}
			}
		}
	}

	var candidates []PortCandidate
	if len(opts.OnlyPorts) > 0 {
		seen := make(map[string]struct{}, len(opts.OnlyPorts))
		for _, p := range opts.OnlyPorts {
			trimmed := strings.TrimSpace(p)
			if trimmed == "" {
				continue
			}
			if _, dup := seen[trimmed]; dup {
				continue
			}
			seen[trimmed] = struct{}{}
			candidates = append(candidates, PortCandidate{Port: trimmed})
		}
	} else {
		extra := append([]string(nil), opts.ExtraPorts...)
		for _, d := range daemonByPort {
			extra = append(extra, d.Port)
		}
		candidates = deps.DiscoverCandidates(extra)
	}

	results := make([]ScannedPort, 0, len(candidates))
	for _, cand := range candidates {
		if ctx.Err() != nil {
			break
		}
		sp := ScannedPort{
			Port:     cand.Port,
			ByIDPath: cand.ByIDPath,
		}

		canonKey := canonicalPortPath(cand.Port)
		if d, ok := daemonByPort[canonKey]; ok && d.State == "online" {
			sp.Source = "daemon"
			sp.ATResponsive = true
			sp.IMEI = d.IMEI
			sp.ICCID = d.ICCID
			sp.PhoneNumber = d.PhoneNumber
			sp.Model = d.NetName
			if d.ICCID != "" || d.PhoneNumber != "" || d.NetName != "" {
				sp.SIMState = "READY"
			}
			results = append(results, sp)
			continue
		}

		sp.Source = "serial-at"
		info, err := deps.ProbePort(cand.Port, conn, opts.ICCIDATCmd, opts.NumberATCmd)
		if err != nil {
			sp.ProbeError = err.Error()
		} else {
			sp.ATResponsive = info.ATResponsive
			sp.Manufacturer = info.Manufacturer
			sp.Model = info.Model
			sp.IMEI = info.IMEI
			sp.SIMState = info.SIMState
			sp.ICCID = info.ICCID
			sp.PhoneNumber = info.PhoneNumber
		}
		results = append(results, sp)
	}

	markDuplicateModemPorts(results)
	return results, daemonRunning
}

func markDuplicateModemPorts(ports []ScannedPort) {
	seenIMEI := make(map[string]string)
	seenICCID := make(map[string]string)

	for i := range ports {
		p := &ports[i]
		if !p.ATResponsive {
			p.Recommended = false
			continue
		}
		if p.IMEI != "" {
			if first, dup := seenIMEI[p.IMEI]; dup {
				p.DuplicateOf = first
				p.Recommended = false
				continue
			}
		}
		canonICCID := config.CanonicalICCID(p.ICCID)
		if canonICCID != "" {
			if first, dup := seenICCID[canonICCID]; dup {
				p.DuplicateOf = first
				p.Recommended = false
				continue
			}
		}
		if p.IMEI != "" {
			seenIMEI[p.IMEI] = p.Port
		}
		if canonICCID != "" {
			seenICCID[canonICCID] = p.Port
		}
		p.Recommended = true
	}
}

func canonicalPortPath(port string) string {
	trimmed := strings.TrimSpace(port)
	if trimmed == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(trimmed); err == nil && resolved != "" {
		return resolved
	}
	return trimmed
}

// GuessCarrierFromICCID returns a concise alias prefix and Chinese label prefix based on
// standard Chinese telecom ICCID IIN prefixes, falling back to generic ("sim", "SIM卡").
func GuessCarrierFromICCID(iccid string) (aliasPrefix, labelPrefix string) {
	canon := config.CanonicalICCID(iccid)
	if len(canon) < 6 {
		return "sim", "SIM卡"
	}
	switch canon[:6] {
	case "898600", "898602", "898604", "898607", "898608":
		return "yd", "移动卡"
	case "898601", "898606", "898609":
		return "lt", "联通卡"
	case "898603", "898611":
		return "dx", "电信卡"
	case "898615":
		return "gd", "广电卡"
	default:
		return "sim", "SIM卡"
	}
}

// RunScanCLI executes `gammu-smsd-go scan` (alias `probe`) to inspect local TTY modems and SIM ICCIDs.
func RunScanCLI(ctx context.Context, args []string, stdout, stderr io.Writer, rawDeps *Dependencies) int {
	deps := rawDeps.withDefaults()

	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output scan results as JSON")
	conn := fs.String("connection", "at115200", "AT connection/baud string for probing (e.g. at115200)")
	portsFlag := fs.String("ports", "", "comma-separated TTY ports to probe (default: auto-discover)")
	iccidCmd := fs.String("iccid-cmd", "", "optional custom AT command to query ICCID")
	numberCmd := fs.String("number-cmd", "", "optional custom AT command to query subscriber phone number")
	sockFlag := fs.String("socket", "", "optional running daemon control socket path")
	cfgFlag := fs.String("config", "", "optional config.yaml path to read configured ports/control_socket")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var onlyPorts []string
	if strings.TrimSpace(*portsFlag) != "" {
		for _, p := range strings.Split(*portsFlag, ",") {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				onlyPorts = append(onlyPorts, trimmed)
			}
		}
	}

	var extraPorts []string
	if strings.TrimSpace(*cfgFlag) != "" {
		if cfg, err := config.LoadLenient(*cfgFlag); err == nil {
			for _, d := range cfg.Devices {
				extraPorts = append(extraPorts, d.Port)
			}
		}
	}

	sockPath := control.DiscoverClientSocketPath(*sockFlag, *cfgFlag)
	scanned, daemonRunning := ScanPorts(ctx, ScanOptions{
		Connection:  *conn,
		ExtraPorts:  extraPorts,
		OnlyPorts:   onlyPorts,
		ICCIDATCmd:  *iccidCmd,
		NumberATCmd: *numberCmd,
		SocketPath:  sockPath,
	}, deps)

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(scanned); err != nil {
			fmt.Fprintf(stderr, "输出 JSON 失败：%v\n", err)
			return 1
		}
		return 0
	}

	if daemonRunning {
		fmt.Fprintln(stdout, "提示：检测到 gammu-smsd-go 守护服务正在运行，已直接读取在线端口状态并探测其余空闲串口。")
	}
	if len(scanned) == 0 {
		fmt.Fprintln(stdout, "未发现可用 TTY 串口设备（可检查 USB 连接或使用 -ports /dev/ttyUSB0 手动指定）。")
		return 0
	}

	renderScannedPortsTable(stdout, scanned, false)
	return 0
}

func renderScannedPortsTable(w io.Writer, ports []ScannedPort, numbered bool) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if numbered {
		fmt.Fprintln(tw, "#\tPORT\tAT\tSIM\tICCID\tPHONE_NUMBER\tMODEL/IMEI\tNOTE")
	} else {
		fmt.Fprintln(tw, "PORT\tSOURCE\tAT\tSIM\tICCID\tPHONE_NUMBER\tMODEL/IMEI\tNOTE")
	}
	for i, p := range ports {
		atStr := "NO"
		if p.ATResponsive {
			atStr = "OK"
		}
		simStr := dashVal(p.SIMState)
		if simStr == "-" && (p.ICCID != "" || p.PhoneNumber != "") {
			simStr = "READY"
		}
		modelIMEI := formatModelIMEI(p.Manufacturer, p.Model, p.IMEI)
		note := "-"
		switch {
		case p.ProbeError != "":
			note = p.ProbeError
		case p.DuplicateOf != "":
			note = fmt.Sprintf("同模组备用口(与 %s 重复)", p.DuplicateOf)
		case p.Recommended && p.Source == "daemon":
			note = "推荐(运行中服务)"
		case p.Recommended:
			note = "推荐"
		case !p.ATResponsive:
			note = "非AT口/无响应"
		}
		if numbered {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				i+1, p.Port, atStr, simStr, dashVal(p.ICCID), dashVal(p.PhoneNumber), modelIMEI, note)
		} else {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				p.Port, p.Source, atStr, simStr, dashVal(p.ICCID), dashVal(p.PhoneNumber), modelIMEI, note)
		}
	}
	_ = tw.Flush()
}

func formatModelIMEI(mfr, model, imei string) string {
	var parts []string
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(mfr)
	}
	if m != "" {
		parts = append(parts, m)
	}
	if imei != "" {
		parts = append(parts, imei)
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " / ")
}

func dashVal(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return strings.TrimSpace(s)
}

// naturalLess compares two strings with embedded integer awareness so /dev/ttyUSB2 < /dev/ttyUSB10.
func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		ca, cb := a[ia], b[ib]
		if isASCIIByteDigit(ca) && isASCIIByteDigit(cb) {
			naStart, nbStart := ia, ib
			for ia < len(a) && isASCIIByteDigit(a[ia]) {
				ia++
			}
			for ib < len(b) && isASCIIByteDigit(b[ib]) {
				ib++
			}
			va, errA := strconv.Atoi(a[naStart:ia])
			vb, errB := strconv.Atoi(b[nbStart:ib])
			if errA == nil && errB == nil && va != vb {
				return va < vb
			}
			if a[naStart:ia] != b[nbStart:ib] {
				return a[naStart:ia] < b[nbStart:ib]
			}
			continue
		}
		if ca != cb {
			return ca < cb
		}
		ia++
		ib++
	}
	return len(a) < len(b)
}

func isASCIIByteDigit(b byte) bool {
	return b >= '0' && b <= '9'
}
