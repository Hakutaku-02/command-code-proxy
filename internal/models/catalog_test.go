package models

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestHardcodedOnlyAndStrictIDResolution(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(dir, nil, "")
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	if _, err := os.Stat(mgr.CurrentPath()); err != nil {
		t.Fatalf("expected %s to exist: %v", CurrentFileName, err)
	}
	if mgr.HasPrevious() {
		t.Fatal("fresh init should not have previous config yet")
	}

	snap := mgr.Snapshot()
	if len(snap.Models) != 3 {
		t.Fatalf("expected strictly 3 hardcoded models on fresh init, got %d", len(snap.Models))
	}

	// 仅精确官方 ID 匹配（区分与不区分大小写），短名/别名必须拒绝。
	for _, id := range []string{
		"deepseek/deepseek-v4.1-flash",
		"xiaomi/mimo-v2.6-flash",
		"meta/muse-spark-1.3-contributor",
		"DEEPSEEK/DEEPSEEK-V4.1-FLASH",
	} {
		if got, ok := mgr.ResolveAllowed(id); !ok || got == "" {
			t.Fatalf("ResolveAllowed(%q) expected allowed, got (%q, %v)", id, got, ok)
		}
	}
	for _, rejected := range []string{
		"deepseek-v4.1-flash",
		"deepseek-v4.1-flash-1017",
		"mimo-v2.6-flash",
		"muse-spark-1.3-contributor",
		"xiaomi/mimo-v2.6-pro",
		"non-existent-model",
	} {
		if got, ok := mgr.ResolveAllowed(rejected); ok {
			t.Fatalf("expected %q rejected without aliases, got allowed (%q)", rejected, got)
		}
	}
}

func TestLoadCleansLegacyRemoteModelsAndUpgradesCore(t *testing.T) {
	dir := t.TempDir()
	// 模拟老版本（无 schema_version）遗留的 60+ 款同步模型与别名。
	legacy := map[string]any{
		"models": []map[string]any{
			{
				"id":      "xiaomi/mimo-v2.6-pro",
				"name":    "MiMo V2.6 Pro",
				"aliases": []string{"mimo-v2.6"},
				"source":  SourceHardcoded,
				"enabled": true,
			},
			{
				"id":      "deepseek/deepseek-v4.1-flash",
				"name":    "DeepSeek V4.1 Flash (latest)",
				"aliases": []string{"deepseek-v4.1-flash"},
				"source":  SourceHardcoded,
				"enabled": false,
			},
			{
				"id":      "Qwen/Qwen3.8-Flash",
				"name":    "Qwen 3.8 Flash",
				"source":  SourceRemoteGo,
				"enabled": true,
			},
		},
	}
	raw, _ := json.MarshalIndent(legacy, "", "  ")
	if err := os.WriteFile(dir+"/"+CurrentFileName, raw, 0o600); err != nil {
		t.Fatalf("seed legacy config: %v", err)
	}

	mgr, err := NewManager(dir, nil, "")
	if err != nil {
		t.Fatalf("NewManager reload: %v", err)
	}
	snap := mgr.Snapshot()
	if snap.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("expected schema_version=%d, got %d", CurrentSchemaVersion, snap.SchemaVersion)
	}
	if len(snap.Models) != 3 {
		t.Fatalf("expected legacy non-core models cleaned leaving 3 core models, got %d: %+v", len(snap.Models), snap.Models)
	}
	if snap.Models[0].ID != "deepseek/deepseek-v4.1-flash" || snap.Models[0].Name != "DeepSeek V4.1 Flash 1017" || snap.Models[0].Enabled {
		t.Fatalf("unexpected upgraded first core model (must preserve disabled toggle): %+v", snap.Models[0])
	}
	if _, ok := mgr.ResolveAllowed("Qwen/Qwen3.8-Flash"); ok {
		t.Fatal("legacy remote-go model should be removed on migration")
	}
}

func TestCacheRefreshMultiSelectAddAndRestore(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/provider/v1/models" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"catalogVersion": "remote-v2",
			"data": []map[string]any{
				{
					"id":             "deepseek/deepseek-v4.1-flash",
					"name":           "DeepSeek V4.1 Flash (latest)",
					"context_length": 1000000,
					"minimumPlan":    "individual-go",
				},
				{
					"id":             "remote/go-new-model",
					"name":           "Remote Go New",
					"context_length": 512000,
					"minimumPlan":    "individual-go",
				},
				{
					"id":             "anthropic/claude-opus-5-5",
					"name":           "Claude Opus 5.5",
					"context_length": 1000000,
					"minimumPlan":    "individual-max",
				},
				{
					"id":             "hidden/go-hidden",
					"name":           "Hidden Go",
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

	// 初始无缓存应返回空切片不报错。
	emptyCache, err := mgr.LoadCachedCatalog()
	if err != nil || len(emptyCache.Models) != 0 {
		t.Fatalf("expected empty cache initially, got len=%d err=%v", len(emptyCache.Models), err)
	}

	// 从官网更新缓存，写入 models_cache.json，但主列表仍只保持 3 款。
	cache, err := mgr.RefreshCatalogCache(context.Background())
	if err != nil {
		t.Fatalf("RefreshCatalogCache: %v", err)
	}
	if len(cache.Models) != 2 {
		t.Fatalf("expected 2 Go models in cache, got %d: %+v", len(cache.Models), cache.Models)
	}
	if len(mgr.Snapshot().Models) != 3 {
		t.Fatalf("refreshing cache must not alter main model list, got %d", len(mgr.Snapshot().Models))
	}

	reloadedCache, err := mgr.LoadCachedCatalog()
	if err != nil || len(reloadedCache.Models) != 2 {
		t.Fatalf("expected persisted cache with 2 models, got len=%d err=%v", len(reloadedCache.Models), err)
	}

	// 批量从缓存挑选添加，默认不放行（Enabled == false），且重复的 core 模型不重复加入。
	added, err := mgr.AddModelsFromCache(reloadedCache.Models)
	if err != nil {
		t.Fatalf("AddModelsFromCache: %v", err)
	}
	if added != 1 {
		t.Fatalf("expected 1 new model added (excluding existing core), got %d", added)
	}
	if _, ok := mgr.ResolveAllowed("remote/go-new-model"); ok {
		t.Fatal("newly added model from cache must default to disabled (not allowed)")
	}

	// 手动启用后再验证重加载保留（SchemaVersion == 2 不会误删已选模型）。
	if err := mgr.SetEnabled("remote/go-new-model", true); err != nil {
		t.Fatalf("SetEnabled true: %v", err)
	}
	mgr2, err := NewManager(dir, ts.Client(), ts.URL)
	if err != nil {
		t.Fatalf("NewManager reload after picking: %v", err)
	}
	if got, ok := mgr2.ResolveAllowed("remote/go-new-model"); !ok || got != "remote/go-new-model" {
		t.Fatalf("expected picked model preserved across restart, got (%q, %v)", got, ok)
	}

	// 验证修改后回退上次配置 & 删除。
	if err := mgr2.SetEnabled("remote/go-new-model", false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	if _, ok := mgr2.ResolveAllowed("remote/go-new-model"); ok {
		t.Fatal("SetEnabled(false) should disable remote/go-new-model")
	}
	if err := mgr2.RestorePrevious(); err != nil {
		t.Fatalf("RestorePrevious: %v", err)
	}
	if _, ok := mgr2.ResolveAllowed("remote/go-new-model"); !ok {
		t.Fatal("RestorePrevious should restore enabled state of remote/go-new-model")
	}
	if err := mgr2.Remove("remote/go-new-model"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if len(mgr2.Snapshot().Models) != 3 {
		t.Fatalf("expected 3 models after remove, got %d", len(mgr2.Snapshot().Models))
	}

	// 验证批量删除会一次轮转备份并可回退恢复。
	n, err := mgr2.RemoveMany([]string{"xiaomi/mimo-v2.6-flash", "meta/muse-spark-1.3-contributor"})
	if err != nil || n != 2 {
		t.Fatalf("RemoveMany expected 2 removed, got n=%d err=%v", n, err)
	}
	if len(mgr2.Snapshot().Models) != 1 {
		t.Fatalf("expected 1 model left after RemoveMany, got %d", len(mgr2.Snapshot().Models))
	}
	if err := mgr2.RestorePrevious(); err != nil {
		t.Fatalf("RestorePrevious after RemoveMany: %v", err)
	}
	if len(mgr2.Snapshot().Models) != 3 {
		t.Fatalf("expected 3 models restored after RemoveMany, got %d", len(mgr2.Snapshot().Models))
	}

	// 验证批量禁用/放行与一次轮转回退。
	u, err := mgr2.SetManyEnabled([]string{"deepseek/deepseek-v4.1-flash", "xiaomi/mimo-v2.6-flash"}, false)
	if err != nil || u != 2 {
		t.Fatalf("SetManyEnabled false expected 2 updated, got u=%d err=%v", u, err)
	}
	if enabled, _ := mgr2.AllowedCount(); enabled != 1 {
		t.Fatalf("expected 1 enabled after batch disable, got %d", enabled)
	}
	if u, err := mgr2.SetManyEnabled([]string{"deepseek/deepseek-v4.1-flash", "xiaomi/mimo-v2.6-flash"}, true); err != nil || u != 2 {
		t.Fatalf("SetManyEnabled true expected 2 updated, got u=%d err=%v", u, err)
	}
	if enabled, _ := mgr2.AllowedCount(); enabled != 3 {
		t.Fatalf("expected 3 enabled after batch allow, got %d", enabled)
	}
}

func TestCorruptedCurrentConfigFallsBackToPreviousThenCore(t *testing.T) {
	t.Run("current损坏时自动从previous恢复", func(t *testing.T) {
		dir := t.TempDir()
		mgr, err := NewManager(dir, nil, "")
		if err != nil {
			t.Fatalf("init NewManager: %v", err)
		}
		if _, err := mgr.AddModelsFromCache([]ModelEntry{{ID: "remote/fallback-ok", Name: "Fallback OK", Source: SourceRemoteGo}}); err != nil {
			t.Fatalf("AddModelsFromCache: %v", err)
		}
		if err := mgr.SetEnabled("remote/fallback-ok", true); err != nil {
			t.Fatalf("SetEnabled(true): %v", err)
		}
		// 再触发一次写入，使 models_previous.json 包含启用态的 remote/fallback-ok。
		if err := mgr.SetEnabled("remote/fallback-ok", false); err != nil {
			t.Fatalf("SetEnabled(false): %v", err)
		}
		// 破坏 models_current.json。
		if err := os.WriteFile(mgr.CurrentPath(), []byte("{broken json,"), 0o600); err != nil {
			t.Fatalf("corrupt current: %v", err)
		}

		reloaded, err := NewManager(dir, nil, "")
		if err != nil {
			t.Fatalf("expected fallback recovery, got err: %v", err)
		}
		if reloaded.LoadWarning() == "" {
			t.Fatal("expected LoadWarning after corruption recovery")
		}
		if _, ok := reloaded.ResolveAllowed("remote/fallback-ok"); !ok {
			t.Fatal("expected previous model remote/fallback-ok restored as enabled")
		}
		if _, err := os.Stat(mgr.CurrentPath() + ".corrupt"); err != nil {
			t.Fatalf("expected corrupt backup file saved: %v", err)
		}
	})

	t.Run("current和previous均损坏时回退内置核心模型", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/"+CurrentFileName, []byte("{bad"), 0o600); err != nil {
			t.Fatalf("seed corrupt current: %v", err)
		}
		if err := os.WriteFile(dir+"/"+PreviousFileName, []byte("{also bad"), 0o600); err != nil {
			t.Fatalf("seed corrupt previous: %v", err)
		}

		mgr, err := NewManager(dir, nil, "")
		if err != nil {
			t.Fatalf("expected core fallback, got err: %v", err)
		}
		if mgr.LoadWarning() == "" {
			t.Fatal("expected LoadWarning on core fallback")
		}
		if len(mgr.Snapshot().Models) != 3 {
			t.Fatalf("expected 3 core models on fallback, got %d", len(mgr.Snapshot().Models))
		}
	})
}
