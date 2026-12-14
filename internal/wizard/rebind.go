package wizard

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/worker"
)

const (
	byICCID = "ICCID"
	byPhone = "本机号码"
)

// A number is a fallback only when an ICCID is missing. A recycled phone
// number must never override a known, different card.
func matchSIM(sim config.SIMProfileConfig, port ScannedPort) string {
	want, got := config.CanonicalICCID(sim.ICCID), config.CanonicalICCID(port.ICCID)
	if want != "" && got != "" {
		if want == got {
			return byICCID
		}
		return ""
	}
	if n := config.CanonicalPhoneDigits(sim.PhoneNumber); n != "" && n == config.CanonicalPhoneDigits(port.PhoneNumber) {
		return byPhone
	}
	return ""
}

func matchingSIMPorts(sim config.SIMProfileConfig, ports []ScannedPort, knownICCIDs map[string]bool) ([]ScannedPort, string) {
	var matches []ScannedPort
	var method string
	for _, port := range ports {
		if !port.ATResponsive {
			continue
		}
		m := matchSIM(sim, port)
		if m == byPhone && knownICCIDs[config.CanonicalICCID(port.ICCID)] {
			continue
		}
		if m == "" || (method == byICCID && m != byICCID) {
			continue
		}
		if m != method {
			matches = nil
			method = m
		}
		matches = append(matches, port)
	}
	return matches, method
}

// udev uses decimal in USB topology names (:1.10), hex in IDs (-if0a).
var usbInterfaceSuffix = regexp.MustCompile(`(?::[0-9]+\.([0-9]+)|-if([0-9a-fA-F]{2}))(?:-port[0-9]+)?$`)

func usbInterface(path string) int {
	match := usbInterfaceSuffix.FindStringSubmatch(filepath.Base(path))
	if match == nil {
		return -1
	}
	raw, base := match[1], 10
	if raw == "" {
		raw, base = match[2], 16
	}
	n, err := strconv.ParseUint(raw, base, 8)
	if err != nil {
		return -1
	}
	return int(n)
}

func chooseATPort(p *prompter, matches []ScannedPort, old, format string) (ScannedPort, string, error) {
	type candidate struct {
		port ScannedPort
		link string
	}
	var choices []candidate
	original := usbInterface(old)
	var preferred []candidate
	for _, port := range matches {
		link, err := rebindLink(port, old, format)
		if err != nil {
			fmt.Fprintf(p.out, "  跳过，%v。\n", err)
			continue
		}
		if old == port.Port || old == port.ByIDPath || old == port.ByPath {
			return port, link, nil
		}
		c := candidate{port, link}
		choices = append(choices, c)
		if original >= 0 && usbInterface(link) == original {
			preferred = append(preferred, c)
		}
	}
	if len(choices) == 0 {
		return ScannedPort{}, "", nil
	}
	if len(choices) == 1 {
		return choices[0].port, choices[0].link, nil
	}
	if len(preferred) == 1 {
		fmt.Fprintf(p.out, "  已匹配原 USB 接口号 %d。\n", original)
		return preferred[0].port, preferred[0].link, nil
	}
	for i, c := range choices {
		fmt.Fprintf(p.out, "  %d) %s → %s（IMEI %s，ICCID %s）\n", i+1, c.port.Port, c.link, dashVal(c.port.IMEI), dashVal(c.port.ICCID))
	}
	for {
		raw, err := p.askLine("匹配到多个 AT 口，请选择目标编号（0 跳过）", "0")
		if err != nil {
			return ScannedPort{}, "", err
		}
		if raw == "0" {
			return ScannedPort{}, "", nil
		}
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= len(choices) {
			return choices[n-1].port, choices[n-1].link, nil
		}
		fmt.Fprintln(p.out, "请输入有效的 AT 口编号。")
	}
}

func rebindLink(port ScannedPort, oldPath, format string) (string, error) {
	if format == "keep" {
		format = "by-path"
		dir := filepath.Dir(oldPath)
		if dir == "/dev/serial/by-id" || (dir != "/dev/serial/by-path" && port.ByPath == "" && port.ByIDPath != "") {
			format = "by-id"
		}
	}
	link := port.ByPath
	if format == "by-id" {
		link = port.ByIDPath
	}
	if link == "" {
		return "", fmt.Errorf("%s 没有可用的 %s 软链接", port.Port, format)
	}
	return link, nil
}

// Older configs have independent device and SIM lists. Never zip them by index.
func rebindDevice(p *prompter, cfg *config.Config, sim config.SIMProfileConfig, reserved map[string]bool) (int, error) {
	if sim.LastPort != "" {
		for i, dev := range cfg.Devices {
			if dev.Port == sim.LastPort {
				return i, nil
			}
		}
	}
	if len(cfg.Devices) == 1 && len(cfg.SIMs) == 1 {
		return 0, nil
	}
	available := false
	for i, dev := range cfg.Devices {
		if !reserved[dev.Port] {
			if !available {
				fmt.Fprintf(p.out, "请指定此卡原来对应的设备（上次路径：%s）：\n", dashVal(sim.LastPort))
				available = true
			}
			fmt.Fprintf(p.out, "  %d) %s %s\n", i+1, dev.Port, dev.Label)
		}
	}
	if !available {
		fmt.Fprintln(p.out, "  跳过，没有未绑定的原设备。")
		return -1, nil
	}
	for {
		raw, err := p.askLine("原设备编号（0 跳过）", "0")
		if err != nil {
			return -1, err
		}
		if raw == "0" {
			return -1, nil
		}
		n, err := strconv.Atoi(raw)
		if err == nil && n > 0 && n <= len(cfg.Devices) && !reserved[cfg.Devices[n-1].Port] {
			return n - 1, nil
		}
		fmt.Fprintln(p.out, "请选择可用的设备编号。")
	}
}

func reservedPorts(sims []config.SIMProfileConfig) (map[string]bool, error) {
	reserved := make(map[string]bool)
	for _, sim := range sims {
		if sim.LastPort == "" {
			continue
		}
		if reserved[sim.LastPort] {
			return nil, fmt.Errorf("多个 SIM 档案的 last_port 为 %s，请先确认原设备", sim.LastPort)
		}
		reserved[sim.LastPort] = true
	}
	return reserved, nil
}

type bindingCheck struct {
	port, link string
	node       worker.NodeIdentity
}

// Recheck after the user confirms: a link may have moved, disappeared or
// been recreated under the same name while the preview was on screen.
func verifyBindings(checks []bindingCheck, devices []config.DeviceConfig, inspect worker.NodeInspector) error {
	for _, check := range checks {
		for _, path := range []string{check.port, check.link} {
			node, err := inspect(path)
			if err != nil || node != check.node {
				return fmt.Errorf("串口 %s 已变更或断开，请重新扫描，未写入配置", path)
			}
		}
	}
	seen := make(map[worker.NodeIdentity]string)
	for _, dev := range devices {
		node, err := inspect(dev.Port)
		if err != nil {
			continue // Unmatched devices may already have been offline.
		}
		if other, exists := seen[node]; exists {
			return fmt.Errorf("重绑定冲突：%s 和 %s 指向同一串口，未写入配置", other, dev.Port)
		}
		seen[node] = dev.Port
	}
	return nil
}

func selectRebindFormat(p *prompter, format string) (string, error) {
	if format != "" {
		switch format {
		case "keep", "by-path", "by-id":
			return format, nil
		default:
			return "", fmt.Errorf("重绑定格式应为 keep、by-path 或 by-id")
		}
	}
	fmt.Fprintln(p.out, "请选择串口重绑定方式：")
	fmt.Fprintln(p.out, "  1) keep     沿用原软链接格式，普通 TTY 优先转为 by-path")
	fmt.Fprintln(p.out, "  2) by-path  按 USB 物理插口固定（/dev/serial/by-path/，适合同型号猫池）")
	fmt.Fprintln(p.out, "  3) by-id    按设备序列号固定（/dev/serial/by-id/，需要唯一序列号）")
	for {
		choice, err := p.askLine("请输入编号或格式名称", "keep")
		if err != nil {
			return "", err
		}
		switch strings.ToLower(choice) {
		case "1", "keep":
			return "keep", nil
		case "2", "by-path":
			return "by-path", nil
		case "3", "by-id":
			return "by-id", nil
		}
		fmt.Fprintln(p.out, "请输入 1、2、3 或 keep、by-path、by-id。")
	}
}

func runRebind(ctx context.Context, p *prompter, out io.Writer, cfg *config.Config, opts ScanOptions, format string, deps Dependencies) (checks []bindingCheck, running bool, err error) {
	if err := cfg.Validate(); err != nil {
		return nil, false, err
	}
	if len(cfg.SIMs) == 0 {
		return nil, false, fmt.Errorf("请先在 sims 中配置 ICCID 或本机号码")
	}
	reserved, err := reservedPorts(cfg.SIMs)
	if err != nil {
		return nil, false, err
	}
	format, err = selectRebindFormat(p, format)
	if err != nil {
		return nil, false, err
	}
	knownICCIDs := make(map[string]bool)
	for _, sim := range cfg.SIMs {
		if id := config.CanonicalICCID(sim.ICCID); id != "" {
			knownICCIDs[id] = true
		}
	}

	fmt.Fprintf(out, "正在扫描串口，按 ICCID / 本机号码重绑定 serial 软链接（%s）…\n", format)
	opts.LiveSIM = true
	ports, running := ScanPorts(ctx, opts, deps)
	if ctx.Err() != nil || p.isAborted() {
		return nil, running, p.abortError()
	}
	for _, port := range ports {
		if port.Source == "daemon" && port.ProbeError != "" {
			fmt.Fprintf(out, "%s：%s，已跳过该串口。\n", port.Port, port.ProbeError)
		}
	}
	changed := false
	devices, sims := slices.Clone(cfg.Devices), slices.Clone(cfg.SIMs)
	for i, sim := range cfg.SIMs {
		fmt.Fprintf(out, "\nSIM %s（ICCID %s，本机号码 %s）", dashVal(sim.ID), dashVal(sim.ICCID), dashVal(sim.PhoneNumber))
		matches, method := matchingSIMPorts(sim, ports, knownICCIDs)
		if len(matches) == 0 {
			fmt.Fprintln(out, "：跳过，未匹配到在线 SIM。")
			continue
		}
		fmt.Fprintf(out, "：按%s匹配到 %d 个串口\n", method, len(matches))
		idx, err := rebindDevice(p, cfg, sim, reserved)
		if err != nil {
			return nil, running, err
		}
		if idx < 0 {
			continue
		}
		old := cfg.Devices[idx].Port
		port, link, err := chooseATPort(p, matches, old, format)
		if err != nil {
			return nil, running, err
		}
		if link == "" {
			continue
		}
		reserved[old] = true
		checks = append(checks, bindingCheck{port: port.Port, link: link, node: port.node})
		devices[idx].Port = link
		sims[i].LastPort = link
		changed = changed || old != link || sim.LastPort != link
		fmt.Fprintf(out, "  %s → %s\n", old, link)
	}

	// Validate the final mapping, not intermediate states during a port swap.
	if !changed {
		return nil, running, nil
	}
	if err := verifyBindings(checks, devices, deps.InspectNode); err != nil {
		return nil, running, err
	}
	if _, err := reservedPorts(sims); err != nil {
		return nil, running, err
	}
	cfg.Devices, cfg.SIMs = devices, sims
	return checks, running, nil
}
