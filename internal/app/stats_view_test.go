package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"cmdc-proxy/internal/accounts"
	"cmdc-proxy/internal/cc"
	"cmdc-proxy/internal/config"
	"cmdc-proxy/internal/models"
	"cmdc-proxy/internal/proxy"
	"cmdc-proxy/internal/stats"
)

func newTestGatewayApp(t *testing.T, withEvents bool) *GatewayApp {
	t.Helper()
	dir := t.TempDir()
	store := accounts.NewStoreWithKey(dir, accounts.DeriveKey("test-key"))
	catalog, err := models.NewManager(dir, nil, cc.DefaultBaseURL)
	if err != nil {
		t.Fatalf("models.NewManager: %v", err)
	}
	st, err := stats.NewStore(dir)
	if err != nil {
		t.Fatalf("stats.NewStore: %v", err)
	}
	if withEvents {
		now := time.Now()
		for _, ev := range []stats.Event{
			{
				Timestamp:       now.Add(-30 * time.Minute),
				Model:           "deepseek/deepseek-v4.1-flash",
				WorkingDir:      `D:\Work\alpha`,
				Stream:          true,
				Status:          200,
				Success:         true,
				DurationMs:      420,
				InputTokens:     1500,
				OutputTokens:    400,
				CacheReadTokens: 800,
				ToolCalls:       3,
			},
			{
				Timestamp:       now.Add(-15 * time.Minute),
				Model:           "xiaomi/mimo-v2.6-pro",
				WorkingDir:      `D:\Work\beta`,
				Stream:          false,
				Status:          502,
				Success:         false,
				DurationMs:      900,
				InputTokens:     100,
				OutputTokens:    0,
				CacheReadTokens: 0,
				Error:           "upstream error",
			},
		} {
			if err := st.Record(ev); err != nil {
				t.Fatalf("Record: %v", err)
			}
		}
	}

	cfg := config.Default()
	app := &GatewayApp{
		configDir:    dir,
		store:        store,
		client:       cc.NewClient(cfg.CommandCodeVersion),
		catalog:      catalog,
		statsStore:   st,
		cfg:          cfg,
		quotas:       make(map[string]cc.QuotaInfo),
		quotaLoading: make(map[string]bool),
		tab:          1, // 数据统计页
		portInput:    "11459",
		hostInput:    "127.0.0.1",
	}
	app.srv = proxy.NewServer(store, app.client, catalog, cfg, nil)
	app.srv.SetStatsStore(st)
	return app
}

func TestStatsViewEmptyAndPopulated(t *testing.T) {
	emptyApp := newTestGatewayApp(t, false)
	ttEmpty := ui.NewTester(emptyApp.view, 980, 700)
	if _, ok := ttEmpty.Find("暂无经过网关的 AI 请求统计"); !ok {
		t.Fatal("expected empty state text on stats tab")
	}

	popApp := newTestGatewayApp(t, true)
	// 从默认「概览与设置」切换到「数据统计」标签页
	popApp.tab = 0
	tt := ui.NewTester(popApp.view, 980, 700)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true, TextScale: 1})
	if err := tt.Click("数据统计"); err != nil {
		t.Fatalf("failed to switch to 数据统计 tab: %v", err)
	}
	if popApp.tab != 1 {
		t.Fatalf("expected tab=1 after clicking 数据统计, got %d", popApp.tab)
	}
	for _, want := range []string{"Token 消耗趋势", "模型用量排行", "请求健康度与延迟", "按项目统计（工作目录）", "alpha", "beta"} {
		if _, ok := tt.Find(want); !ok {
			t.Fatalf("expected %q in populated stats tab", want)
		}
	}

	// 切换时间范围到「近 7 天」
	if err := tt.Click("近 7 天"); err != nil {
		t.Fatalf("failed to click 近 7 天: %v", err)
	}
	if popApp.statsRangeIdx != int(stats.Range7Days) {
		t.Fatalf("expected statsRangeIdx=%d, got %d", stats.Range7Days, popApp.statsRangeIdx)
	}

	// 向下滚动到「按项目统计」区域并点击项目 alpha 联动筛选、切换排序
	tt.Wheel(490, 450, 0, 400)
	tt.Advance(time.Second)
	if err := tt.Click("按请求数"); err != nil {
		t.Fatalf("failed to click 按请求数: %v", err)
	}
	if popApp.statsProjectSort != int(stats.SortByRequests) {
		t.Fatalf("expected statsProjectSort=%d, got %d", stats.SortByRequests, popApp.statsProjectSort)
	}
	if err := tt.Click("alpha"); err != nil {
		t.Fatalf("failed to click project alpha: %v", err)
	}
	if popApp.statsProjectDir != `D:\Work\alpha` {
		t.Fatalf("expected statsProjectDir='D:\\Work\\alpha', got %q", popApp.statsProjectDir)
	}

	// 两步确认清空统计：先点「清空统计」再点「取消」，最后再确认清空
	if err := tt.Click("清空统计"); err != nil {
		t.Fatalf("failed to click 清空统计: %v", err)
	}
	if !popApp.statsConfirmClear {
		t.Fatal("expected statsConfirmClear=true after first click")
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("failed to click 取消: %v", err)
	}
	if popApp.statsConfirmClear {
		t.Fatal("expected statsConfirmClear=false after cancel")
	}
	if err := tt.Click("清空统计"); err != nil {
		t.Fatalf("failed to re-click 清空统计: %v", err)
	}
	if err := tt.Click("确认清空"); err != nil {
		t.Fatalf("failed to click 确认清空: %v", err)
	}
	if _, ok := tt.Find("暂无经过网关的 AI 请求统计"); !ok {
		t.Fatal("expected empty state after confirming clear")
	}
}

func TestModelsViewDisplayAndCopyID(t *testing.T) {
	app := newTestGatewayApp(t, false)
	app.tab = 2 // 模型配置页
	var copied string
	app.clipboardWriter = func(s string) { copied = s }

	tt := ui.NewTester(app.view, 980, 700)
	nameRect, ok := tt.Find("DeepSeek V4.1 Flash 1017")
	if !ok {
		t.Fatal("expected model name DeepSeek V4.1 Flash 1017 in models tab")
	}
	idRect, ok := tt.Find("deepseek/deepseek-v4.1-flash")
	if !ok {
		t.Fatal("expected model id deepseek/deepseek-v4.1-flash in models tab")
	}
	if idRect.Y <= nameRect.Y {
		t.Fatalf("expected model ID below model name: name.Y=%v id.Y=%v", nameRect.Y, idRect.Y)
	}

	copyRect, ok := tt.Find("复制 ID")
	if !ok {
		t.Fatal("expected 复制 ID button")
	}
	if copyRect.X <= idRect.X {
		t.Fatalf("expected 复制 ID button to the right of model ID: id.X=%v copy.X=%v", idRect.X, copyRect.X)
	}
	if err := tt.Click("复制 ID"); err != nil {
		t.Fatalf("failed to click 复制 ID: %v", err)
	}
	if copied != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("expected copied ID deepseek/deepseek-v4.1-flash, got %q", copied)
	}
	if _, ok := tt.Find("已复制模型 ID: deepseek/deepseek-v4.1-flash"); !ok {
		t.Fatal("expected notice after copying model ID")
	}
	if _, ok := tt.Find("+ 手动添加模型"); ok {
		t.Fatal("manual add model button should be removed")
	}
	if _, ok := tt.Find("全部放行"); ok {
		t.Fatal("全部放行 button should be removed")
	}
	if _, ok := tt.Find("仅放行核心三款"); ok {
		t.Fatal("仅放行核心三款 button should be removed")
	}
	if _, ok := tt.Find("核心内置"); ok {
		t.Fatal("source badge 核心内置 should be removed")
	}
	if _, ok := tt.Find("官网 Go"); ok {
		t.Fatal("source badge 官网 Go should be removed")
	}
	// 验证放行开关位于信息区右侧，且不再有单行删除按钮
	allowRect, ok := tt.Find("已放行")
	if !ok {
		t.Fatal("expected allow switch text 已放行")
	}
	if _, ok := tt.Find("删除"); ok {
		t.Fatal("per-row 删除 button should be removed")
	}
	if allowRect.X <= idRect.X {
		t.Fatalf("expected allow switch on right side of model info: id.X=%v allow.X=%v", idRect.X, allowRect.X)
	}

	// 验证合并的「全选 / 取消全选」与智能「批量禁用 / 批量放行」（执行后清空勾选）
	if err := tt.Click("全选"); err != nil {
		t.Fatalf("click 全选: %v", err)
	}
	if _, ok := tt.Find("取消全选"); !ok {
		t.Fatal("expected toggle button changed to 取消全选")
	}
	if err := tt.Click("批量禁用 (3)"); err != nil {
		t.Fatalf("click 批量禁用 (3): %v", err)
	}
	if enabled, _ := app.catalog.AllowedCount(); enabled != 0 {
		t.Fatalf("expected 0 enabled after batch disable, got %d", enabled)
	}
	if len(app.modelSelected) != 0 {
		t.Fatalf("expected selection cleared after batch disable, got %d", len(app.modelSelected))
	}

	if err := tt.Click("全选"); err != nil {
		t.Fatalf("click 全选 again: %v", err)
	}
	if err := tt.Click("批量放行 (3)"); err != nil {
		t.Fatalf("click 批量放行 (3): %v", err)
	}
	if enabled, _ := app.catalog.AllowedCount(); enabled != 3 {
		t.Fatalf("expected 3 enabled after batch allow, got %d", enabled)
	}

	// 验证批量删除流程：全选 -> 批量删除 (3)
	if err := tt.Click("全选"); err != nil {
		t.Fatalf("click 全选 for delete: %v", err)
	}
	if err := tt.Click("批量删除 (3)"); err != nil {
		t.Fatalf("click 批量删除 (3): %v", err)
	}
	if _, total := app.catalog.AllowedCount(); total != 0 {
		t.Fatalf("expected 0 models remaining after batch delete, got %d", total)
	}
}

func TestModelPickerModalEmptyRefreshAndMultiSelectAdd(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/provider/v1/models" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"catalogVersion": "v-test",
			"data": []map[string]any{
				{
					"id":          "deepseek/deepseek-v4.1-flash",
					"name":        "DeepSeek V4.1 Flash (latest)",
					"minimumPlan": "individual-go",
				},
				{
					"id":          "Qwen/Qwen3.8-Flash",
					"name":        "Qwen 3.8 Flash",
					"minimumPlan": "individual-go",
				},
				{
					"id":          "xai/grok-4.5",
					"name":        "Grok 4.5",
					"minimumPlan": "individual-go",
				},
			},
		})
	}))
	defer ts.Close()

	dir := t.TempDir()
	store := accounts.NewStoreWithKey(dir, accounts.DeriveKey("test-key"))
	catalog, err := models.NewManager(dir, ts.Client(), ts.URL)
	if err != nil {
		t.Fatalf("models.NewManager: %v", err)
	}
	cfg := config.Default()
	app := &GatewayApp{
		configDir:    dir,
		store:        store,
		client:       cc.NewClient(cfg.CommandCodeVersion),
		catalog:      catalog,
		cfg:          cfg,
		quotas:       make(map[string]cc.QuotaInfo),
		quotaLoading: make(map[string]bool),
		tab:          2,
	}
	app.srv = proxy.NewServer(store, app.client, catalog, cfg, nil)

	tt := ui.NewTester(app.view, 980, 700)
	// 1. 点击「拉取模型列表」打开浮窗，无缓存时显示「暂无模型」
	if err := tt.Click("拉取模型列表"); err != nil {
		t.Fatalf("click 拉取模型列表: %v", err)
	}
	if !app.showModelPicker {
		t.Fatal("expected picker modal open")
	}
	if _, ok := tt.Find("添加放行模型"); !ok {
		t.Fatal("expected modal title 添加放行模型")
	}
	if _, ok := tt.Find("暂无模型"); !ok {
		t.Fatal("expected 暂无模型 when cache is empty")
	}

	// 2. 在浮窗内点击「从官网更新缓存」，等待异步拉取写入 models_cache.json
	if err := tt.Click("从官网更新缓存"); err != nil {
		t.Fatalf("click 从官网更新缓存: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		app.mu.RLock()
		busy := app.modelCacheRefreshing
		cachedLen := len(app.pickerCache.Models)
		app.mu.RUnlock()
		if !busy && cachedLen == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, ok := tt.Find("Qwen 3.8 Flash"); !ok {
		t.Fatal("expected cached model Qwen 3.8 Flash visible in modal")
	}
	if _, ok := tt.Find("已添加"); !ok {
		t.Fatal("expected existing core model marked as 已添加")
	}
	if _, ok := tt.Find("添加后默认不放行"); ok {
		t.Fatal("default disabled hint should be removed from modal")
	}

	// 3. 点击合并按钮「全选未添加」-> 变「取消全选」-> 再全选后确认添加
	if err := tt.Click("全选未添加"); err != nil {
		t.Fatalf("click 全选未添加: %v", err)
	}
	if _, ok := tt.Find("取消全选"); !ok {
		t.Fatal("expected picker toggle changed to 取消全选")
	}
	if err := tt.Click("取消全选"); err != nil {
		t.Fatalf("click 取消全选 in picker: %v", err)
	}
	if err := tt.Click("全选未添加"); err != nil {
		t.Fatalf("re-click 全选未添加: %v", err)
	}
	if err := tt.Click("确认添加 (2)"); err != nil {
		t.Fatalf("click 确认添加 (2): %v", err)
	}
	if app.showModelPicker {
		t.Fatal("expected picker modal closed after confirm")
	}
	enabledCnt, totalCnt := catalog.AllowedCount()
	if totalCnt != 5 || enabledCnt != 3 {
		t.Fatalf("expected 5 total and 3 enabled (new models disabled by default), got total=%d enabled=%d", totalCnt, enabledCnt)
	}
}
