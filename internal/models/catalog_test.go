package models

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestHardcodedAndAllowedResolution(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(dir, nil, "")
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	// 验证磁盘自动写入 models_current.json。
	if _, err := os.Stat(mgr.CurrentPath()); err != nil {
		t.Fatalf("expected %s to exist: %v", CurrentFileName, err)
	}
	if mgr.HasPrevious() {
		t.Fatal("fresh init should not have previous config yet")
	}

	cases := []struct {
		input string
		want  string
	}{
		{"deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash"},
		{"deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash"},
		{"mimo-v2.6", "xiaomi/mimo-v2.6-pro"},
		{"mimo-v2.6-pro", "xiaomi/mimo-v2.6-pro"},
		{"mimo-v2.6-flash", "xiaomi/mimo-v2.6-flash"},
		{"muse-spark-1.3-contributor", "meta/muse-spark-1.3-contributor"},
		{"Qwen3.8-Flash", "Qwen/Qwen3.8-Flash"},
	}
	for _, tc := range cases {
		got, ok := mgr.ResolveAllowed(tc.input)
		if !ok || got != tc.want {
			t.Fatalf("ResolveAllowed(%q) = (%q, %v), want (%q, true)", tc.input, got, ok, tc.want)
		}
	}
	if got, ok := mgr.ResolveAllowed("non-existent-model"); ok {
		t.Fatalf("unexpected allow for unknown model: %q", got)
	}
}

func TestSyncRemoteDualConfigAndRestore(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/provider/v1/models" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schemaVersion":       1,
			"catalogVersion":      "remote-v2",
			"refreshAfterSeconds": 300,
			"data": []map[string]any{
				{
					"id":             "deepseek/deepseek-v4.1-flash",
					"name":           "DeepSeek V4.1 Flash",
					"aliases":        []string{"deepseek-v4.1-flash"},
					"context_length": 1000000,
					"minimumPlan":    "individual-go",
				},
				{
					"id":             "remote/go-new-model",
					"name":           "Remote Go New",
					"aliases":        []string{"go-new"},
					"context_length": 512000,
					"minimumPlan":    "individual-go",
				},
				{
					"id":             "anthropic/claude-opus-5-5",
					"name":           "Claude Opus 5.5",
					"aliases":        []string{},
					"context_length": 1000000,
					"minimumPlan":    "individual-max",
				},
				{
					"id":             "hidden/go-hidden",
					"name":           "Hidden Go",
					"aliases":        []string{},
					"hidden":         true,
					"context_length": 1000000,
					"minimumPlan":    "individual-go",
				},
			},
		})
	}))
	defer ts.Close()

	dir := t.TempDir()
	mgr, err := NewManager(dir, ts.Client(), ts.URL)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// 手动关闭一条后再同步，验证已有勾选状态保留且产生 models_previous.json。
	if err := mgr.SetEnabled("meta/muse-spark-1.3-contributor", false); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	if !mgr.HasPrevious() {
		t.Fatal("expected models_previous.json after edit")
	}

	count, err := mgr.SyncRemote(context.Background())
	if err != nil {
		t.Fatalf("SyncRemote: %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 go models from remote, got %d", count)
	}
	if got, ok := mgr.ResolveAllowed("go-new"); !ok || got != "remote/go-new-model" {
		t.Fatalf("expected remote/go-new-model allowed, got (%q, %v)", got, ok)
	}
	if _, ok := mgr.ResolveAllowed("anthropic/claude-opus-5-5"); ok {
		t.Fatal("max-plan model must not be in Go allowlist")
	}
	if _, ok := mgr.ResolveAllowed("hidden/go-hidden"); ok {
		t.Fatal("hidden model must not be in allowlist")
	}
	if _, ok := mgr.ResolveAllowed("meta/muse-spark-1.3-contributor"); ok {
		t.Fatal("disabled model toggle should be preserved across sync")
	}

	// 验证手动增删与回退到上一次配置。
	if err := mgr.AddManual("custom/my-model", "My Custom", []string{"my-alias"}); err != nil {
		t.Fatalf("AddManual: %v", err)
	}
	if got, ok := mgr.ResolveAllowed("my-alias"); !ok || got != "custom/my-model" {
		t.Fatalf("manual model should resolve, got (%q, %v)", got, ok)
	}
	if err := mgr.RestorePrevious(); err != nil {
		t.Fatalf("RestorePrevious: %v", err)
	}
	if _, ok := mgr.ResolveAllowed("my-alias"); ok {
		t.Fatal("custom/my-model should disappear after restoring previous config")
	}
	if err := mgr.AddManual("custom/temp", "Temp", nil); err != nil {
		t.Fatalf("AddManual temp: %v", err)
	}
	if err := mgr.Remove("custom/temp"); err != nil {
		t.Fatalf("Remove temp: %v", err)
	}
	if _, ok := mgr.ResolveAllowed("custom/temp"); ok {
		t.Fatal("removed model should not resolve")
	}
}
