package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	ExampleBotToken  = "123456789:REPLACE_WITH_YOUR_BOT_TOKEN"
	ExampleChatID    = "-1001234567890"
	ExampleMySQLUser = "smsd:change_me@"
)

var examplePlaceholderICCIDs = map[string]struct{}{
	"89860011112222333344": {},
	"89860155556666777788": {},
}

// IsPlaceholderSIM reports whether s matches one of the dummy SIM entries shipped in config.example.yaml.
func IsPlaceholderSIM(s SIMProfileConfig) bool {
	canon := CanonicalICCID(s.ICCID)
	if canon != "" {
		if _, ok := examplePlaceholderICCIDs[canon]; ok {
			return true
		}
	}
	return false
}

// IsPlaceholderBotToken reports whether token is empty or equals the config.example.yaml placeholder.
func IsPlaceholderBotToken(token string) bool {
	t := strings.TrimSpace(token)
	return t == "" || t == ExampleBotToken || strings.Contains(t, "REPLACE_WITH_YOUR_BOT_TOKEN")
}

// IsPlaceholderChatID reports whether chatID equals the config.example.yaml placeholder.
func IsPlaceholderChatID(chatID string) bool {
	return strings.TrimSpace(chatID) == ExampleChatID
}

// IsPlaceholderDSN reports whether dsn is empty or still uses the example default password.
func IsPlaceholderDSN(dsn string) bool {
	d := strings.TrimSpace(dsn)
	return d == "" || strings.Contains(d, ExampleMySQLUser)
}

// LooksLikeTemplateConfig reports whether cfg still looks like an unconfigured config.example.yaml.
func LooksLikeTemplateConfig(cfg *Config) bool {
	if cfg == nil {
		return true
	}
	if IsPlaceholderDSN(cfg.MySQL.DSN) {
		return true
	}
	if cfg.Telegram.IsEnabled() && IsPlaceholderBotToken(cfg.Telegram.BotToken) {
		return true
	}
	return false
}

// LoadLenient reads and unmarshals an existing YAML config without requiring Validate() to pass,
// allowing the interactive wizard to pre-populate defaults even from partial or template files.
func LoadLenient(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %q: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse yaml config %q: %w", path, err)
	}
	cfg.ApplyDefaults()
	return &cfg, nil
}

// FilterPlaceholderSIMs returns a copy of sims with dummy entries from config.example.yaml removed.
func FilterPlaceholderSIMs(sims []SIMProfileConfig) []SIMProfileConfig {
	if len(sims) == 0 {
		return nil
	}
	out := make([]SIMProfileConfig, 0, len(sims))
	for _, s := range sims {
		if IsPlaceholderSIM(s) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// MarshalCommentedYAML validates cfg, serializes it to cleanly indented YAML with Chinese
// section comments, and verifies round-trip parsing before returning the bytes.
func MarshalCommentedYAML(cfg *Config) ([]byte, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is nil")
	}
	cp := *cfg
	cp.Devices = append([]DeviceConfig(nil), cfg.Devices...)
	cp.SIMs = append([]SIMProfileConfig(nil), cfg.SIMs...)
	cp.Telegram.ChatIDs = append([]string(nil), cfg.Telegram.ChatIDs...)
	cp.Telegram.AllowedUserIDs = append([]int64(nil), cfg.Telegram.AllowedUserIDs...)

	cp.ApplyDefaults()
	if err := cp.Validate(); err != nil {
		return nil, fmt.Errorf("validate config before marshal: %w", err)
	}

	var doc yaml.Node
	if err := doc.Encode(&cp); err != nil {
		return nil, fmt.Errorf("encode yaml node: %w", err)
	}

	sectionComments := map[string]string{
		"log":      "日志配置",
		"service":  "守护服务与本地 CLI 控制通道配置",
		"devices":  "物理 TTY 串口池（支持多串口并发监听、断线自愈与动态 SIM 漂移追踪）",
		"sims":     "SIM 卡逻辑档案与快捷发信别名映射（按 ICCID / 本机手机号绑定，不受 TTY 顺序变化影响）",
		"mysql":    "Gammu 兼容 MySQL 存储与自动重连配置",
		"telegram": "Telegram Bot 推送与交互命令配置",
	}

	if doc.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(doc.Content); i += 2 {
			k := doc.Content[i]
			if comment, ok := sectionComments[k.Value]; ok {
				k.HeadComment = comment
			}
		}
	}

	var buf bytes.Buffer
	buf.WriteString("# gammu-smsd-go 配置文件\n")
	buf.WriteString("# 由 gammu-smsd-go wizard 生成（可随时重新运行 `gammu-smsd-go wizard` 增量更新）\n\n")

	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		_ = enc.Close()
		return nil, fmt.Errorf("marshal yaml: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("finalize yaml encoder: %w", err)
	}

	out := buf.Bytes()
	if _, err := Parse(out); err != nil {
		return nil, fmt.Errorf("round-trip verify generated yaml failed: %w", err)
	}
	return out, nil
}

// WriteFileAtomic writes data atomically with at most 0640 permissions, optionally
// backing up the original and preserving ownership where permitted.
func WriteFileAtomic(path string, data []byte, createBackup bool) (string, error) {
	return writeFileAtomic(path, data, createBackup, nil)
}

func writeFileAtomic(path string, data []byte, createBackup bool, expected []byte) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create config directory %q: %w", dir, err)
	}

	origInfo, statErr := os.Stat(path)
	if statErr != nil && (!os.IsNotExist(statErr) || expected != nil) {
		return "", statErr
	}
	mode := os.FileMode(0o640)
	if origInfo != nil && origInfo.Mode().Perm()&0o040 == 0 {
		mode = 0o600
	}

	var backupPath string
	tmp, err := os.CreateTemp(dir, ".config.yaml.tmp.*")
	if err != nil {
		return backupPath, fmt.Errorf("create temp config file in %q: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return backupPath, fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return backupPath, fmt.Errorf("chmod temp config file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return backupPath, fmt.Errorf("sync temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return backupPath, fmt.Errorf("close temp config file: %w", err)
	}

	preserveOwnership(tmpPath, origInfo, dir)

	if origInfo != nil && createBackup {
		origBytes, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if expected != nil && !bytes.Equal(origBytes, expected) {
			return "", fmt.Errorf("配置文件在保存前已被修改，请重试")
		}
		backupPath = fmt.Sprintf("%s.bak.%s", path, time.Now().Format("20060102-150405.000000000"))
		backup, err := os.OpenFile(backupPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return "", fmt.Errorf("create config backup: %w", err)
		}
		_, writeErr := backup.Write(origBytes)
		closeErr := backup.Close()
		if writeErr != nil || closeErr != nil {
			_ = os.Remove(backupPath)
			return "", fmt.Errorf("write config backup: %w", errors.Join(writeErr, closeErr))
		}
		preserveOwnership(backupPath, origInfo, dir)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return backupPath, fmt.Errorf("replace config file %q: %w", path, err)
	}
	cleanupTmp = false
	return backupPath, nil
}
