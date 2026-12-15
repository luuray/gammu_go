package control

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

// IsCLISubcommand reports whether arg invokes a CLI client subcommand instead of the daemon.
func IsCLISubcommand(arg string) bool {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "status", "devices", "ttys", "sims", "list", "usb", "rescan", "send", "alias", "version", "help":
		return true
	default:
		return false
	}
}

// RunCLI parses and executes a CLI subcommand against a running daemon via Unix socket.
// Returns the POSIX process exit code (0 = OK, 1 = runtime error, 2 = usage error).
func RunCLI(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	version string,
	dialOverride DialFunc,
) int {
	// Parse optional global flags that may appear before the subcommand name.
	var globalSocket, globalConfig string
	var globalJSON bool

	idx := 0
	for idx < len(args) {
		a := args[idx]
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch {
		case a == "-socket" || a == "--socket":
			if idx+1 >= len(args) {
				fmt.Fprintln(stderr, "错误：-socket 缺少路径参数")
				return 2
			}
			globalSocket = args[idx+1]
			idx += 2
		case strings.HasPrefix(a, "-socket="):
			globalSocket = strings.TrimPrefix(a, "-socket=")
			idx++
		case strings.HasPrefix(a, "--socket="):
			globalSocket = strings.TrimPrefix(a, "--socket=")
			idx++
		case a == "-config" || a == "--config":
			if idx+1 >= len(args) {
				fmt.Fprintln(stderr, "错误：-config 缺少路径参数")
				return 2
			}
			globalConfig = args[idx+1]
			idx += 2
		case strings.HasPrefix(a, "-config="):
			globalConfig = strings.TrimPrefix(a, "-config=")
			idx++
		case strings.HasPrefix(a, "--config="):
			globalConfig = strings.TrimPrefix(a, "--config=")
			idx++
		case a == "-json" || a == "--json":
			globalJSON = true
			idx++
		case a == "-h" || a == "--help":
			printCLIHelp(stdout)
			return 0
		default:
			fmt.Fprintf(stderr, "未知选项：%s\n", a)
			return 2
		}
	}

	if idx >= len(args) {
		printCLIHelp(stdout)
		return 0
	}

	subcmd := strings.ToLower(args[idx])
	subArgs := args[idx+1:]

	// Accept the original two-word form for existing scripts.
	if subcmd == "usb" && len(subArgs) != 0 && strings.EqualFold(subArgs[0], "rescan") {
		subcmd, subArgs = "rescan", subArgs[1:]
	}
	switch subcmd {
	case "help", "-h", "--help":
		printCLIHelp(stdout)
		return 0
	case "version":
		fmt.Fprintf(stdout, "gammu-smsd-go %s\n", version)
		return 0
	case "status":
		return runStatusCLI(ctx, subArgs, globalSocket, globalConfig, globalJSON, stdout, stderr, dialOverride)
	case "devices", "ttys", "sims", "list":
		return runDevicesCLI(ctx, subArgs, globalSocket, globalConfig, globalJSON, stdout, stderr, dialOverride)
	case "rescan":
		return runRescanCLI(ctx, subArgs, globalSocket, globalConfig, globalJSON, stdout, stderr, dialOverride)
	case "send":
		return runSendCLI(ctx, subArgs, globalSocket, globalConfig, globalJSON, stdin, stdout, stderr, dialOverride)
	case "alias":
		return runAliasCLI(ctx, subArgs, globalSocket, globalConfig, globalJSON, stdout, stderr, dialOverride)
	default:
		fmt.Fprintf(stderr, "未知命令：%s\n\n", subcmd)
		printCLIHelp(stderr)
		return 2
	}
}

func runStatusCLI(ctx context.Context, args []string, gSocket, gConfig string, gJSON bool, stdout, stderr io.Writer, dialOverride DialFunc) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("socket", gSocket, "path to daemon control unix socket")
	cfgPath := fs.String("config", gConfig, "optional config.yaml path to read control_socket")
	asJSON := fs.Bool("json", gJSON, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	client := NewClient(DiscoverClientSocketPath(*sock, *cfgPath), dialOverride)
	st, err := client.Status(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "错误：%v\n", err)
		return 1
	}

	if *asJSON {
		return writeIndentedJSON(stdout, stderr, st)
	}

	fmt.Fprintf(stdout, "gammu-smsd-go 服务状态\n")
	fmt.Fprintf(stdout, "  版本:       %s (PID %d)\n", st.Version, st.PID)
	fmt.Fprintf(stdout, "  运行时长:   %s (启动于 %s)\n", formatDurationSec(st.UptimeSeconds), st.StartedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(stdout, "  入库模式:   %s\n", st.InboxStorageMode)
	if st.SocketPath != "" {
		fmt.Fprintf(stdout, "  控制通道:   %s\n", st.SocketPath)
	}
	if st.Database.Online {
		fmt.Fprintf(stdout, "  MySQL 状态: ONLINE (重连次数: %d)\n", st.Database.ReconnectCount)
		if st.Queue.QueryError != "" {
			fmt.Fprintf(stdout, "  推送队列:   查询失败 (%s)\n", st.Queue.QueryError)
		} else {
			fmt.Fprintf(stdout, "  推送队列:   待发 %d | 已发 %d | 失败 %d\n", st.Queue.Pending, st.Queue.Sent, st.Queue.Failed)
		}
	} else {
		fmt.Fprintf(stdout, "  MySQL 状态: OFFLINE (重连中，原因: %s)\n", dash(st.Database.LastError))
		fmt.Fprintf(stdout, "  推送队列:   等待数据库恢复后同步（新短信暂留在 SIM 卡）\n")
	}
	fmt.Fprintf(stdout, "  串口汇总:   在线 %d / 总计 %d\n\n", st.OnlineDevices, st.TotalDevices)

	renderDeviceTable(stdout, st.Devices, true)
	return 0
}

func runDevicesCLI(ctx context.Context, args []string, gSocket, gConfig string, gJSON bool, stdout, stderr io.Writer, dialOverride DialFunc) int {
	fs := flag.NewFlagSet("devices", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("socket", gSocket, "path to daemon control unix socket")
	cfgPath := fs.String("config", gConfig, "optional config.yaml path to read control_socket")
	asJSON := fs.Bool("json", gJSON, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	client := NewClient(DiscoverClientSocketPath(*sock, *cfgPath), dialOverride)
	devices, err := client.Devices(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "错误：%v\n", err)
		return 1
	}

	if *asJSON {
		return writeIndentedJSON(stdout, stderr, devices)
	}

	renderDeviceTable(stdout, devices, false)
	return 0
}

func runRescanCLI(ctx context.Context, args []string, gSocket, gConfig string, gJSON bool, stdout, stderr io.Writer, dialOverride DialFunc) int {
	fs := flag.NewFlagSet("rescan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("socket", gSocket, "path to daemon control unix socket")
	cfgPath := fs.String("config", gConfig, "optional config.yaml path to read control_socket")
	asJSON := fs.Bool("json", gJSON, "output JSON")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	client := NewClient(DiscoverClientSocketPath(*sock, *cfgPath), dialOverride)
	bindings, err := client.RescanUSB(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "USB 扫描失败：%v\n", err)
		return 1
	}
	if *asJSON {
		return writeIndentedJSON(stdout, stderr, bindings)
	}
	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ICCID\tOLD_PORT\tPORT\tRESULT")
	for _, b := range bindings {
		result := "已匹配"
		if b.Skipped != "" {
			result = "跳过：" + b.Skipped
		} else if b.Port != b.OldPort {
			result = "已切换，正在重连"
		}
		if b.Saved {
			result += "（配置已保存）"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", dash(b.ICCID), b.OldPort, b.Port, result)
	}
	_ = tw.Flush()
	return 0
}

func runSendCLI(ctx context.Context, args []string, gSocket, gConfig string, gJSON bool, stdin io.Reader, stdout, stderr io.Writer, dialOverride DialFunc) int {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("socket", gSocket, "path to daemon control unix socket")
	cfgPath := fs.String("config", gConfig, "optional config.yaml path to read control_socket")
	asJSON := fs.Bool("json", gJSON, "output JSON")
	from := fs.String("from", "", "SIM alias / SIM ID / phone number / ICCID / tail / TTY port")
	to := fs.String("to", "", "recipient phone number")
	text := fs.String("text", "", "SMS content")
	readStdin := fs.Bool("stdin", false, "read SMS content from standard input")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	pos := fs.Args()
	selector := strings.TrimSpace(*from)
	recipient := strings.TrimSpace(*to)
	body := *text

	if selector == "" && len(pos) >= 1 {
		selector = strings.TrimSpace(pos[0])
		pos = pos[1:]
	}
	if recipient == "" && len(pos) >= 1 {
		recipient = strings.TrimSpace(pos[0])
		pos = pos[1:]
	}
	if body == "" && len(pos) >= 1 {
		if len(pos) == 1 && pos[0] == "-" {
			*readStdin = true
		} else {
			body = strings.Join(pos, " ")
		}
	}

	if *readStdin {
		rawStdin, err := io.ReadAll(io.LimitReader(stdin, 64<<10))
		if err != nil {
			fmt.Fprintf(stderr, "读取标准输入失败：%v\n", err)
			return 1
		}
		body = strings.TrimRight(string(rawStdin), "\r\n")
	}

	if selector == "" || recipient == "" || strings.TrimSpace(body) == "" {
		fmt.Fprintln(stderr, "用法:")
		fmt.Fprintln(stderr, "  gammu-smsd-go send <SIM别名|号码|ICCID|尾号|端口> <收件人号码> <短信内容>")
		fmt.Fprintln(stderr, "  gammu-smsd-go send -from <卡标识> -to <收件人号码> -text <短信内容>")
		fmt.Fprintln(stderr, "  echo \"多行短信\" | gammu-smsd-go send <卡标识> <收件人号码> -")
		return 2
	}

	client := NewClient(DiscoverClientSocketPath(*sock, *cfgPath), dialOverride)
	resp, err := client.Send(ctx, SendRequest{
		Selector:  selector,
		Recipient: recipient,
		Text:      body,
		CreatorID: fmt.Sprintf("cli:uid=%d", os.Getuid()),
	})
	if err != nil {
		fmt.Fprintf(stderr, "发送失败：%v\n", err)
		return 1
	}

	if *asJSON {
		return writeIndentedJSON(stdout, stderr, resp)
	}

	fmt.Fprintf(stdout, "短信发送成功\n")
	fmt.Fprintf(stdout, "  发送卡:   %s [%s] (别名: %s)\n", dash(resp.DeviceLabel), dash(resp.PhoneID), dash(resp.PrimaryAlias))
	if resp.SIMNumber != "" {
		fmt.Fprintf(stdout, "  本机号:   %s\n", resp.SIMNumber)
	}
	if resp.SIMICCID != "" {
		fmt.Fprintf(stdout, "  ICCID:    %s\n", resp.SIMICCID)
	}
	fmt.Fprintf(stdout, "  物理口:   %s\n", resp.Port)
	fmt.Fprintf(stdout, "  收件人:   %s\n", resp.Recipient)
	fmt.Fprintf(stdout, "  拆分数:   %d 条 (TPMR: %d)\n", resp.PartsCount, resp.MessageRef)
	fmt.Fprintf(stdout, "  耗时:     %dms\n", resp.DurationMs)
	return 0
}

func runAliasCLI(ctx context.Context, args []string, gSocket, gConfig string, gJSON bool, stdout, stderr io.Writer, dialOverride DialFunc) int {
	fs := flag.NewFlagSet("alias", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("socket", gSocket, "path to daemon control unix socket")
	cfgPath := fs.String("config", gConfig, "optional config.yaml path to read control_socket")
	asJSON := fs.Bool("json", gJSON, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	pos := fs.Args()
	if len(pos) < 2 {
		fmt.Fprintln(stderr, "用法: gammu-smsd-go alias <卡标识|号码|ICCID|端口> <新别名> [备注名]")
		return 2
	}
	selector := pos[0]
	alias := pos[1]
	label := ""
	if len(pos) >= 3 {
		label = strings.Join(pos[2:], " ")
	}

	client := NewClient(DiscoverClientSocketPath(*sock, *cfgPath), dialOverride)
	resp, err := client.BindAlias(ctx, AliasRequest{
		Selector: selector,
		Alias:    alias,
		Label:    label,
	})
	if err != nil {
		fmt.Fprintf(stderr, "绑定别名失败：%v\n", err)
		return 1
	}

	if *asJSON {
		return writeIndentedJSON(stdout, stderr, resp)
	}

	fmt.Fprintf(stdout, "SIM 卡别名绑定成功\n")
	fmt.Fprintf(stdout, "  快捷别名: %s\n", resp.PrimaryAlias)
	fmt.Fprintf(stdout, "  卡名称:   %s [%s]\n", dash(resp.Label), dash(resp.EffectiveID))
	if resp.PhoneNumber != "" {
		fmt.Fprintf(stdout, "  本机号:   %s\n", resp.PhoneNumber)
	}
	if resp.ICCID != "" {
		fmt.Fprintf(stdout, "  ICCID:    %s\n", resp.ICCID)
	}
	if resp.Port != "" {
		fmt.Fprintf(stdout, "  物理口:   %s\n", resp.Port)
	}
	return 0
}

func renderDeviceTable(w io.Writer, devices []DeviceDTO, includeDetails bool) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if includeDetails {
		fmt.Fprintln(tw, "PORT\tSTATE\tALIAS\tSIM_ID\tLABEL\tPHONE_NUMBER\tICCID\tSIGNAL\tRECONNECTS\tDETAIL")
	} else {
		fmt.Fprintln(tw, "PORT\tSTATE\tALIAS\tSIM_ID\tLABEL\tPHONE_NUMBER\tICCID\tOPERATOR\tSIGNAL\tIMEI")
	}
	for _, d := range devices {
		sig := "-"
		if d.State == "online" && d.Signal >= 0 {
			sig = fmt.Sprintf("%d%%", d.Signal)
		}
		aliasStr := d.PrimaryAlias
		if len(d.Aliases) > 1 {
			aliasStr = strings.Join(d.Aliases, ",")
		}
		if includeDetails {
			detail := "-"
			if d.State == "online" {
				detail = fmt.Sprintf("up %s, net=%s, mp=%d", formatDurationSec(d.UptimeSeconds), dash(d.NetName), d.PendingMultipart)
			} else if d.LastError != "" {
				detail = d.LastError
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
				d.Port, d.State, dash(aliasStr), dash(d.SIMID), dash(d.Label),
				dash(d.PhoneNumber), dash(d.ICCID), sig, d.ReconnectCount, detail)
		} else {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				d.Port, d.State, dash(aliasStr), dash(d.SIMID), dash(d.Label),
				dash(d.PhoneNumber), dash(d.ICCID), dash(d.NetName), sig, dash(d.IMEI))
		}
	}
	_ = tw.Flush()
}

func writeIndentedJSON(stdout, stderr io.Writer, v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(stderr, "输出 JSON 失败：%v\n", err)
		return 1
	}
	return 0
}

func formatDurationSec(totalSec int64) string {
	d := time.Duration(totalSec) * time.Second
	if totalSec < 0 {
		totalSec = 0
	}
	days := totalSec / 86400
	hours := (totalSec % 86400) / 3600
	mins := (totalSec % 3600) / 60
	secs := totalSec % 60
	if days > 0 {
		return fmt.Sprintf("%dd%dh%dm%ds", days, hours, mins, secs)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh%dm%ds", hours, mins, secs)
	}
	if mins > 0 {
		return fmt.Sprintf("%dm%ds", mins, secs)
	}
	return fmt.Sprintf("%ds", int64(d.Seconds()))
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func printCLIHelp(w io.Writer) {
	fmt.Fprint(w, `用法：gammu-smsd-go <命令> [选项]

在线管理（支持 -json 和 -socket <路径>）：
  status                       查看服务、数据库和推送队列状态
  devices                      查看 SIM 卡与串口的实时对应关系
  rescan                       按 ICCID 匹配 USB 串口，自动保存并立即生效
  send <卡标识> <号码> <内容>  发送短信，内容为 - 时从标准输入读取
  alias <卡标识> <别名> [备注] 保存 SIM 别名

配置与启动：
  wizard                       交互式配置 SIM、MySQL 和 Telegram
  scan                         只读探测本机串口和 SIM 卡
  rebind                       手动选择串口软链接，确认后写入配置
  serve [-config <路径>]       启动服务（默认命令）
  version                      查看版本

示例：gammu-smsd-go rescan
      gammu-smsd-go send yd1 10086 CXLL
`)
}
