package wizard

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/control"
	"github.com/luuray/gammu_go/internal/notifier"
)

var (
	errUserAbort   = errors.New("user aborted wizard")
	errDoubleCtrlC = errors.New("user pressed Ctrl-C twice")
)

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (sw *syncWriter) Write(p []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.w.Write(p)
}

type lineResult struct {
	line string
	err  error
}

type prompter struct {
	r            *bufio.Reader
	out          io.Writer
	reqCh        chan struct{}
	resCh        chan lineResult
	doneCh       chan struct{}
	abortCh      chan struct{}
	firstCtrlCCh chan struct{}
	ctrlCWindow  time.Duration
	cancelCtx    context.CancelFunc

	mu            sync.Mutex
	inFlight      bool
	waitingPrompt string
	lastInterrupt time.Time
	aborted       bool
	abortErr      error
	closed        bool
}

func newPrompter(r io.Reader, out io.Writer, ctrlCWindow time.Duration, cancelCtx context.CancelFunc) *prompter {
	if ctrlCWindow <= 0 {
		ctrlCWindow = 5 * time.Second
	}
	p := &prompter{
		r:            bufio.NewReader(r),
		out:          out,
		reqCh:        make(chan struct{}, 1),
		resCh:        make(chan lineResult, 1),
		doneCh:       make(chan struct{}),
		abortCh:      make(chan struct{}),
		firstCtrlCCh: make(chan struct{}, 1),
		ctrlCWindow:  ctrlCWindow,
		cancelCtx:    cancelCtx,
	}
	go p.readLoop()
	return p
}

func (p *prompter) readLoop() {
	for {
		select {
		case <-p.doneCh:
			return
		case <-p.reqCh:
			line, err := p.r.ReadString('\n')
			select {
			case p.resCh <- lineResult{line: line, err: err}:
			case <-p.doneCh:
				return
			}
		}
	}
}

func (p *prompter) close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.doneCh)
	}
	p.mu.Unlock()
}

func (p *prompter) isAborted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.aborted
}

func (p *prompter) abortError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.abortErr != nil {
		return p.abortErr
	}
	return errUserAbort
}

func (p *prompter) triggerAbortLocked(err error) {
	if p.aborted {
		return
	}
	p.aborted = true
	p.abortErr = err
	close(p.abortCh)
	if p.cancelCtx != nil {
		p.cancelCtx()
	}
}

func (p *prompter) handleSignal(sig os.Signal) {
	if sig == syscall.SIGTERM {
		p.mu.Lock()
		p.triggerAbortLocked(errUserAbort)
		p.mu.Unlock()
		return
	}

	// SIGINT / Ctrl-C: require pressing twice within ctrlCWindow to abort.
	now := time.Now()
	p.mu.Lock()
	if p.aborted || p.closed {
		p.mu.Unlock()
		return
	}
	if !p.lastInterrupt.IsZero() && now.Sub(p.lastInterrupt) <= p.ctrlCWindow {
		p.triggerAbortLocked(errDoubleCtrlC)
		p.mu.Unlock()
		return
	}

	p.lastInterrupt = now
	waiting := p.waitingPrompt != ""
	p.mu.Unlock()

	if waiting {
		select {
		case p.firstCtrlCCh <- struct{}{}:
		default:
		}
	} else {
		fmt.Fprintln(p.out, "\n(提示：再按一次 Ctrl+C 停止并退出配置向导)")
	}
}

func (p *prompter) readRawLine(displayPrompt string) (string, error) {
	fmt.Fprint(p.out, displayPrompt)

	p.mu.Lock()
	if p.aborted {
		err := p.abortErr
		p.mu.Unlock()
		if err == nil {
			err = errUserAbort
		}
		return "", err
	}
	p.waitingPrompt = displayPrompt
	needReq := !p.inFlight
	if needReq {
		p.inFlight = true
	}
	p.mu.Unlock()

	if needReq {
		select {
		case p.reqCh <- struct{}{}:
		case <-p.abortCh:
			p.mu.Lock()
			p.waitingPrompt = ""
			p.mu.Unlock()
			return "", p.abortError()
		}
	}

	for {
		select {
		case <-p.abortCh:
			p.mu.Lock()
			p.waitingPrompt = ""
			p.mu.Unlock()
			return "", p.abortError()
		case <-p.firstCtrlCCh:
			fmt.Fprintf(p.out, "\n(提示：再按一次 Ctrl+C 停止并退出配置向导，或继续输入)\n%s", displayPrompt)
		case res := <-p.resCh:
			p.mu.Lock()
			p.inFlight = false
			p.waitingPrompt = ""
			p.lastInterrupt = time.Time{}
			aborted := p.aborted
			abortErr := p.abortErr
			p.mu.Unlock()
			if aborted {
				if abortErr == nil {
					abortErr = errUserAbort
				}
				return "", abortErr
			}
			return res.line, res.err
		}
	}
}

func (p *prompter) askLine(prompt, defaultVal string) (string, error) {
	display := fmt.Sprintf("%s: ", prompt)
	if defaultVal != "" {
		display = fmt.Sprintf("%s [%s]: ", prompt, defaultVal)
	}
	line, err := p.readRawLine(display)
	if err != nil {
		if errors.Is(err, io.EOF) {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				return trimmed, nil
			}
			return "", errUserAbort
		}
		return "", err
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return defaultVal, nil
	}
	return trimmed, nil
}

func (p *prompter) askLineAllowClear(prompt, defaultVal string) (string, error) {
	display := fmt.Sprintf("%s: ", prompt)
	if defaultVal != "" {
		display = fmt.Sprintf("%s [%s] (输入 - 清空): ", prompt, defaultVal)
	}
	line, err := p.readRawLine(display)
	if err != nil {
		if errors.Is(err, io.EOF) {
			trimmed := strings.TrimSpace(line)
			if trimmed == "-" {
				return "", nil
			}
			if trimmed != "" {
				return trimmed, nil
			}
			return "", errUserAbort
		}
		return "", err
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "-" {
		return "", nil
	}
	if trimmed == "" {
		return defaultVal, nil
	}
	return trimmed, nil
}

func (p *prompter) askYesNo(prompt string, defaultYes bool) (bool, error) {
	hint := "y/N"
	if defaultYes {
		hint = "Y/n"
	}
	display := fmt.Sprintf("%s [%s]: ", prompt, hint)
	for {
		line, err := p.readRawLine(display)
		if err != nil {
			if errors.Is(err, io.EOF) {
				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					return false, errUserAbort
				}
				line = trimmed
			} else {
				return false, err
			}
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans == "" {
			return defaultYes, nil
		}
		switch ans {
		case "y", "yes", "1", "true":
			return true, nil
		case "n", "no", "0", "false":
			return false, nil
		default:
			fmt.Fprintln(p.out, "请输入 y 或 n。")
		}
	}
}

// RunWizardCLI runs the interactive configuration wizard (`gammu-smsd-go wizard` / `init` / `setup`).
func RunWizardCLI(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	version string,
	rawDeps *Dependencies,
) int {
	deps := rawDeps.withDefaults()

	fs := flag.NewFlagSet("wizard", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "target config.yaml path")
	onlyFlag := fs.String("only", "", "optional section filter: all | sims | devices | rebind | mysql | telegram")
	formatFlag := fs.String("format", "keep", "serial rebind link format: keep | by-path | by-id")
	connFlag := fs.String("connection", "at115200", "default libgammu AT connection string")
	sockFlag := fs.String("socket", "", "optional running daemon control socket path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "不支持的参数：%s\n", fs.Arg(0))
		return 2
	}

	wizardCtx, cancelWizard := context.WithCancel(ctx)
	defer cancelWizard()

	safeOut := &syncWriter{w: stdout}
	p := newPrompter(stdin, safeOut, deps.CtrlCWindow, cancelWizard)
	defer p.close()

	sigCh := deps.SignalCh
	if sigCh == nil {
		osSigCh := make(chan os.Signal, 4)
		signal.Notify(osSigCh, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(osSigCh)
		sigCh = osSigCh
	}

	sigDone := make(chan struct{})
	go func() {
		defer close(sigDone)
		for {
			select {
			case <-p.doneCh:
				return
			case <-wizardCtx.Done():
				p.mu.Lock()
				p.triggerAbortLocked(errUserAbort)
				p.mu.Unlock()
				return
			case sig, ok := <-sigCh:
				if !ok {
					return
				}
				p.handleSignal(sig)
			}
		}
	}()
	defer func() {
		p.close()
		<-sigDone
	}()

	stdout = safeOut

	fmt.Fprintf(stdout, "==================================================\n")
	fmt.Fprintf(stdout, "  gammu-smsd-go 交互式配置向导 (%s)\n", version)
	fmt.Fprintf(stdout, "  自动扫描 TTY 串口、读取 SIM ICCID/手机号并生成配置\n")
	fmt.Fprintf(stdout, "  提示：连按两次 Ctrl+C 可随时停止并退出向导\n")
	fmt.Fprintf(stdout, "==================================================\n\n")

	// 1. Determine target config file path.
	targetPath := strings.TrimSpace(*cfgFlag)
	if targetPath == "" {
		defPath := deps.DefaultConfigPath()
		chosen, err := p.askLine("配置文件保存路径", defPath)
		if err != nil {
			return handleWizardError(err, stderr)
		}
		targetPath = chosen
	}

	// 2. Load existing config (leniently) if present.
	cfg := &config.Config{}
	cfg.ApplyDefaults()
	existingFile := false
	isTemplate := true

	if _, err := os.Stat(targetPath); err == nil {
		existingFile = true
		loaded, loadErr := config.LoadLenient(targetPath)
		if loadErr != nil {
			fmt.Fprintf(stdout, "提示：现有文件 %s 解析失败（%v），将从默认模板重新生成。\n", targetPath, loadErr)
		} else {
			cfg = loaded
			isTemplate = config.LooksLikeTemplateConfig(cfg)
			if isTemplate {
				fmt.Fprintf(stdout, "检测到 %s 仍为示例模板配置。\n\n", targetPath)
			} else {
				fmt.Fprintf(stdout, "已加载现有配置 %s（串口: %d 个，已绑定 SIM 档案: %d 个）。\n\n",
					targetPath, len(cfg.Devices), len(cfg.SIMs))
			}
		}
	} else {
		fmt.Fprintf(stdout, "将创建新配置文件：%s\n\n", targetPath)
	}

	// 3. Choose wizard scope.
	mode, err := selectWizardMode(p, stdout, strings.TrimSpace(*onlyFlag), existingFile && !isTemplate)
	if err != nil {
		return handleWizardError(err, stderr)
	}

	sockPath := control.DiscoverClientSocketPath(*sockFlag, targetPath)
	var scanned []ScannedPort
	var checks []bindingCheck
	daemonRunning := false

	// 4. TTY discovery & selection.
	if mode == "rebind" {
		opts := deviceScanOptions(cfg, *connFlag, sockPath)
		checks, daemonRunning, err = runRebind(wizardCtx, p, stdout, cfg, opts, *formatFlag, deps)
		if err != nil {
			return handleWizardError(err, stderr)
		}
		if len(checks) == 0 {
			fmt.Fprintln(stdout, "没有可更新的串口绑定，未写入配置。")
			return 0
		}
	} else {
		cfg.SIMs = config.FilterPlaceholderSIMs(cfg.SIMs)
	}
	if mode == "all" || mode == "devices_sims" {
		scanned, daemonRunning, err = runDeviceScanAndSelect(wizardCtx, p, stdout, cfg, *connFlag, sockPath, deps)
		if err != nil {
			return handleWizardError(err, stderr)
		}
	}

	// 5. SIM ICCID / alias / phone_number wizard.
	if mode == "all" || mode == "devices_sims" || mode == "sims_only" {
		if err := runSIMProfilesStep(p, stdout, cfg, scanned, mode == "sims_only"); err != nil {
			return handleWizardError(err, stderr)
		}
	}

	// 6. MySQL setup & test.
	if mode == "all" || mode == "mysql" {
		if err := runMySQLStep(wizardCtx, p, stdout, cfg, deps); err != nil {
			return handleWizardError(err, stderr)
		}
	}

	// 7. Telegram Bot setup & test.
	if mode == "all" || mode == "telegram" {
		if err := runTelegramStep(wizardCtx, p, stdout, cfg, deps); err != nil {
			return handleWizardError(err, stderr)
		}
	}

	// 8. Validate, preview summary, and save atomically with backup.
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(stderr, "\n配置校验未通过：%v\n", err)
		fmt.Fprintln(stderr, "提示：请确认至少配置了 1 个串口、有效的 MySQL DSN，并在启用 Telegram 时填写 Bot Token 与 Chat ID。")
		return 1
	}

	yamlBytes, err := config.MarshalCommentedYAML(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "\n生成 YAML 配置失败：%v\n", err)
		return 1
	}

	printConfigSummary(stdout, targetPath, cfg)

	confirm, err := p.askYesNo(fmt.Sprintf("确认写入配置文件 %s？", targetPath), true)
	if err != nil {
		return handleWizardError(err, stderr)
	}
	if !confirm {
		fmt.Fprintln(stdout, "已取消写入，未修改任何文件。")
		return 0
	}

	if len(checks) > 0 {
		if err := verifyBindings(checks, cfg.Devices, deps.InspectNode); err != nil {
			return handleWizardError(err, stderr)
		}
	}
	backupPath, err := config.WriteFileAtomic(targetPath, yamlBytes, true)
	if err != nil {
		fmt.Fprintf(stderr, "写入配置文件失败：%v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "\n配置已成功写入：%s\n", targetPath)
	if backupPath != "" {
		fmt.Fprintf(stdout, "原配置已自动备份至：%s\n", backupPath)
	}
	if daemonRunning {
		fmt.Fprintln(stdout, "\n下一步：检测到守护服务正在运行，请重启服务使新配置生效：")
		fmt.Fprintln(stdout, "  sudo systemctl restart gammu-smsd-go")
		fmt.Fprintln(stdout, "  gammu-smsd-go devices")
	} else {
		fmt.Fprintln(stdout, "\n下一步：启动守护服务并验证 SIM 卡与串口映射：")
		fmt.Fprintln(stdout, "  sudo systemctl enable --now gammu-smsd-go")
		fmt.Fprintln(stdout, "  gammu-smsd-go status")
		fmt.Fprintln(stdout, "  gammu-smsd-go devices")
	}
	return 0
}

func handleWizardError(err error, stderr io.Writer) int {
	if errors.Is(err, errDoubleCtrlC) {
		fmt.Fprintln(stderr, "\n已收到两次 Ctrl+C，已停止配置向导，未修改配置文件。")
		return 130
	}
	if errors.Is(err, errUserAbort) {
		fmt.Fprintln(stderr, "\n已中止配置向导，未修改配置文件。")
		return 130
	}
	fmt.Fprintf(stderr, "\n配置向导执行出错：%v\n", err)
	return 1
}

func selectWizardMode(p *prompter, out io.Writer, onlyFlag string, hasRealConfig bool) (string, error) {
	switch strings.ToLower(onlyFlag) {
	case "":
	case "all":
		return "all", nil
	case "sims", "sim", "iccid":
		return "devices_sims", nil
	case "sims-manual", "manual-sims":
		return "sims_only", nil
	case "devices", "tty", "ttys":
		return "devices_sims", nil
	case "rebind":
		return "rebind", nil
	case "mysql", "db":
		return "mysql", nil
	case "telegram", "tg":
		return "telegram", nil
	default:
		return "", fmt.Errorf("不支持的 -only 参数 %q（支持: all, sims, devices, rebind, mysql, telegram）", onlyFlag)
	}

	defChoice := "1"
	if hasRealConfig {
		defChoice = "2"
	}

	fmt.Fprintln(out, "请选择配置向导模式：")
	fmt.Fprintln(out, "  1) 完整配置向导（串口扫描 -> SIM 卡 ICCID/别名 -> MySQL -> Telegram）")
	fmt.Fprintln(out, "  2) 仅扫描串口并配置/更新 SIM 卡（ICCID / 手机号 / 快捷别名）")
	fmt.Fprintln(out, "  3) 仅手动新增/编辑 SIM 卡 ICCID 档案（不扫描串口）")
	fmt.Fprintln(out, "  4) 仅修改 MySQL 数据库配置")
	fmt.Fprintln(out, "  5) 仅修改 Telegram Bot 配置")
	fmt.Fprintln(out, "  6) 按 ICCID / 本机号码重绑定串口软链接（by-path / by-id）")

	for {
		choice, err := p.askLine("请输入选项编号 (1-6)", defChoice)
		if err != nil {
			return "", err
		}
		switch choice {
		case "1":
			return "all", nil
		case "2":
			return "devices_sims", nil
		case "3":
			return "sims_only", nil
		case "4":
			return "mysql", nil
		case "5":
			return "telegram", nil
		case "6":
			return "rebind", nil
		default:
			fmt.Fprintln(out, "请输入 1 到 6 之间的数字。")
		}
	}
}

func deviceScanOptions(cfg *config.Config, connection, socket string) ScanOptions {
	if strings.TrimSpace(connection) == "" {
		connection = "at115200"
	}
	if len(cfg.Devices) > 0 && cfg.Devices[0].Connection != "" {
		connection = cfg.Devices[0].Connection
	}
	opts := ScanOptions{Connection: connection, SocketPath: socket}
	for _, d := range cfg.Devices {
		opts.ExtraPorts = append(opts.ExtraPorts, d.Port)
		if opts.ICCIDATCmd == "" {
			opts.ICCIDATCmd = d.ICCIDATCmd
		}
		if opts.NumberATCmd == "" {
			opts.NumberATCmd = d.NumberATCmd
		}
	}
	return opts
}

func runDeviceScanAndSelect(
	ctx context.Context,
	p *prompter,
	out io.Writer,
	cfg *config.Config,
	defaultConn string,
	sockPath string,
	deps Dependencies,
) ([]ScannedPort, bool, error) {
	fmt.Fprintln(out, "\n--- 步骤 1：扫描 TTY 串口并探测 SIM 卡 ICCID ---")

	opts := deviceScanOptions(cfg, defaultConn, sockPath)
	connStr, err := p.askLine("libgammu 串口连接类型/波特率", opts.Connection)
	if err != nil {
		return nil, false, err
	}
	opts.Connection = connStr

	fmt.Fprintln(out, "正在扫描本地串口并通过 AT 指令探测模组 IMEI / SIM ICCID / 本机号...")
	scanned, daemonRunning := ScanPorts(ctx, opts, deps)
	if p.isAborted() || ctx.Err() != nil {
		return nil, daemonRunning, p.abortError()
	}

	if daemonRunning {
		fmt.Fprintln(out, "提示：检测到 gammu-smsd-go 守护服务正在运行，已直接复用在线串口状态（避免串口冲突）。")
	}

	if len(scanned) > 0 {
		fmt.Fprintln(out)
		renderScannedPortsTable(out, scanned, true)
		fmt.Fprintln(out)

		// If some primary AT ports responded OK without an ICCID (and SIM isn't explicitly absent),
		// offer a one-shot custom AT command retry.
		missingICCID := false
		for _, sp := range scanned {
			if sp.Recommended && sp.Source == "serial-at" && sp.ICCID == "" && sp.SIMState != "NOT_INSERTED" {
				missingICCID = true
				break
			}
		}
		if missingICCID {
			retryCustom, err := p.askYesNo("存在 AT 正常但未读出 ICCID 的串口，是否输入自定义 AT 指令重试探测？", false)
			if err != nil {
				return nil, daemonRunning, err
			}
			if retryCustom {
				opts.ICCIDATCmd, err = p.askLine("自定义 ICCID 查询 AT 指令（如 AT+QCCID，留空跳过）", opts.ICCIDATCmd)
				if err != nil {
					return nil, daemonRunning, err
				}
				opts.NumberATCmd, err = p.askLine("自定义本机号查询 AT 指令（如 AT+CNUM，留空跳过）", opts.NumberATCmd)
				if err != nil {
					return nil, daemonRunning, err
				}
				scanned, daemonRunning = ScanPorts(ctx, opts, deps)
				if p.isAborted() || ctx.Err() != nil {
					return nil, daemonRunning, p.abortError()
				}
				fmt.Fprintln(out)
				renderScannedPortsTable(out, scanned, true)
				fmt.Fprintln(out)
			}
		}
	} else {
		fmt.Fprintln(out, "未扫描到本地 /dev/ttyUSB* 或 /dev/ttyACM* 串口，可手动输入端口路径。")
	}

	// Build default recommended selection.
	var defaultIndices []int
	for i, sp := range scanned {
		if sp.Recommended {
			defaultIndices = append(defaultIndices, i+1)
		}
	}

	var selectedPorts []portSelection
	if len(scanned) > 0 {
		defSel := formatIndexList(defaultIndices)
		if defSel == "" && len(cfg.Devices) > 0 {
			var existingPaths []string
			for _, d := range cfg.Devices {
				existingPaths = append(existingPaths, d.Port)
			}
			defSel = strings.Join(existingPaths, ",")
		}
		for {
			rawSel, err := p.askLine("请选择要监听的串口（输入编号如 1,3 或手动路径如 /dev/ttyUSB0,/dev/ttyUSB2）", defSel)
			if err != nil {
				return nil, daemonRunning, err
			}
			chosen, parseErr := parsePortSelection(rawSel, scanned)
			if parseErr != nil {
				fmt.Fprintf(out, "输入无效：%v\n", parseErr)
				continue
			}
			if len(chosen) == 0 {
				fmt.Fprintln(out, "至少需要选择或输入 1 个 TTY 串口路径。")
				continue
			}
			selectedPorts = chosen
			break
		}
	} else {
		var existingPaths []string
		for _, d := range cfg.Devices {
			existingPaths = append(existingPaths, d.Port)
		}
		defManual := strings.Join(existingPaths, ",")
		if defManual == "" {
			defManual = "/dev/ttyUSB0"
		}
		for {
			rawSel, err := p.askLine("请输入要监听的 TTY 串口路径（多个以逗号分隔）", defManual)
			if err != nil {
				return nil, daemonRunning, err
			}
			chosen, parseErr := parsePortSelection(rawSel, nil)
			if parseErr != nil || len(chosen) == 0 {
				fmt.Fprintln(out, "至少需要输入 1 个有效的串口路径（如 /dev/ttyUSB0）。")
				continue
			}
			selectedPorts = chosen
			break
		}
	}

	preference, err := askPortPreference(p, selectedPorts)
	if err != nil {
		return nil, daemonRunning, err
	}

	// Preserve existing DeviceConfig tuning parameters for matched ports.
	existingByPort := make(map[string]config.DeviceConfig, len(cfg.Devices))
	for _, d := range cfg.Devices {
		existingByPort[canonicalPortPath(d.Port)] = d
	}

	newDevices := make([]config.DeviceConfig, 0, len(selectedPorts))
	selected := make([]ScannedPort, 0, len(selectedPorts))
	for _, sp := range selectedPorts {
		dev := existingByPort[canonicalPortPath(sp.Port)]
		switch {
		case sp.explicitPath != "":
			dev.Port = sp.explicitPath
		case preference == "by-path" && sp.ByPath != "":
			dev.Port = sp.ByPath
		case preference == "by-id" && sp.ByIDPath != "":
			dev.Port = sp.ByIDPath
		case preference == "tty" || dev.Port == "":
			dev.Port = sp.Port
		}
		dev.Connection = connStr
		if opts.ICCIDATCmd != "" {
			dev.ICCIDATCmd = opts.ICCIDATCmd
		}
		if opts.NumberATCmd != "" {
			dev.NumberATCmd = opts.NumberATCmd
		}
		newDevices = append(newDevices, dev)
		sp.Port = dev.Port
		selected = append(selected, sp.ScannedPort)
	}
	cfg.Devices = newDevices

	// Return only the selected ports (so SIM wizard focuses on cards in selected modems).
	return selected, daemonRunning, nil
}

func askPortPreference(p *prompter, ports []portSelection) (string, error) {
	var hasPath, hasID bool
	for _, sp := range ports {
		if sp.explicitPath != "" {
			continue
		}
		hasPath = hasPath || sp.ByPath != ""
		hasID = hasID || sp.ByIDPath != ""
	}
	if !hasPath && !hasID {
		return "keep", nil
	}
	choices := []string{"keep", "tty"}
	if hasPath {
		choices = append(choices, "by-path")
		fmt.Fprintln(p.out, "by-path 按 USB 物理插口固定，适合同型号、无独立序列号的猫池。")
	}
	if hasID {
		choices = append(choices, "by-id")
	}
	prompt := "按编号选择的串口优先使用哪种路径？（" + strings.Join(choices, " / ") + "；keep 保留原配置，新端口使用 tty）"
	for {
		choice, err := p.askLine(prompt, "keep")
		if err != nil {
			return "", err
		}
		choice = strings.ToLower(choice)
		if slices.Contains(choices, choice) {
			return choice, nil
		}
		fmt.Fprintln(p.out, "请输入上面列出的路径类型。")
	}
}

func runSIMProfilesStep(p *prompter, out io.Writer, cfg *config.Config, scanned []ScannedPort, manualOnly bool) error {
	fmt.Fprintln(out, "\n--- 步骤 2：配置 SIM 卡 ICCID、本机号与快捷别名 ---")
	fmt.Fprintln(out, "说明：将 ICCID / 本机号绑定到固定别名后，即使重启导致 /dev/ttyUSB* 顺序变化，收发短信和 MySQL 归档仍会自动追踪该 SIM 卡。")

	existingSIMs := config.FilterPlaceholderSIMs(cfg.SIMs)
	usedExisting := make([]bool, len(existingSIMs))

	findExistingSIM := func(iccid, phone string) (int, *config.SIMProfileConfig) {
		cICCID := config.CanonicalICCID(iccid)
		cNum := config.CanonicalPhoneDigits(phone)
		for i := range existingSIMs {
			if usedExisting[i] {
				continue
			}
			if cICCID != "" && config.CanonicalICCID(existingSIMs[i].ICCID) == cICCID {
				return i, &existingSIMs[i]
			}
		}
		for i := range existingSIMs {
			if usedExisting[i] {
				continue
			}
			if cNum != "" && config.CanonicalPhoneDigits(existingSIMs[i].PhoneNumber) == cNum {
				return i, &existingSIMs[i]
			}
		}
		return -1, nil
	}

	usedAliases := make(map[string]struct{})
	usedIDs := make(map[string]struct{})
	usedICCIDs := make(map[string]struct{})
	usedNumbers := make(map[string]struct{})

	registerSIM := func(s config.SIMProfileConfig) {
		if s.ID != "" {
			usedIDs[strings.ToLower(s.ID)] = struct{}{}
		}
		for _, a := range s.AllAliases() {
			usedAliases[strings.ToLower(a)] = struct{}{}
		}
		if c := config.CanonicalICCID(s.ICCID); c != "" {
			usedICCIDs[c] = struct{}{}
		}
		if n := config.CanonicalPhoneDigits(s.PhoneNumber); n != "" {
			usedNumbers[n] = struct{}{}
		}
	}

	suggestAliasAndLabel := func(iccid string) (string, string) {
		aPrefix, lPrefix := GuessCarrierFromICCID(iccid)
		for n := 1; n <= 999; n++ {
			cand := fmt.Sprintf("%s%d", aPrefix, n)
			if _, dupA := usedAliases[strings.ToLower(cand)]; dupA {
				continue
			}
			if _, dupID := usedIDs[strings.ToLower(cand)]; dupID {
				continue
			}
			return cand, fmt.Sprintf("%s%d", lPrefix, n)
		}
		return "sim1", "SIM卡1"
	}

	var newSIMs []config.SIMProfileConfig

	// 1. Configure each SIM discovered on scanned TTYs.
	if !manualOnly {
		seenScannedKey := make(map[string]struct{})
		cardIndex := 0
		for _, sp := range scanned {
			if sp.ICCID == "" && sp.PhoneNumber == "" {
				continue
			}
			dedupKey := config.CanonicalICCID(sp.ICCID)
			if dedupKey == "" {
				dedupKey = "num:" + config.CanonicalPhoneDigits(sp.PhoneNumber)
			}
			if _, dup := seenScannedKey[dedupKey]; dup {
				continue
			}
			seenScannedKey[dedupKey] = struct{}{}
			cardIndex++

			fmt.Fprintf(out, "\n[发现 SIM 卡 #%d] 当前端口: %s | 模组/IMEI: %s\n",
				cardIndex, sp.Port, formatModelIMEI(sp.Manufacturer, sp.Model, sp.IMEI))
			fmt.Fprintf(out, "  AT 探测 ICCID:  %s\n", dashVal(sp.ICCID))
			if sp.PhoneNumber != "" {
				fmt.Fprintf(out, "  AT 探测本机号:  %s\n", sp.PhoneNumber)
			} else {
				fmt.Fprintf(out, "  AT 探测本机号:  (未写入 SIM 卡芯片，可在下方手动补充)\n")
			}

			matchIdx, existing := findExistingSIM(sp.ICCID, sp.PhoneNumber)
			if matchIdx >= 0 {
				usedExisting[matchIdx] = true
				fmt.Fprintf(out, "  已匹配现有档案: id=%s, alias=%s, label=%s\n",
					dashVal(existing.ID), dashVal(existing.Alias), dashVal(existing.Label))
			}

			configureThis, err := p.askYesNo("是否将此 SIM 卡写入 sims 档案并绑定别名？", true)
			if err != nil {
				return err
			}
			if !configureThis {
				continue
			}

			base := config.SIMProfileConfig{
				ICCID:       sp.ICCID,
				PhoneNumber: sp.PhoneNumber,
			}
			if existing != nil {
				base = *existing
				if base.ICCID == "" {
					base.ICCID = sp.ICCID
				}
				if base.PhoneNumber == "" {
					base.PhoneNumber = sp.PhoneNumber
				}
			}

			defAlias, defLabel := suggestAliasAndLabel(base.ICCID)
			if base.Alias == "" {
				base.Alias = defAlias
			}
			if base.Label == "" {
				base.Label = defLabel
			}

			simCfg, err := promptSingleSIM(p, out, base, usedAliases, usedIDs, usedICCIDs, usedNumbers)
			if err != nil {
				return err
			}
			if matchSIM(simCfg, sp) != "" {
				simCfg.LastPort = sp.Port
				for i := range existingSIMs {
					if existingSIMs[i].LastPort == sp.Port {
						existingSIMs[i].LastPort = ""
					}
				}
			} else {
				simCfg.LastPort = ""
			}
			registerSIM(simCfg)
			newSIMs = append(newSIMs, simCfg)
		}

		if cardIndex == 0 && len(scanned) > 0 {
			fmt.Fprintln(out, "\n提示：本次扫描未通过 AT 读出任何 SIM 卡 ICCID（可能尚未插卡或非 Linux 实机环境），仍可手动添加 SIM 档案。")
		}
	}

	// 2. Review any remaining existing SIM profiles not seen in the live scan.
	for i, ex := range existingSIMs {
		if usedExisting[i] {
			continue
		}
		fmt.Fprintf(out, "\n[已有 SIM 档案] id=%s | alias=%s | label=%s | ICCID=%s | 号码=%s\n",
			dashVal(ex.ID), dashVal(ex.Alias), dashVal(ex.Label), dashVal(ex.ICCID), dashVal(ex.PhoneNumber))
		action, err := p.askLine("操作: [k]保留 / [e]编辑 / [d]删除", "k")
		if err != nil {
			return err
		}
		switch strings.ToLower(action) {
		case "d", "delete", "del":
			fmt.Fprintln(out, "  已删除该 SIM 档案。")
			continue
		case "e", "edit":
			edited, err := promptSingleSIM(p, out, ex, usedAliases, usedIDs, usedICCIDs, usedNumbers)
			if err != nil {
				return err
			}
			registerSIM(edited)
			newSIMs = append(newSIMs, edited)
		default:
			registerSIM(ex)
			newSIMs = append(newSIMs, ex)
		}
	}

	// 3. Optional manual pre-registration of spare/unplugged SIM cards by ICCID or phone number.
	defaultAddManual := manualOnly && len(newSIMs) == 0
	for {
		addMore, err := p.askYesNo("是否手动添加新的 SIM 卡 ICCID / 手机号档案？", defaultAddManual)
		if err != nil {
			return err
		}
		if !addMore {
			break
		}
		defaultAddManual = false

		defAlias, defLabel := suggestAliasAndLabel("")
		simCfg, err := promptSingleSIM(p, out, config.SIMProfileConfig{
			Alias: defAlias,
			Label: defLabel,
		}, usedAliases, usedIDs, usedICCIDs, usedNumbers)
		if err != nil {
			return err
		}
		registerSIM(simCfg)
		newSIMs = append(newSIMs, simCfg)
	}

	cfg.SIMs = newSIMs
	return nil
}

func promptSingleSIM(
	p *prompter,
	out io.Writer,
	base config.SIMProfileConfig,
	usedAliases, usedIDs, usedICCIDs, usedNumbers map[string]struct{},
) (config.SIMProfileConfig, error) {
	res := config.SIMProfileConfig{LastPort: base.LastPort}

	for {
		iccid, err := p.askLineAllowClear("  SIM ICCID（19-20位序列号，可留空改用手机号匹配）", base.ICCID)
		if err != nil {
			return res, err
		}
		iccid = strings.ToUpper(strings.TrimSpace(iccid))
		if iccid != "" {
			canon := config.CanonicalICCID(iccid)
			if len(canon) < 15 {
				fmt.Fprintln(out, "  ICCID 长度过短（通常为 19-20 位数字/十六进制字符），请重新确认。")
				continue
			}
			if _, dup := usedICCIDs[canon]; dup {
				fmt.Fprintf(out, "  ICCID %s 已被另一张 SIM 档案使用，请检查是否重复。\n", iccid)
				continue
			}
		}

		phone, err := p.askLineAllowClear("  本机手机号（可选，如 +8613800138000；SIM 芯片无号时用于补充显示）", base.PhoneNumber)
		if err != nil {
			return res, err
		}
		phone = strings.TrimSpace(phone)
		if phone != "" {
			cNum := config.CanonicalPhoneDigits(phone)
			if len(cNum) < 5 {
				fmt.Fprintln(out, "  手机号格式无效（至少 5 位数字），请重新输入。")
				continue
			}
			if _, dup := usedNumbers[cNum]; dup {
				fmt.Fprintf(out, "  手机号 %s 已被另一张 SIM 档案使用。\n", phone)
				continue
			}
		}

		if iccid == "" && phone == "" {
			fmt.Fprintln(out, "  ICCID 与本机手机号至少需要填写其中一项。")
			continue
		}
		res.ICCID = iccid
		res.PhoneNumber = phone
		break
	}

	// Primary alias
	defAlias := base.Alias
	if defAlias == "" || func() bool { _, dup := usedAliases[strings.ToLower(defAlias)]; return dup }() {
		defAlias, _ = func(iccid string) (string, string) {
			ap, lp := GuessCarrierFromICCID(iccid)
			for n := 1; n <= 999; n++ {
				cand := fmt.Sprintf("%s%d", ap, n)
				if _, dup := usedAliases[strings.ToLower(cand)]; !dup {
					return cand, fmt.Sprintf("%s%d", lp, n)
				}
			}
			return "sim1", "SIM卡1"
		}(res.ICCID)
	}
	for {
		alias, err := p.askLine("  快捷发信别名 alias（用于 /send <别名>）", defAlias)
		if err != nil {
			return res, err
		}
		alias = strings.TrimSpace(alias)
		if alias == "" || strings.ContainsAny(alias, " \t\r\n") || strings.HasPrefix(alias, "/") {
			fmt.Fprintln(out, "  别名不能为空、不能包含空格且不能以 '/' 开头。")
			continue
		}
		if _, dup := usedAliases[strings.ToLower(alias)]; dup {
			fmt.Fprintf(out, "  别名 %q 已被占用，请换一个。\n", alias)
			continue
		}
		res.Alias = alias
		break
	}

	// Optional extra aliases
	var existingExtras []string
	for _, a := range base.AllAliases() {
		if !strings.EqualFold(a, res.Alias) {
			existingExtras = append(existingExtras, a)
		}
	}
	for {
		extraRaw, err := p.askLineAllowClear("  附加别名（可选，逗号分隔，如 main,work）", strings.Join(existingExtras, ","))
		if err != nil {
			return res, err
		}
		aliases := []string{res.Alias}
		localSeen := map[string]struct{}{strings.ToLower(res.Alias): {}}
		bad := false
		if strings.TrimSpace(extraRaw) != "" {
			for _, part := range strings.Split(extraRaw, ",") {
				a := strings.TrimSpace(part)
				if a == "" {
					continue
				}
				if strings.ContainsAny(a, " \t\r\n") || strings.HasPrefix(a, "/") {
					fmt.Fprintf(out, "  附加别名 %q 无效（不能包含空格或以 '/' 开头）。\n", a)
					bad = true
					break
				}
				key := strings.ToLower(a)
				if _, dup := usedAliases[key]; dup {
					fmt.Fprintf(out, "  附加别名 %q 已被其他 SIM 档案使用。\n", a)
					bad = true
					break
				}
				if _, dup := localSeen[key]; dup {
					continue
				}
				localSeen[key] = struct{}{}
				aliases = append(aliases, a)
			}
		}
		if bad {
			continue
		}
		res.Aliases = aliases
		break
	}

	// Logical ID (used in MySQL RecipientID / SenderID / phones.ID)
	defID := base.ID
	if defID == "" {
		defID = res.Alias
	}
	for {
		idVal, err := p.askLine("  逻辑 ID（写入 MySQL inbox.RecipientID / phones.ID）", defID)
		if err != nil {
			return res, err
		}
		idVal = strings.TrimSpace(idVal)
		if idVal == "" {
			fmt.Fprintln(out, "  逻辑 ID 不能为空。")
			continue
		}
		if _, dup := usedIDs[strings.ToLower(idVal)]; dup {
			fmt.Fprintf(out, "  逻辑 ID %q 已被占用，请换一个。\n", idVal)
			continue
		}
		res.ID = idVal
		break
	}

	defLabel := base.Label
	if defLabel == "" {
		_, lp := GuessCarrierFromICCID(res.ICCID)
		defLabel = lp
	}
	label, err := p.askLine("  显示备注名称 label（展示在 Telegram 卡片与 /status 中）", defLabel)
	if err != nil {
		return res, err
	}
	res.Label = strings.TrimSpace(label)
	return res, nil
}

func runMySQLStep(ctx context.Context, p *prompter, out io.Writer, cfg *config.Config, deps Dependencies) error {
	fmt.Fprintln(out, "\n--- 步骤 3：配置 Gammu 兼容 MySQL 数据库 ---")

	for {
		host, port, user, pass, dbName := parseMySQLDefaults(cfg.MySQL.DSN)

		useRaw, err := p.askYesNo("是否直接粘贴完整 MySQL DSN 字符串？（选 n 则分项引导输入）", false)
		if err != nil {
			return err
		}
		if useRaw {
			defDSN := cfg.MySQL.DSN
			if config.IsPlaceholderDSN(defDSN) {
				defDSN = ""
			}
			prompt := "MySQL DSN"
			if defDSN != "" {
				prompt += " (留空保留当前连接串)"
			}
			for {
				rawDSN, err := p.askLine(prompt, "")
				if err != nil {
					return err
				}
				if rawDSN == "" {
					rawDSN = defDSN
				}
				if strings.TrimSpace(rawDSN) == "" {
					fmt.Fprintln(out, "DSN 不能为空。")
					continue
				}
				if _, parseErr := mysqldriver.ParseDSN(rawDSN); parseErr != nil {
					fmt.Fprintf(out, "DSN 格式无效：%v\n", parseErr)
					continue
				}
				cfg.MySQL.DSN = strings.TrimSpace(rawDSN)
				break
			}
		} else {
			host, err = p.askLine("MySQL 主机地址", host)
			if err != nil {
				return err
			}
			port, err = p.askLine("MySQL 端口", port)
			if err != nil {
				return err
			}
			user, err = p.askLine("MySQL 用户名", user)
			if err != nil {
				return err
			}
			passPrompt := "MySQL 密码"
			if pass != "" {
				passPrompt = fmt.Sprintf("MySQL 密码 (留空保留当前值 %s)", maskSecret(pass))
			}
			passIn, err := p.askLine(passPrompt, "")
			if err != nil {
				return err
			}
			if passIn != "" {
				pass = passIn
			}
			dbName, err = p.askLine("MySQL 数据库名", dbName)
			if err != nil {
				return err
			}
			cfg.MySQL.DSN = buildMySQLDSN(host, port, user, pass, dbName)
		}

		modeDefault := cfg.MySQL.InboxStorageMode
		if modeDefault == "" {
			modeDefault = config.InboxModeMerged
		}
		for {
			modeVal, err := p.askLine("长短信 inbox 入库模式 (merged=拼合1行 / raw_parts=原版分片)", modeDefault)
			if err != nil {
				return err
			}
			modeVal = strings.ToLower(strings.TrimSpace(modeVal))
			if modeVal != config.InboxModeMerged && modeVal != config.InboxModeRawParts {
				fmt.Fprintln(out, "请输入 merged 或 raw_parts。")
				continue
			}
			cfg.MySQL.InboxStorageMode = modeVal
			break
		}

		autoMig, err := p.askYesNo("启动时自动幂等创建缺失的 Gammu/队列表 (auto_migrate)？", cfg.MySQL.AutoMigrateEnabled())
		if err != nil {
			return err
		}
		cfg.MySQL.AutoMigrate = &autoMig

		doTest, err := p.askYesNo("是否立即测试 MySQL 数据库连通性？", true)
		if err != nil {
			return err
		}
		if !doTest {
			return nil
		}

		fmt.Fprintln(out, "正在连接 MySQL...")
		if err := deps.TestMySQL(ctx, cfg.MySQL); err != nil {
			if p.isAborted() || ctx.Err() != nil {
				return p.abortError()
			}
			fmt.Fprintf(out, "MySQL 连接测试失败：%v\n", err)
			retry, rErr := p.askYesNo("是否重新输入 MySQL 配置？（选 n 仍可保留当前配置，服务支持断连降级并在后台重连）", true)
			if rErr != nil {
				return rErr
			}
			if retry {
				continue
			}
			return nil
		}
		fmt.Fprintln(out, "MySQL 连接测试成功！")
		return nil
	}
}

func parseMySQLDefaults(dsn string) (host, port, user, pass, dbName string) {
	host, port, user, pass, dbName = "127.0.0.1", "3306", "smsd", "", "smsd"
	if strings.TrimSpace(dsn) == "" {
		return
	}
	parsed, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		return
	}
	if parsed.User != "" {
		user = parsed.User
	}
	if !config.IsPlaceholderDSN(dsn) && parsed.Passwd != "" {
		pass = parsed.Passwd
	}
	if parsed.DBName != "" {
		dbName = parsed.DBName
	}
	if parsed.Addr != "" {
		if idx := strings.LastIndexByte(parsed.Addr, ':'); idx > 0 {
			host = parsed.Addr[:idx]
			port = parsed.Addr[idx+1:]
		} else {
			host = parsed.Addr
		}
	}
	return
}

func buildMySQLDSN(host, port, user, pass, dbName string) string {
	mc := mysqldriver.NewConfig()
	mc.User = strings.TrimSpace(user)
	mc.Passwd = pass
	mc.Net = "tcp"
	h := strings.TrimSpace(host)
	if h == "" {
		h = "127.0.0.1"
	}
	p := strings.TrimSpace(port)
	if p == "" {
		p = "3306"
	}
	mc.Addr = h + ":" + p
	mc.DBName = strings.TrimSpace(dbName)
	mc.ParseTime = true
	mc.Loc = time.UTC
	mc.Params = map[string]string{
		"charset": "utf8mb4",
		"loc":     "Local",
	}
	return mc.FormatDSN()
}

func runTelegramStep(ctx context.Context, p *prompter, out io.Writer, cfg *config.Config, deps Dependencies) error {
	fmt.Fprintln(out, "\n--- 步骤 4：配置 Telegram Bot 推送与交互命令 ---")

	for {
		enabled, err := p.askYesNo("是否启用 Telegram 短信推送与 Bot 命令？", cfg.Telegram.IsEnabled())
		if err != nil {
			return err
		}
		cfg.Telegram.Enabled = &enabled
		if !enabled {
			return nil
		}

		// Bot token
		existingTok := ""
		if !config.IsPlaceholderBotToken(cfg.Telegram.BotToken) {
			existingTok = cfg.Telegram.BotToken
		}
		for {
			tokPrompt := "Telegram Bot Token（向 @BotFather 获取）"
			if existingTok != "" {
				tokPrompt = fmt.Sprintf("Telegram Bot Token (留空保留当前值 %s)", maskSecret(existingTok))
			}
			tokIn, err := p.askLine(tokPrompt, "")
			if err != nil {
				return err
			}
			if tokIn != "" {
				cfg.Telegram.BotToken = strings.TrimSpace(tokIn)
				break
			}
			if existingTok != "" {
				cfg.Telegram.BotToken = existingTok
				break
			}
			fmt.Fprintln(out, "启用 Telegram 时 Bot Token 不能为空。")
		}

		// Optional proxy URL
		for {
			proxyVal, err := p.askLineAllowClear("可选代理 URL（支持 http:// / https:// / socks5://，留空直连）", cfg.Telegram.ProxyURL)
			if err != nil {
				return err
			}
			proxyVal = strings.TrimSpace(proxyVal)
			if proxyVal != "" {
				u, parseErr := url.Parse(proxyVal)
				if parseErr != nil {
					fmt.Fprintf(out, "代理 URL 格式无效：%v\n", parseErr)
					continue
				}
				switch strings.ToLower(u.Scheme) {
				case "http", "https", "socks5", "socks5h":
				default:
					fmt.Fprintf(out, "不支持的代理协议 %q（支持 http/https/socks5/socks5h）。\n", u.Scheme)
					continue
				}
			}
			cfg.Telegram.ProxyURL = proxyVal
			break
		}

		cfg.ApplyDefaults()

		// Optional immediate GetMe check.
		verifyBot, err := p.askYesNo("是否立即验证 Bot Token 连通性 (getMe)？", true)
		if err != nil {
			return err
		}
		if verifyBot {
			fmt.Fprintln(out, "正在连接 Telegram Bot API...")
			me, err := deps.VerifyTelegram(ctx, cfg.Telegram)
			if err != nil {
				if p.isAborted() || ctx.Err() != nil {
					return p.abortError()
				}
				fmt.Fprintf(out, "Bot 验证失败：%v\n", err)
				retry, rErr := p.askYesNo("是否重新填写 Token/代理？", true)
				if rErr != nil {
					return rErr
				}
				if retry {
					continue
				}
			} else {
				fmt.Fprintf(out, "Bot 验证成功：@%s (%s, ID=%d)\n", me.Username, me.FirstName, me.ID)
			}
		}

		// Chat IDs (manual or auto-detect from recent messages).
		var existingChats []string
		for _, id := range cfg.Telegram.ChatIDs {
			trimmed := strings.TrimSpace(id)
			if trimmed != "" && !config.IsPlaceholderChatID(trimmed) {
				existingChats = append(existingChats, trimmed)
			}
		}
		defChats := strings.Join(existingChats, ",")

		for {
			chatIn, err := p.askLine("接收短信的 Chat ID（多个逗号分隔，或输入 auto 自动检测最近向 Bot 发过消息的会话）", defChats)
			if err != nil {
				return err
			}
			lower := strings.ToLower(strings.TrimSpace(chatIn))
			if lower == "auto" || lower == "?" {
				fmt.Fprintln(out, "正在读取 Bot 最近的会话列表（如未出现，请先在 Telegram 中向该 Bot 或目标群组发一条任意消息）...")
				chats, err := deps.FetchTelegramChats(ctx, cfg.Telegram)
				if err != nil {
					if p.isAborted() || ctx.Err() != nil {
						return p.abortError()
					}
					fmt.Fprintf(out, "自动获取会话失败：%v\n", err)
					continue
				}
				if len(chats) == 0 {
					fmt.Fprintln(out, "暂未检测到最近消息；请先向 Bot 发一条消息后再次输入 auto，或直接手动输入 Chat ID。")
					continue
				}
				for i, ch := range chats {
					title := ch.Title
					if title == "" {
						title = strings.TrimSpace(ch.FirstName)
						if ch.Username != "" {
							title = strings.TrimSpace(title + " (@" + ch.Username + ")")
						}
					}
					fmt.Fprintf(out, "  %d) [%s] %s -> %d\n", i+1, ch.Type, dashVal(title), ch.ID)
				}
				allIdx := make([]int, len(chats))
				for i := range chats {
					allIdx[i] = i + 1
				}
				selRaw, err := p.askLine("请选择要使用的会话编号（如 1,2，回车默认全部）", formatIndexList(allIdx))
				if err != nil {
					return err
				}
				pickedIDs, parseErr := parseChatSelection(selRaw, chats)
				if parseErr != nil || len(pickedIDs) == 0 {
					fmt.Fprintf(out, "选择无效：%v\n", parseErr)
					continue
				}
				cfg.Telegram.ChatIDs = pickedIDs
				break
			}

			var parsedChats []string
			for _, part := range strings.Split(chatIn, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					parsedChats = append(parsedChats, trimmed)
				}
			}
			if len(parsedChats) == 0 {
				fmt.Fprintln(out, "启用 Telegram 时至少需要配置 1 个 Chat ID（或输入 auto 自动检测）。")
				continue
			}
			cfg.Telegram.ChatIDs = parsedChats
			break
		}

		cmdsEnabled, err := p.askYesNo("是否启用 Telegram Bot 交互命令（/status、/devices、/send、/alias）？", cfg.Telegram.CommandsAreEnabled())
		if err != nil {
			return err
		}
		cfg.Telegram.CommandsEnabled = &cmdsEnabled

		if cmdsEnabled {
			var curUsers []string
			for _, uid := range cfg.Telegram.AllowedUserIDs {
				curUsers = append(curUsers, strconv.FormatInt(uid, 10))
			}
			for {
				rawUsers, err := p.askLineAllowClear("可选管理员 User ID 白名单（逗号分隔数字，留空表示允许 chat_ids 内所有成员）", strings.Join(curUsers, ","))
				if err != nil {
					return err
				}
				if strings.TrimSpace(rawUsers) == "" {
					cfg.Telegram.AllowedUserIDs = nil
					break
				}
				var parsed []int64
				bad := false
				for _, part := range strings.Split(rawUsers, ",") {
					trimmed := strings.TrimSpace(part)
					if trimmed == "" {
						continue
					}
					v, convErr := strconv.ParseInt(trimmed, 10, 64)
					if convErr != nil {
						fmt.Fprintf(out, "无效的 User ID %q（必须为整数）。\n", trimmed)
						bad = true
						break
					}
					parsed = append(parsed, v)
				}
				if bad {
					continue
				}
				cfg.Telegram.AllowedUserIDs = parsed
				break
			}
		}

		sendTest, err := p.askYesNo("是否立即向目标 Chat ID 发送一条测试通知消息？", true)
		if err != nil {
			return err
		}
		if sendTest {
			msg := "<b>✅ gammu-smsd-go 配置向导测试通知</b>\nTelegram Bot 推送链路连通正常。"
			if err := deps.SendTelegramTest(ctx, cfg.Telegram, msg); err != nil {
				if p.isAborted() || ctx.Err() != nil {
					return p.abortError()
				}
				fmt.Fprintf(out, "发送测试消息失败：%v\n", err)
				retry, rErr := p.askYesNo("是否重新调整 Telegram 配置？", true)
				if rErr != nil {
					return rErr
				}
				if retry {
					continue
				}
			} else {
				fmt.Fprintln(out, "测试消息发送成功！")
			}
		}
		return nil
	}
}

func printConfigSummary(out io.Writer, path string, cfg *config.Config) {
	fmt.Fprintln(out, "\n================== 配置预览汇总 ==================")
	fmt.Fprintf(out, "  目标文件:   %s\n", path)
	fmt.Fprintf(out, "  监听串口:   %d 个\n", len(cfg.Devices))
	for _, d := range cfg.Devices {
		fmt.Fprintf(out, "    - %s (%s)\n", d.Port, d.Connection)
	}
	fmt.Fprintf(out, "  SIM 卡档案: %d 个\n", len(cfg.SIMs))
	for _, s := range cfg.SIMs {
		fmt.Fprintf(out, "    - alias=%s | id=%s | label=%s | ICCID=%s | 号码=%s\n",
			dashVal(s.Alias), dashVal(s.ID), dashVal(s.Label), dashVal(s.ICCID), dashVal(s.PhoneNumber))
	}
	host, port, user, _, dbName := parseMySQLDefaults(cfg.MySQL.DSN)
	fmt.Fprintf(out, "  MySQL:      %s@%s:%s/%s (mode=%s, auto_migrate=%v)\n",
		user, host, port, dbName, cfg.MySQL.InboxStorageMode, cfg.MySQL.AutoMigrateEnabled())
	if cfg.Telegram.IsEnabled() {
		fmt.Fprintf(out, "  Telegram:   已启用 | token=%s | chat_ids=%s | commands=%v\n",
			maskSecret(cfg.Telegram.BotToken), strings.Join(cfg.Telegram.ChatIDs, ","), cfg.Telegram.CommandsAreEnabled())
	} else {
		fmt.Fprintln(out, "  Telegram:   已禁用")
	}
	fmt.Fprintln(out, "==================================================")
}

func formatIndexList(nums []int) string {
	if len(nums) == 0 {
		return ""
	}
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

type portSelection struct {
	ScannedPort
	explicitPath string
}

func parsePortSelection(raw string, scanned []ScannedPort) ([]portSelection, error) {
	var out []portSelection
	seen := make(map[string]struct{})
	addScanned := func(sp ScannedPort, explicitPath string) {
		key := canonicalPortPath(sp.Port)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, portSelection{ScannedPort: sp, explicitPath: explicitPath})
	}

	tokens := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if strings.HasPrefix(tok, "/") {
			target := canonicalPortPath(tok)
			match := ScannedPort{Port: tok}
			for _, sp := range scanned {
				if sp.Port == target || sp.Port == tok || sp.ByIDPath == tok || sp.ByPath == tok {
					match = sp
					break
				}
			}
			addScanned(match, tok)
			continue
		}
		if strings.Contains(tok, "-") {
			bounds := strings.SplitN(tok, "-", 2)
			start, err1 := strconv.Atoi(strings.TrimSpace(bounds[0]))
			end, err2 := strconv.Atoi(strings.TrimSpace(bounds[1]))
			if err1 != nil || err2 != nil || start < 1 || end < start || end > len(scanned) {
				return nil, fmt.Errorf("无效编号范围 %q", tok)
			}
			for i := start; i <= end; i++ {
				addScanned(scanned[i-1], "")
			}
			continue
		}
		idx, err := strconv.Atoi(tok)
		if err != nil || idx < 1 || idx > len(scanned) {
			return nil, fmt.Errorf("无效编号或路径 %q（有效编号 1-%d，或输入 /dev/... 路径）", tok, len(scanned))
		}
		addScanned(scanned[idx-1], "")
	}
	return out, nil
}

func parseChatSelection(raw string, chats []notifier.MessageChat) ([]string, error) {
	var out []string
	seen := make(map[string]struct{})
	addID := func(idStr string) {
		if _, dup := seen[idStr]; dup {
			return
		}
		seen[idStr] = struct{}{}
		out = append(out, idStr)
	}

	tokens := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if strings.Contains(tok, "-") && !strings.HasPrefix(tok, "-") {
			bounds := strings.SplitN(tok, "-", 2)
			start, err1 := strconv.Atoi(strings.TrimSpace(bounds[0]))
			end, err2 := strconv.Atoi(strings.TrimSpace(bounds[1]))
			if err1 != nil || err2 != nil || start < 1 || end < start || end > len(chats) {
				return nil, fmt.Errorf("无效编号范围 %q", tok)
			}
			for i := start; i <= end; i++ {
				addID(strconv.FormatInt(chats[i-1].ID, 10))
			}
			continue
		}
		idx, err := strconv.Atoi(tok)
		if err != nil || idx < 1 || idx > len(chats) {
			return nil, fmt.Errorf("无效会话编号 %q（有效范围 1-%d）", tok, len(chats))
		}
		addID(strconv.FormatInt(chats[idx-1].ID, 10))
	}
	return out, nil
}

func maskSecret(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) <= 6 {
		return "******"
	}
	return trimmed[:3] + "..." + trimmed[len(trimmed)-3:]
}
