package wizard

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"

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

func findSIMPort(sim config.SIMProfileConfig, ports []ScannedPort) (ScannedPort, string, error) {
	var matches []ScannedPort
	var method string
	for _, port := range ports {
		if !port.ATResponsive {
			continue
		}
		m := matchSIM(sim, port)
		if m == "" || (method == byICCID && m != byICCID) {
			continue
		}
		if m != method {
			matches = nil
			method = m
		}
		matches = append(matches, port)
	}
	switch len(matches) {
	case 0:
		return ScannedPort{}, "", fmt.Errorf("未匹配到在线 SIM")
	case 1:
		return matches[0], method, nil
	default:
		// Multiple AT interfaces can report the same SIM. Keep an exact
		// known interface, but never guess a new one by enumeration order.
		for _, port := range matches {
			if sim.LastPort != "" && (sim.LastPort == port.Port || sim.LastPort == port.ByPath || sim.LastPort == port.ByIDPath) {
				return port, method, nil
			}
		}
		return ScannedPort{}, "", fmt.Errorf("%s 匹配到多个串口，无法确定目标", method)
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

func runRebind(ctx context.Context, p *prompter, out io.Writer, cfg *config.Config, opts ScanOptions, format string, deps Dependencies) (checks []bindingCheck, running bool, err error) {
	if format != "keep" && format != "by-path" && format != "by-id" {
		return nil, false, fmt.Errorf("重绑定格式应为 keep、by-path 或 by-id")
	}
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
	knownICCIDs := make(map[string]bool)
	for _, sim := range cfg.SIMs {
		if id := config.CanonicalICCID(sim.ICCID); id != "" {
			knownICCIDs[id] = true
		}
	}

	fmt.Fprintln(out, "正在扫描串口，按 ICCID / 本机号码重绑定 serial 软链接…")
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
		port, method, err := findSIMPort(sim, ports)
		if err != nil {
			fmt.Fprintf(out, "：跳过，%v。\n", err)
			continue
		}
		if method == byPhone && knownICCIDs[config.CanonicalICCID(port.ICCID)] {
			fmt.Fprintln(out, "：跳过，该串口的 ICCID 属于其他 SIM 档案。")
			continue
		}
		fmt.Fprintf(out, "：按%s匹配到 %s\n", method, port.Port)
		idx, err := rebindDevice(p, cfg, sim, reserved)
		if err != nil {
			return nil, running, err
		}
		if idx < 0 {
			continue
		}
		old := cfg.Devices[idx].Port
		link, err := rebindLink(port, old, format)
		if err != nil {
			fmt.Fprintf(out, "  跳过，%v。\n", err)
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
