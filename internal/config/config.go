// Package config 管理网关轻量配置与配置目录解析。
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	AppName               = "cmdc-proxy"
	DefaultListenHost     = "127.0.0.1"
	DefaultPort           = 11459
	DefaultCCVersion      = "1.96.2"
	MinSupportedCCVersion = "1.96.0"
	configFileName        = "proxy_gui_config.json"
)

// BuildFlavour 标识程序打包形态：默认为 "installed"（安装版），
// 打便携包时可通过 -ldflags "-X cmdc-proxy/internal/config.BuildFlavour=portable" 覆盖。
var BuildFlavour = "installed"

// Config 保存桌面端网关的可持久化设置。
type Config struct {
	ListenHost         string `json:"listen_host"`
	Port               int    `json:"port"`
	AutoStartProxy     bool   `json:"auto_start_proxy"`
	CloseToTray        bool   `json:"close_to_tray"`
	CommandCodeVersion string `json:"command_code_version"`
}

// Default 返回开箱即用的默认配置。
func Default() Config {
	return Config{
		ListenHost:         DefaultListenHost,
		Port:               DefaultPort,
		AutoStartProxy:     false,
		CloseToTray:        true,
		CommandCodeVersion: DefaultCCVersion,
	}
}

// Normalize 校验并补齐空字段，保证配置始终处于可用范围，并将低于最低要求的旧 CLI 版本自动升至默认版本。
func (c *Config) Normalize() {
	if c.ListenHost == "" {
		c.ListenHost = DefaultListenHost
	}
	if c.Port <= 0 || c.Port > 65535 {
		c.Port = DefaultPort
	}
	if norm, ok := NormalizeSemver(c.CommandCodeVersion); !ok || CompareSemver(norm, MinSupportedCCVersion) < 0 {
		c.CommandCodeVersion = DefaultCCVersion
	} else {
		c.CommandCodeVersion = norm
	}
}

// NormalizeSemver 校验并规范化 x.y.z 形式的版本号（允许前导 v 与预发布后缀）。
func NormalizeSemver(v string) (string, bool) {
	s := strings.TrimSpace(v)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if _, _, ok := parseSemver(s); !ok {
		return "", false
	}
	return s, true
}

// CompareSemver 按语义化版本比较 a 与 b（a < b 返回 -1，相等返回 0，a > b 返回 1）。
// 若任一版本号无法解析，则按非合法版本低于合法版本处理。
func CompareSemver(a, b string) int {
	pa, preA, okA := parseSemver(a)
	pb, preB, okB := parseSemver(b)
	switch {
	case !okA && !okB:
		return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
	case !okA:
		return -1
	case !okB:
		return 1
	}
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1
		}
		if pa[i] > pb[i] {
			return 1
		}
	}
	switch {
	case preA == "" && preB == "":
		return 0
	case preA == "":
		return 1
	case preB == "":
		return -1
	default:
		return strings.Compare(preA, preB)
	}
}

func parseSemver(v string) ([3]int, string, bool) {
	var parts [3]int
	s := strings.TrimSpace(v)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if s == "" {
		return parts, "", false
	}
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	segs := strings.Split(s, ".")
	if len(segs) < 2 || len(segs) > 3 {
		return parts, "", false
	}
	for i, seg := range segs {
		if seg == "" {
			return parts, "", false
		}
		for j := 0; j < len(seg); j++ {
			if seg[j] < '0' || seg[j] > '9' {
				return parts, "", false
			}
		}
		n, err := strconv.Atoi(seg)
		if err != nil {
			return parts, "", false
		}
		parts[i] = n
	}
	return parts, pre, true
}

// ResolveDir 返回配置根目录，优先读取 CMDC_PAK_CONFIG_DIR（方便测试隔离），
// 否则使用系统配置目录下的 cmdc-pak，从而直接复用现有账号池。
func ResolveDir() (string, error) {
	if override := os.Getenv("CMDC_PAK_CONFIG_DIR"); override != "" {
		return override, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "cmdc-pak"), nil
}

// ResolveLogDir 返回持久化日志目录：
// 1. 优先读取 CMDC_PROXY_LOG_DIR（便于测试隔离）；
// 2. 若为便携版（BuildFlavour=="portable" 或可执行文件同目录存在 .portable / portable 文件）
//    且同目录可写，则返回 <exe目录>/logs；
// 3. 安装版（或便携目录不可写时回退）严格按 Windows 规范使用 %LocalAppData%\cmdc-proxy\logs。
func ResolveLogDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("CMDC_PROXY_LOG_DIR")); override != "" {
		return override, nil
	}
	var exeDir string
	if exePath, err := os.Executable(); err == nil && exePath != "" {
		exeDir = filepath.Dir(exePath)
	}
	cacheDir, _ := os.UserCacheDir()
	cfgDir, _ := os.UserConfigDir()
	return resolveLogDir(BuildFlavour, exeDir, os.Getenv("LOCALAPPDATA"), cacheDir, cfgDir)
}

func resolveLogDir(buildFlavour, exeDir, localAppData, cacheDir, cfgDir string) (string, error) {
	portable := strings.EqualFold(strings.TrimSpace(buildFlavour), "portable") || hasPortableMarker(exeDir)
	if portable && exeDir != "" {
		candidate := filepath.Join(exeDir, "logs")
		if ensureWritableDir(candidate) == nil {
			return candidate, nil
		}
	}
	for _, base := range []string{localAppData, cacheDir, cfgDir} {
		base = strings.TrimSpace(base)
		if base != "" {
			return filepath.Join(base, AppName, "logs"), nil
		}
	}
	return "", errors.New("无法确定本地日志目录")
}

func hasPortableMarker(exeDir string) bool {
	if exeDir == "" {
		return false
	}
	for _, name := range []string{".portable", "portable"} {
		info, err := os.Stat(filepath.Join(exeDir, name))
		if err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func ensureWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

// Load 从配置目录加载网关配置；若文件不存在则返回默认配置。
func Load(dir string) (Config, error) {
	cfg := Default()
	path := filepath.Join(dir, configFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, err
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Default(), err
	}
	cfg.Normalize()
	return cfg, nil
}

// Save 使用临时文件+重命名方式原子写入网关配置，不触碰同目录下的其他程序配置。
func Save(dir string, cfg Config) error {
	cfg.Normalize()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	target := filepath.Join(dir, configFileName)
	tmp, err := os.CreateTemp(dir, configFileName+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}
