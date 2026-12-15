package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveLogDir(t *testing.T) {
	t.Run("环境变量覆盖优先", func(t *testing.T) {
		custom := t.TempDir()
		t.Setenv("CMDC_PROXY_LOG_DIR", custom)
		got, err := ResolveLogDir()
		if err != nil {
			t.Fatalf("ResolveLogDir failed: %v", err)
		}
		if got != custom {
			t.Fatalf("got %q, want %q", got, custom)
		}
	})

	t.Run("安装版使用 LocalAppData 标准目录", func(t *testing.T) {
		exeDir := t.TempDir()
		localAppData := filepath.Join(t.TempDir(), "LocalAppData")
		got, err := resolveLogDir("installed", exeDir, localAppData, "", "")
		if err != nil {
			t.Fatalf("resolveLogDir failed: %v", err)
		}
		want := filepath.Join(localAppData, "cmdc-proxy", "logs")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("BuildFlavour 为 portable 时使用同目录 logs", func(t *testing.T) {
		exeDir := t.TempDir()
		localAppData := filepath.Join(t.TempDir(), "LocalAppData")
		got, err := resolveLogDir("portable", exeDir, localAppData, "", "")
		if err != nil {
			t.Fatalf("resolveLogDir failed: %v", err)
		}
		want := filepath.Join(exeDir, "logs")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("存在 .portable 标记文件时走便携目录", func(t *testing.T) {
		exeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(exeDir, ".portable"), nil, 0o600); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		localAppData := filepath.Join(t.TempDir(), "LocalAppData")
		got, err := resolveLogDir("installed", exeDir, localAppData, "", "")
		if err != nil {
			t.Fatalf("resolveLogDir failed: %v", err)
		}
		want := filepath.Join(exeDir, "logs")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("便携路径不可写时回退到标准本地目录", func(t *testing.T) {
		base := t.TempDir()
		// 在 exeDir 下预先放一个同名常规文件 "logs"，使 MkdirAll(logs) 失败模拟只读/不可创建目录。
		if err := os.WriteFile(filepath.Join(base, "logs"), []byte("blocker"), 0o600); err != nil {
			t.Fatalf("write blocker: %v", err)
		}
		localAppData := filepath.Join(t.TempDir(), "LocalAppData")
		got, err := resolveLogDir("portable", base, localAppData, "", "")
		if err != nil {
			t.Fatalf("resolveLogDir failed: %v", err)
		}
		want := filepath.Join(localAppData, "cmdc-proxy", "logs")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestDefaultConfigAutoStartProxyDisabled(t *testing.T) {
	def := Default()
	if def.AutoStartProxy {
		t.Fatalf("expected Default().AutoStartProxy to be false, got true")
	}
	loaded, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load on empty dir failed: %v", err)
	}
	if loaded.AutoStartProxy {
		t.Fatalf("expected Load() default AutoStartProxy to be false, got true")
	}
}

func TestNormalizeUpgradesLegacyCLIVersion(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", DefaultCCVersion},
		{"1.62.1", DefaultCCVersion},
		{"1.58.1", DefaultCCVersion},
		{"1.95.9", DefaultCCVersion},
		{"1.96.0", "1.96.0"},
		{"1.96.2", "1.96.2"},
		{"1.97.0", "1.97.0"},
	}
	for _, tc := range cases {
		cfg := Config{CommandCodeVersion: tc.in}
		cfg.Normalize()
		if cfg.CommandCodeVersion != tc.want {
			t.Fatalf("Normalize(%q) = %q, want %q", tc.in, cfg.CommandCodeVersion, tc.want)
		}
	}
}

func TestLoadUpgradesStaleCommandCodeVersion(t *testing.T) {
	dir := t.TempDir()
	stale := `{"listen_host":"127.0.0.1","port":11459,"command_code_version":"1.62.1"}`
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(stale), 0o600); err != nil {
		t.Fatalf("write stale config: %v", err)
	}
	loaded, err := Load(dir)
	if err != nil {
		t.Fatalf("Load stale config failed: %v", err)
	}
	if loaded.CommandCodeVersion != DefaultCCVersion {
		t.Fatalf("expected stale version upgraded to %q, got %q", DefaultCCVersion, loaded.CommandCodeVersion)
	}

	// 已高于内置默认版本的配置应保持不变。
	newer := `{"listen_host":"127.0.0.1","port":11459,"command_code_version":"2.1.0"}`
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(newer), 0o600); err != nil {
		t.Fatalf("write newer config: %v", err)
	}
	loadedNewer, err := Load(dir)
	if err != nil {
		t.Fatalf("Load newer config failed: %v", err)
	}
	if loadedNewer.CommandCodeVersion != "2.1.0" {
		t.Fatalf("expected newer version preserved as 2.1.0, got %q", loadedNewer.CommandCodeVersion)
	}
}

func TestCompareSemverAndNormalize(t *testing.T) {
	if CompareSemver("1.62.1", "1.96.2") >= 0 {
		t.Fatalf("expected 1.62.1 < 1.96.2")
	}
	if CompareSemver("1.100.0", "1.96.2") <= 0 {
		t.Fatalf("expected 1.100.0 > 1.96.2")
	}
	if CompareSemver("v1.96.2", "1.96.2") != 0 {
		t.Fatalf("expected v1.96.2 == 1.96.2")
	}
	if got, ok := NormalizeSemver(" v1.97.0 "); !ok || got != "1.97.0" {
		t.Fatalf("NormalizeSemver failed: got=%q ok=%v", got, ok)
	}
	if _, ok := NormalizeSemver("not-a-version"); ok {
		t.Fatalf("expected invalid semver to return ok=false")
	}
}
