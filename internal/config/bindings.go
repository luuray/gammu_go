package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"

	"gopkg.in/yaml.v3"
)

// PortBinding is one scanner result, in the order of the running device slots.
type PortBinding struct {
	ICCID   string `json:"iccid,omitempty"`
	OldPort string `json:"old_port"`
	Port    string `json:"port"`
	Skipped string `json:"skipped,omitempty"`
	Saved   bool   `json:"saved,omitempty"`
}

// BindingFile tracks only the sections owned by the serial manager. Rescans
// are serialized by the manager; unrelated edits are read afresh on each save.
type BindingFile struct {
	path    string
	devices []DeviceConfig
	sims    []SIMProfileConfig
}

func NewBindingFile(path string, cfg *Config) *BindingFile {
	return &BindingFile{path: path, devices: cfg.Devices, sims: cfg.SIMs}
}

// Save applies the final mapping as a unit, including swaps and missing
// last_port values. No file is rewritten for a no-op or an all-skipped scan.
func (f *BindingFile) Save(ctx context.Context, bindings []PortBinding) error {
	path, err := filepath.EvalSymlinks(f.path)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	cfg, err := Parse(raw)
	if err != nil {
		return errors.New("无法验证当前配置文件，请检查 YAML 配置")
	}
	if len(bindings) != len(cfg.Devices) || !reflect.DeepEqual(cfg.Devices, f.devices) || !reflect.DeepEqual(cfg.SIMs, f.sims) {
		return errors.New("磁盘上的 devices 或 sims 已更改，请重启服务加载新配置后再扫描")
	}

	profiles := make(map[string]int)
	for i, sim := range cfg.SIMs {
		if id := CanonicalICCID(sim.ICCID); id != "" {
			profiles[id] = i
		}
	}
	var changed []int
	for i, b := range bindings {
		if b.Skipped != "" {
			continue
		}
		id := CanonicalICCID(b.ICCID)
		if id == "" || b.OldPort != cfg.Devices[i].Port || b.Port == "" {
			return fmt.Errorf("设备 %d 的扫描结果与当前配置不符", i+1)
		}
		cfg.Devices[i].Port = b.Port
		j, matched := profiles[id]
		if b.Port != b.OldPort || (matched && cfg.SIMs[j].LastPort != b.Port) {
			changed = append(changed, i)
		}
		if matched {
			cfg.SIMs[j].LastPort = b.Port
		}
	}
	if len(changed) == 0 {
		return ctx.Err()
	}
	seen := make(map[string]bool)
	for _, sim := range cfg.SIMs {
		if sim.LastPort != "" && seen[sim.LastPort] {
			return fmt.Errorf("多个 SIM 档案指向 %s，请检查 last_port", sim.LastPort)
		}
		seen[sim.LastPort] = true
	}

	// Edit the original YAML tree rather than serializing default values,
	// dropping comments, or removing fields from a newer configuration.
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	if dec.Decode(&doc) != nil || len(doc.Content) != 1 || dec.Decode(new(yaml.Node)) != io.EOF {
		return errors.New("配置文件应仅包含一个 YAML 文档")
	}
	for i, dev := range cfg.Devices {
		if dev.Port != f.devices[i].Port {
			if err := setPath(doc.Content[0], "devices", i, "port", dev.Port); err != nil {
				return err
			}
		}
	}
	for i, sim := range cfg.SIMs {
		if sim.LastPort != f.sims[i].LastPort {
			if err := setPath(doc.Content[0], "sims", i, "last_port", sim.LastPort); err != nil {
				return err
			}
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	verified, err := Parse(buf.Bytes())
	if err != nil || !reflect.DeepEqual(cfg, verified) {
		return errors.New("更新后的配置校验失败，未写入文件")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := writeFileAtomic(path, buf.Bytes(), true, raw); err != nil {
		return err
	}
	f.devices, f.sims = cfg.Devices, cfg.SIMs
	for _, i := range changed {
		bindings[i].Saved = true
	}
	return nil
}

func yamlField(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func setPath(root *yaml.Node, section string, index int, key, path string) error {
	list := yamlField(root, section)
	if list == nil || list.Kind != yaml.SequenceNode || index >= len(list.Content) || list.Content[index].Kind != yaml.MappingNode {
		return fmt.Errorf("无法更新 %s[%d].%s，请检查 YAML 结构", section, index, key)
	}
	item := list.Content[index]
	value := yamlField(item, key)
	if value == nil {
		value = &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle}
		item.Content = append(item.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
	}
	if value.Kind != yaml.ScalarNode || value.Anchor != "" {
		return fmt.Errorf("无法自动修改使用 YAML 引用的 %s[%d].%s", section, index, key)
	}
	value.Tag, value.Value = "!!str", path
	return nil
}
