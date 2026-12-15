package wizard

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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
	"github.com/luuray/gammu_go/internal/worker"
)

// IsWizardSubcommand reports whether arg invokes the interactive configuration wizard.
func IsWizardSubcommand(arg string) bool {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "wizard", "init", "setup", "configure", "rebind":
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
	ProbePort          func(ctx context.Context, port, connection, iccidATCmd, numberATCmd string) (gammu.ATPortProbeInfo, error)
	FetchDaemonDevices func(ctx context.Context, socketPath string) ([]control.DeviceDTO, error)
	ProbeDaemonSIM     func(ctx context.Context, socketPath, port string) (gammu.SIMIdentity, error)
	InspectNode        worker.NodeInspector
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
	if out.InspectNode == nil {
		out.InspectNode = worker.DefaultNodeInspector
	}
	if out.ProbePort == nil {
		out.ProbePort = gammu.ProbeATPort
	}
	if out.FetchDaemonDevices == nil {
		out.FetchDaemonDevices = defaultFetchDaemonDevices
	}
	if out.ProbeDaemonSIM == nil {
		out.ProbeDaemonSIM = func(ctx context.Context, socketPath, port string) (gammu.SIMIdentity, error) {
			return control.NewClient(socketPath, nil).ProbeSIM(ctx, port)
		}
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
	tCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return store.PingMySQL(tCtx, cfg.DSN)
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

// PortCandidate represents one Linux serial port and its optional udev links.
type PortCandidate struct {
	Port     string
	ByIDPath string
	ByPath   string
}

// ScannedPort holds the combined AT/daemon probe result for a single physical TTY port.
type ScannedPort struct {
	Port         string `json:"port"`
	ByIDPath     string `json:"by_id_path,omitempty"`
	ByPath       string `json:"by_path,omitempty"`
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
	node         worker.NodeIdentity
	probe        probeSettings
}

// ScanOptions configures TTY port discovery and AT probing.
type ScanOptions struct {
	Connection  string
	Devices     []config.DeviceConfig
	ExtraPorts  []string
	OnlyPorts   []string
	ICCIDATCmd  string
	NumberATCmd string
	SocketPath  string
	LiveSIM     bool
	// Non-nil for in-process USB rescans. Values are fresh worker reads.
	usbOwned map[worker.NodeIdentity]string
}

type probeSettings struct {
	connection, iccidCmd, numberCmd string
}

func (opts ScanOptions) settings(d config.DeviceConfig) probeSettings {
	s := probeSettings{d.Connection, d.ICCIDATCmd, d.NumberATCmd}
	if conn := strings.TrimSpace(opts.Connection); conn != "" {
		s.connection = conn
	}
	if s.connection == "" {
		s.connection = "at115200"
	}
	if opts.ICCIDATCmd != "" {
		s.iccidCmd = opts.ICCIDATCmd
	}
	if opts.NumberATCmd != "" {
		s.numberCmd = opts.NumberATCmd
	}
	return s
}

// Try the port's own settings first. After a move the old path may be gone
// or occupied by a different modem, so retry distinct configured profiles.
func probeSerial(ctx context.Context, deps Dependencies, port string, preferred probeSettings, profiles []probeSettings) (gammu.ATPortProbeInfo, probeSettings, error) {
	var best gammu.ATPortProbeInfo
	used := preferred
	for i, settings := range append([]probeSettings{preferred}, profiles...) {
		if i > 0 && settings == preferred {
			continue
		}
		if best.PhoneNumber != "" && (settings.iccidCmd == "" || settings.iccidCmd == used.iccidCmd) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return best, used, err
		}
		info, err := deps.ProbePort(ctx, port, settings.connection, settings.iccidCmd, settings.numberCmd)
		if err != nil {
			if best.ATResponsive {
				break
			}
			return info, settings, err
		}
		if info.ATResponsive {
			if info.ICCID != "" || info.SIMState == "NOT_INSERTED" {
				return info, settings, nil
			}
			if !best.ATResponsive || (best.PhoneNumber == "" && info.PhoneNumber != "") {
				best, used = info, settings
			}
		}
	}
	return best, used, nil
}

// DiscoverLinuxSerialCandidates merges local TTYs, udev links and configured ports.
func DiscoverLinuxSerialCandidates(extraPorts []string) []PortCandidate {
	return serialCandidates("/dev", extraPorts, false)
}

func serialLinks(dir string, uniqueOnly bool) map[string]string {
	links := make(map[string]string)
	// Glob is sorted. udev may publish multiple by-path variants for the
	// same USB interface; keep the first unless a specific link was requested.
	matches, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, link := range matches {
		target, err := filepath.EvalSymlinks(link)
		if err != nil || target == link {
			continue
		}
		if _, seen := links[target]; !seen {
			links[target] = link
		} else if uniqueOnly {
			links[target] = ""
		}
	}
	return links
}

func serialCandidates(devDir string, ports []string, only bool) []PortCandidate {
	idDir := filepath.Join(devDir, "serial/by-id")
	pathDir := filepath.Join(devDir, "serial/by-path")
	byID := serialLinks(idDir, true)
	byPath := serialLinks(pathDir, false)

	var out []PortCandidate
	seen := make(map[string]bool)
	addPort := func(port string) {
		port = strings.TrimSpace(port)
		target := canonicalPortPath(port)
		if target == "" || seen[target] {
			return
		}
		seen[target] = true
		cand := PortCandidate{Port: target, ByIDPath: byID[target], ByPath: byPath[target]}
		if target != port {
			switch filepath.Dir(port) {
			case idDir:
				if cand.ByIDPath == "" {
					cand.ByIDPath = port
				}
			case pathDir:
				cand.ByPath = port
			}
		}
		if only {
			cand.Port = port
		}
		out = append(out, cand)
	}
	for _, port := range ports {
		addPort(port)
	}
	if only {
		return out
	}
	for _, pattern := range []string{"ttyUSB*", "ttyACM*", "ttyAMA*"} {
		matches, _ := filepath.Glob(filepath.Join(devDir, pattern))
		for _, m := range matches {
			addPort(m)
		}
	}
	for target, link := range byID {
		if link != "" {
			addPort(target)
		}
	}
	for target := range byPath {
		addPort(target)
	}
	sort.Slice(out, func(i, j int) bool {
		return naturalLess(out[i].Port, out[j].Port)
	})
	return out
}

// ScanPorts discovers candidate TTY ports, reuses live snapshots from a running daemon
// (avoiding serial fd contention), probes free ports via AT commands, and flags duplicate
// secondary AT ports sharing the same physical modem IMEI or SIM ICCID.
func ScanPorts(ctx context.Context, opts ScanOptions, deps Dependencies) ([]ScannedPort, bool) {
	byPort := make(map[string]probeSettings)
	var profiles []probeSettings
	for _, d := range opts.Devices {
		s := opts.settings(d)
		byPort[canonicalPortPath(d.Port)] = s
		if !slices.Contains(profiles, s) {
			profiles = append(profiles, s)
		}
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
		candidates = serialCandidates("/dev", opts.OnlyPorts, true)
	} else {
		extra := append([]string(nil), opts.ExtraPorts...)
		for _, d := range opts.Devices {
			extra = append(extra, d.Port)
		}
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
		if opts.usbOwned != nil && !isUSBSerial(cand) {
			continue
		}
		sp := ScannedPort{
			Port:     cand.Port,
			ByIDPath: cand.ByIDPath,
			ByPath:   cand.ByPath,
		}

		canonKey := canonicalPortPath(cand.Port)
		var known bool
		if sp.probe, known = byPort[canonKey]; !known {
			sp.probe = opts.settings(config.DeviceConfig{})
		}
		if opts.LiveSIM {
			node, err := deps.InspectNode(cand.Port)
			if err != nil {
				sp.ProbeError = err.Error()
				results = append(results, sp)
				continue
			}
			sp.node = node
			if iccid, owned := opts.usbOwned[node]; owned {
				sp.Source, sp.ICCID, sp.ATResponsive = "daemon", iccid, iccid != ""
				results = append(results, sp)
				continue
			}
		}
		if d, ok := daemonByPort[canonKey]; ok && d.State == "online" {
			sp.Source = "daemon"
			sp.ATResponsive = true
			sp.IMEI = d.IMEI
			if opts.LiveSIM {
				live, err := deps.ProbeDaemonSIM(ctx, opts.SocketPath, d.Port)
				if current, statErr := deps.InspectNode(d.Port); err == nil && (statErr != nil || current != sp.node) {
					err = fmt.Errorf("串口 %s 已发生变化，请重新扫描", d.Port)
				}
				if err != nil {
					sp.ProbeError = fmt.Sprintf("守护进程实时读卡失败：%v", err)
					sp.ATResponsive = false
				} else {
					sp.ICCID, sp.PhoneNumber = live.ICCID, live.PhoneNumber
				}
			} else {
				sp.ICCID, sp.PhoneNumber = d.ICCID, d.PhoneNumber
			}
			sp.Model = d.NetName
			if sp.ICCID != "" || sp.PhoneNumber != "" || (!opts.LiveSIM && d.NetName != "") {
				sp.SIMState = "READY"
			}
			results = append(results, sp)
			continue
		}

		sp.Source = "serial-at"
		info, settings, err := probeSerial(ctx, deps, cand.Port, sp.probe, profiles)
		sp.probe = settings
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
	conn := fs.String("connection", "", "override per-device AT connection/baud (default: configured or at115200)")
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

	var devices []config.DeviceConfig
	if strings.TrimSpace(*cfgFlag) != "" {
		if cfg, err := config.LoadLenient(*cfgFlag); err == nil {
			devices = cfg.Devices
		}
	}

	sockPath := control.DiscoverClientSocketPath(*sockFlag, *cfgFlag)
	scanned, daemonRunning := ScanPorts(ctx, ScanOptions{
		Connection:  *conn,
		Devices:     devices,
		OnlyPorts:   onlyPorts,
		ICCIDATCmd:  *iccidCmd,
		NumberATCmd: *numberCmd,
		SocketPath:  sockPath,
	}, deps)

	if ctx.Err() != nil {
		return 130
	}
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
	for _, p := range ports {
		if p.ByPath != "" && p.ByPath != p.Port {
			fmt.Fprintf(w, "  %s → %s\n", p.Port, p.ByPath)
		}
	}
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
