package app

import (
	"context"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"cmdc-proxy/internal/accounts"
	"cmdc-proxy/internal/cc"
	"cmdc-proxy/internal/config"
	"cmdc-proxy/internal/logging"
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
	ls, err := logging.NewStore("")
	if err != nil {
		t.Fatalf("logging.NewStore: %v", err)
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
		logStore:     ls,
		cfg:          cfg,
		quotas:       make(map[string]cc.QuotaInfo),
		quotaLoading: make(map[string]bool),
		tab:          1, // 数据统计页
		portInput:    "11459",
		hostInput:    "127.0.0.1",
	}
	app.srv = proxy.NewServer(store, app.client, catalog, cfg, nil)
	app.srv.SetStatsStore(st)
	app.srv.SetLogStore(ls)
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
	for _, want := range []string{
		"Token 使用拆解",
		"上下文命中率",
		"单次平均体量",
		"输入 / 输出比",
		"Token 趋势与缓存效率",
		"模型 Token 拆解",
		"新输入 700 · 缓存读取 800 · 输出 400 · 缓存命中率 53.3%",
		"按项目拆解（工作目录）",
		"高消耗请求 Top 10",
		"服务健康摘要",
		"alpha",
		"beta",
	} {
		if _, ok := tt.Find(want); !ok {
			t.Fatalf("expected %q in populated stats tab", want)
		}
	}

	// 追加一条含思考输出的记录，验证细粒度拆解可见
	if err := popApp.statsStore.Record(stats.Event{
		Timestamp:       time.Now().Add(-5 * time.Minute),
		Model:           "xiaomi/mimo-v2.6-pro",
		WorkingDir:      `D:\Work\beta`,
		Stream:          true,
		Status:          200,
		Success:         true,
		DurationMs:      650,
		InputTokens:     900,
		CacheReadTokens: 300,
		OutputTokens:    400,
		ReasoningTokens: 250,
		ToolCalls:       2,
	}); err != nil {
		t.Fatalf("Record extended token event: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("思考"); !ok {
		t.Fatal("expected 思考 after recording reasoning tokens")
	}

	// 切换趋势视图到「缓存命中率」
	if err := tt.Click("缓存命中率"); err != nil {
		t.Fatalf("failed to click 缓存命中率: %v", err)
	}
	if popApp.statsTrendModeIdx != 1 {
		t.Fatalf("expected statsTrendModeIdx=1, got %d", popApp.statsTrendModeIdx)
	}
	if _, ok := tt.Find("缓存命中率 (%)"); !ok {
		t.Fatal("expected 缓存命中率 (%) legend after toggling trend mode")
	}

	// 切换时间范围到「近 7 天」
	if err := tt.Click("近 7 天"); err != nil {
		t.Fatalf("failed to click 近 7 天: %v", err)
	}
	if popApp.statsRangeIdx != int(stats.Range7Days) {
		t.Fatalf("expected statsRangeIdx=%d, got %d", stats.Range7Days, popApp.statsRangeIdx)
	}

	// 最窄窗口宽度（740x540）下验证主要控件与段落均在边界内且单行不挤压断行
	tt.SetSize(740, 540)
	for _, label := range []string{"清空统计", "Token 使用拆解", "上下文命中率", "单次平均体量", "输入 / 输出比", "模型 Token 拆解", "相对最高项差额", "高消耗请求 Top 10", "总上下文"} {
		rect, ok := tt.Find(label)
		if !ok {
			t.Fatalf("expected %q at narrow width 740", label)
		}
		if rect.X < 0 || rect.X+rect.W > 740 {
			t.Fatalf("expected %q (%+v) within 740px width", label, rect)
		}
		if rect.H > 26 {
			t.Fatalf("expected single-line %q at narrow width, got H=%v", label, rect.H)
		}
	}

	tt.SetSize(980, 700)

	// 向下滚动到项目拆解与 Top 10 区域并测试交互（按请求数、项目联动、总上下文排序）
	tt.Wheel(490, 450, 0, 700)
	tt.Advance(time.Second)
	if err := tt.Click("按请求数"); err != nil {
		t.Fatalf("failed to click 按请求数: %v", err)
	}
	if popApp.statsProjectSort != int(stats.SortByRequests) {
		t.Fatalf("expected statsProjectSort=%d, got %d", stats.SortByRequests, popApp.statsProjectSort)
	}
	if err := tt.Click("总上下文"); err != nil {
		t.Fatalf("failed to click 总上下文: %v", err)
	}
	if popApp.statsTopSortIdx != int(stats.TopSortTotalContext) {
		t.Fatalf("expected statsTopSortIdx=%d, got %d", stats.TopSortTotalContext, popApp.statsTopSortIdx)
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

func TestOverviewDashboardCacheHeatmapAndRangeToggle(t *testing.T) {
	app := newTestGatewayApp(t, true)
	app.tab = 0 // 首页：概览与设置

	// 追加一条 3 天前的持久化记录（仅在 7 天窗口可见，24h 窗口不可见）
	if err := app.statsStore.Record(stats.Event{
		Timestamp:       time.Now().AddDate(0, 0, -3),
		Model:           "deepseek/deepseek-v4.1-flash",
		WorkingDir:      `D:\Work\alpha`,
		Success:         true,
		DurationMs:      300,
		InputTokens:     5000,
		OutputTokens:    500,
		CacheReadTokens: 3000,
	}); err != nil {
		t.Fatalf("Record 3d ago event: %v", err)
	}

	tt := ui.NewTester(app.view, 980, 700)
	// 默认 24 小时视图：净消耗（(1500-800)+400 + 100 = 1.20K）与统计页口径统一；缓存命中率 800 / 1600 = 50.0%
	for _, want := range []string{"缓存读取", "30 天热力图", "Token 消耗折线图", "24h 消耗: 1.20K Tokens", "命中率约 50.0%"} {
		if _, ok := tt.Find(want); !ok {
			t.Fatalf("expected %q on overview tab (24h)", want)
		}
	}

	// 切换至 7 天视图：顶部卡片与折线图同步联动变化（净消耗 1200 + (5000-3000+500) = 3.70K；命中率 3800 / 6600 = 57.6%）
	if err := tt.Click("7天"); err != nil {
		t.Fatalf("click 7天: %v", err)
	}
	if app.overviewRangeIdx != int(stats.Overview7Days) {
		t.Fatalf("expected overviewRangeIdx=%d, got %d", stats.Overview7Days, app.overviewRangeIdx)
	}
	for _, want := range []string{"7d 消耗: 3.70K Tokens", "命中率约 57.6%", "总量 3.70K"} {
		if _, ok := tt.Find(want); !ok {
			t.Fatalf("expected %q on overview tab (7d)", want)
		}
	}

	// 模拟重启：从同一 configDir 重建 stats.Store，首页仍能读取历史数据
	reloadedStore, err := stats.NewStore(app.configDir)
	if err != nil {
		t.Fatalf("reload stats.Store: %v", err)
	}
	app2 := &GatewayApp{
		configDir:    app.configDir,
		store:        app.store,
		client:       app.client,
		catalog:      app.catalog,
		statsStore:   reloadedStore,
		cfg:          app.cfg,
		quotas:       make(map[string]cc.QuotaInfo),
		quotaLoading: make(map[string]bool),
		tab:          0,
		portInput:    "11459",
		hostInput:    "127.0.0.1",
	}
	app2.srv = proxy.NewServer(app.store, app.client, app.catalog, app.cfg, nil)
	tt2 := ui.NewTester(app2.view, 980, 700)
	if _, ok := tt2.Find("总量 3.70K"); !ok {
		t.Fatal("expected persisted 30-day heatmap total preserved after restart")
	}

	// 验证左右卡片顶部/底部对齐等高（接入端点与网关参数同行拉伸）
	paramsTitle, ok1 := tt.Find("网关参数")
	endpointTitle, ok2 := tt.Find("接入端点（API Key 填入任意文本）")
	if !ok1 || !ok2 {
		t.Fatal("expected both 网关参数 and 接入端点 titles")
	}
	if paramsTitle.Y != endpointTitle.Y {
		t.Fatalf("expected aligned top Y for 网关参数 (%v) and 接入端点 (%v)", paramsTitle.Y, endpointTitle.Y)
	}

	// 缩窄至窗口最小宽度（740x540）："保存并应用"按钮应自动换行且不溢出进入右侧"接入端点"卡片
	tt.SetSize(740, 540)
	narrowParams, ok1 := tt.Find("网关参数")
	narrowEndpoint, ok2 := tt.Find("接入端点（API Key 填入任意文本）")
	saveBtn, ok3 := tt.Find("保存并应用")
	addrLabel, ok4 := tt.Find("地址")
	autoStartLabel, ok5 := tt.Find("启动时自动开启代理")
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		t.Fatal("expected gateway param controls in narrow window")
	}
	if narrowParams.Y != narrowEndpoint.Y {
		t.Fatalf("expected aligned top Y at narrow width: params=%v endpoint=%v", narrowParams.Y, narrowEndpoint.Y)
	}
	// narrowEndpoint.X = 右侧卡片左边界 + 12px padding，故左侧卡片右内边界至多到 narrowEndpoint.X - 22
	if saveBtn.X < narrowParams.X || saveBtn.X+saveBtn.W > narrowEndpoint.X-20 {
		t.Fatalf("expected 保存并应用 (%+v) strictly inside 网关参数 card left of 接入端点 (%+v)", saveBtn, narrowEndpoint)
	}
	if addrLabel.H > 22 || autoStartLabel.H > 22 {
		t.Fatalf("expected single-line labels at narrow width, got addrH=%v autoStartH=%v", addrLabel.H, autoStartLabel.H)
	}
}

func TestModelBreakdownBarFollowsTotalProcessedOrder(t *testing.T) {
	theme := ui.Theme{}
	// 模型 0：总吞吐最高（2980，含大量缓存读取）；模型 1：净消耗更高但总吞吐较低（930）
	list := []stats.ModelStat{
		{
			Model:                "gpt-6-luna",
			InputTokens:          150,
			CacheReadTokens:      2800,
			TextOutputTokens:     30,
			TotalTokens:          180,
			TotalContextTokens:   2950,
			TotalProcessedTokens: 2980,
		},
		{
			Model:                "meta/muse-ember",
			InputTokens:          440,
			CacheReadTokens:      460,
			TextOutputTokens:     30,
			TotalTokens:          470,
			TotalContextTokens:   900,
			TotalProcessedTokens: 930,
		},
	}

	maxVol := modelBreakdownMaxVol(list)
	if maxVol != 2980 {
		t.Fatalf("expected maxVol=2980 (total processed tokens), got %d", maxVol)
	}
	r0, seg0 := modelBreakdownBarSpec(&theme, list[0], maxVol)
	r1, _ := modelBreakdownBarSpec(&theme, list[1], maxVol)
	if r0 != 1.0 || r1 <= 0 || r1 >= r0 {
		t.Fatalf("expected descending bar ratios matching total processed order: r0=%v r1=%v", r0, r1)
	}
	var hasCacheRead bool
	for _, seg := range seg0 {
		if seg.label == "缓存读取" {
			hasCacheRead = true
		}
	}
	if !hasCacheRead {
		t.Fatalf("expected model bar to include 缓存读取 segment, got %+v", seg0)
	}
}

func TestHeaderAlignmentAccountBadgeStatusBarAndTabScopedNotices(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	app := newTestGatewayApp(t, false)
	app.tab = tabModels
	app.cfg.Port = port
	app.srv = proxy.NewServer(app.store, app.client, app.catalog, app.cfg, nil)
	app.clipboardWriter = func(string) {}
	defer func() { _ = app.srv.Stop(context.Background()) }()

	tt := ui.NewTester(app.view, 980, 700)

	// 1. 标题「Parcel」与「复制地址」「启动代理」按钮水平中心对齐，未登录展示橙色账号徽章，状态栏为「已停止」
	titleR, okT := tt.Find("Parcel")
	copyR, okC := tt.Find("复制地址")
	startR, okS := tt.Find("启动代理")
	if !okT || !okC || !okS {
		t.Fatalf("expected header controls visible: title=%v copy=%v start=%v", okT, okC, okS)
	}
	titleMid := titleR.Y + titleR.H/2
	if math.Abs(float64(copyR.Y+copyR.H/2-titleMid)) > 4 || math.Abs(float64(startR.Y+startR.H/2-titleMid)) > 4 {
		t.Fatalf("expected header buttons vertically aligned with title: title=%+v copy=%+v start=%+v", titleR, copyR, startR)
	}
	if _, ok := tt.Find("未登录 · 请前往账号页"); !ok {
		t.Fatal("expected unauthenticated account badge")
	}
	if _, ok := tt.Find("已停止"); !ok {
		t.Fatal("expected 已停止 status badge")
	}

	// 2. 启动代理（无账号）->「运行中 · 未登录账号」，不生成旧「持续监听」notice
	if err := tt.Click("启动代理"); err != nil {
		t.Fatalf("click 启动代理: %v", err)
	}
	if _, ok := tt.Find("运行中 · 未登录账号"); !ok {
		t.Fatal("expected 运行中 · 未登录账号 status badge")
	}
	if _, ok := tt.Find("代理已在 " + app.baseURL() + " 持续监听"); ok {
		t.Fatal("legacy persistent-listening notice should be removed")
	}

	// 3. 添加并启用账号 -> 账号胶囊切换为「Tester」，状态栏切换为「运行中」
	if err := app.store.Upsert(accounts.Account{
		UserID:   "u-test",
		UserName: "Tester",
		APIKey:   "sk-test",
	}, true); err != nil {
		t.Fatalf("Upsert account: %v", err)
	}
	tt.Frame()
	curAccLabelR, okCurLbl := tt.Find("当前账号")
	hdrBadgeTextR, ok := tt.Find("Tester")
	if !okCurLbl || !ok {
		t.Fatalf("expected active account label and badge Tester: lbl=%v badge=%v", okCurLbl, ok)
	}
	if math.Abs(float64((curAccLabelR.Y+curAccLabelR.H/2)-(hdrBadgeTextR.Y+hdrBadgeTextR.H/2))) > 2 {
		t.Fatalf("expected 当前账号 and Tester badge vertically centered: lbl=%+v badge=%+v", curAccLabelR, hdrBadgeTextR)
	}
	if _, ok := tt.Find("运行中"); !ok {
		t.Fatal("expected 运行中 status badge after login")
	}

	// 4. 异常状态展示「监听异常」
	app.setProxyErr("启动代理失败: 端口被占用")
	tt.Frame()
	if _, ok := tt.Find("监听异常"); !ok {
		t.Fatal("expected 监听异常 badge when proxyErr set")
	}
	app.setProxyErr("")
	tt.Frame()

	// 5. 页面级 notice 隔离与切页即清：模型页复制 ID -> 仅模型页可见 -> 切到概览页即清空 -> 切回模型页不再出现
	if err := tt.Click("复制 ID"); err != nil {
		t.Fatalf("click 复制 ID: %v", err)
	}
	if _, ok := tt.Find("已复制模型 ID: deepseek/deepseek-v4.1-flash"); !ok {
		t.Fatal("expected model copy notice on 模型配置 tab")
	}
	// 跨页后台提示（账号页）不得串台到模型页
	app.setTabNotice(tabAccounts, "已添加并启用账号: Hidden", false)
	tt.Frame()
	if _, ok := tt.Find("已添加并启用账号: Hidden"); ok {
		t.Fatal("accounts tab notice must not render on models tab")
	}
	// 切到概览页再切回模型页，原模型页提示应已清空
	if err := tt.Click("概览与设置"); err != nil {
		t.Fatalf("switch to 概览与设置: %v", err)
	}
	if _, ok := tt.Find("已复制模型 ID: deepseek/deepseek-v4.1-flash"); ok {
		t.Fatal("models notice should not leak into overview tab")
	}
	if err := tt.Click("模型配置"); err != nil {
		t.Fatalf("switch back to 模型配置: %v", err)
	}
	if _, ok := tt.Find("已复制模型 ID: deepseek/deepseek-v4.1-flash"); ok {
		t.Fatal("old models notice should be cleared after switching tabs")
	}

	// 6. 顶部「复制地址」按钮在当前页面显示提示，切走同样清空
	if err := tt.Click("复制地址"); err != nil {
		t.Fatalf("click 复制地址: %v", err)
	}
	copyNotice := "已复制接口地址: " + app.baseURL()
	if _, ok := tt.Find(copyNotice); !ok {
		t.Fatalf("expected %q on current tab", copyNotice)
	}
	if err := tt.Click("运行日志"); err != nil {
		t.Fatalf("switch to 运行日志: %v", err)
	}
	if _, ok := tt.Find(copyNotice); ok {
		t.Fatal("copy address notice should clear on tab switch")
	}

	// 7. 滚动容器右移出卡片外侧留白，工具栏右侧按钮与顶部「停止代理」右边界对齐
	stopR, okStop := tt.Find("停止代理")
	clearLogR, okLog := tt.Find("清空全部")
	if !okStop || !okLog {
		t.Fatalf("expected 停止代理 and 清空全部 buttons: stop=%v log=%v", okStop, okLog)
	}
	if math.Abs(float64((stopR.X+stopR.W)-(clearLogR.X+clearLogR.W))) > 2 {
		t.Fatalf("expected 清空全部 right edge aligned with 停止代理: stop=%+v log=%+v", stopR, clearLogR)
	}
	if err := tt.Click("数据统计"); err != nil {
		t.Fatalf("switch to 数据统计: %v", err)
	}
	clearStatsR, okStats := tt.Find("清空统计")
	if !okStats {
		t.Fatal("expected 清空统计 button")
	}
	if math.Abs(float64((stopR.X+stopR.W)-(clearStatsR.X+clearStatsR.W))) > 2 {
		t.Fatalf("expected 清空统计 right edge aligned with 停止代理: stop=%+v stats=%+v", stopR, clearStatsR)
	}

	// 8. 账号卡片采用方案 A 两行头部与三列配额仪表板：
	//    第一行：账号大标题与右侧紧凑操作按钮垂直居中；
	//    第二行：邮箱、订阅徽章与「当前使用」徽章统一字号水平对齐；
	//    分割线下方：月度额度、5 小时配额、周配额三列并排显示。
	if err := tt.Click("账号与配额"); err != nil {
		t.Fatalf("switch to 账号与配额: %v", err)
	}
	if err := app.store.Upsert(accounts.Account{
		UserID:   "u-second",
		UserName: "SecondAcc",
		Email:    "second@example.com",
		APIKey:   "sk-second",
	}, false); err != nil {
		t.Fatalf("Upsert second account: %v", err)
	}
	app.mu.Lock()
	app.quotas["u-test"] = cc.QuotaInfo{
		Plan:            "Go-v1 订阅",
		HasMonthly:      true,
		MonthlyCredits:  6.39,
		MonthlyCap:      10,
		MonthlyResetAt:  time.Now().Add(12*24*time.Hour + 5*time.Hour + 30*time.Minute).UnixMilli(),
		MonthlyRatio:    0.639,
		HasFiveHour:     true,
		FiveHourCap:     3.0,
		FiveHourUsed:    0.0,
		FiveHourResetAt: time.Now().Add(2*time.Hour + 30*time.Second).UnixMilli(),
		FiveHourRatio:   0.99,
		HasWeekly:       true,
		WeeklyCap:       6.0,
		WeeklyUsed:      1.4,
		WeeklyRatio:     0.77,
		WeeklyResetAt:   time.Now().Add(4*24*time.Hour + 23*time.Hour + 30*time.Minute).UnixMilli(),
	}
	app.mu.Unlock()
	tt.Frame()

	secNameR, okName := tt.Find("SecondAcc")
	secEmailR, okMail := tt.Find("second@example.com")
	useBtnR, okUse := tt.Find("设为当前")
	if !okName || !okMail || !okUse {
		t.Fatalf("expected account card elements visible: name=%v mail=%v use=%v", okName, okMail, okUse)
	}
	if useBtnR.H > 25 {
		t.Fatalf("expected compact action button height <= 25, got %v", useBtnR.H)
	}
	useMid := useBtnR.Y + useBtnR.H/2
	if math.Abs(float64(secNameR.Y+secNameR.H/2-useMid)) > 4 {
		t.Fatalf("expected account title vertically centered with compact button: name=%+v btn=%+v", secNameR, useBtnR)
	}
	if secEmailR.Y <= secNameR.Y+secNameR.H {
		t.Fatalf("expected email on second row below title: name=%+v mail=%+v", secNameR, secEmailR)
	}

	planBadgeR, okPlan := tt.Find("Go-v1 订阅")
	activeBadgeR, okActBadge := tt.Find("当前使用")
	refreshBtnR, okRefresh := tt.Find("刷新配额")
	if !okPlan || !okActBadge || !okRefresh {
		t.Fatalf("expected plan badge, 当前使用 badge and 刷新配额 button: plan=%v badge=%v btn=%v", okPlan, okActBadge, okRefresh)
	}
	if activeBadgeR.Y <= refreshBtnR.Y+refreshBtnR.H {
		t.Fatalf("expected 当前使用 badge on second header row below action buttons: badge=%+v btn=%+v", activeBadgeR, refreshBtnR)
	}
	if math.Abs(float64((planBadgeR.Y+planBadgeR.H/2)-(activeBadgeR.Y+activeBadgeR.H/2))) > 2 {
		t.Fatalf("expected plan and active badges vertically aligned on second row: plan=%+v active=%+v", planBadgeR, activeBadgeR)
	}

	monthlyR, okM := tt.Find("月配额")
	fiveR, okH := tt.Find("5 小时配额")
	weeklyR, okW := tt.Find("周配额")
	if !okM || !okH || !okW {
		t.Fatalf("expected 3 quota columns visible: m=%v h=%v w=%v", okM, okH, okW)
	}
	if math.Abs(float64(monthlyR.Y-fiveR.Y)) > 2 || math.Abs(float64(fiveR.Y-weeklyR.Y)) > 2 {
		t.Fatalf("expected 3 quota columns aligned horizontally: m=%+v h=%+v w=%+v", monthlyR, fiveR, weeklyR)
	}
	if !(monthlyR.X < fiveR.X && fiveR.X < weeklyR.X) {
		t.Fatalf("expected 3 quota columns ordered left-to-right: m=%+v h=%+v w=%+v", monthlyR, fiveR, weeklyR)
	}

	// 验证三列顶部右侧统一展示百分比，底部左侧展示金额余量、右侧展示重置倒计时。
	mPctR, okMPct := tt.Find("64%")
	mAmtR, okMAmt := tt.Find("$6.39 / $10")
	mResetR, okMReset := tt.Find("12 天 5 小时后重置")
	hAmtR, okHAmt := tt.Find("$3 / $3")
	hResetR, okHReset := tt.Find("2h后重置")
	wAmtR, okWAmt := tt.Find("$4.6 / $6")
	wResetR, okWReset := tt.Find("4 天 23 小时后重置")
	if !okMPct || !okMAmt || !okMReset || !okHAmt || !okHReset || !okWAmt || !okWReset {
		t.Fatalf("missing unified quota texts: mPct=%v mAmt=%v mReset=%v hAmt=%v hReset=%v wAmt=%v wReset=%v",
			okMPct, okMAmt, okMReset, okHAmt, okHReset, okWAmt, okWReset)
	}
	if math.Abs(float64(monthlyR.Y-mPctR.Y)) > 2 || mPctR.X <= monthlyR.X {
		t.Fatalf("expected 64%% aligned on right of 月配额 row: label=%+v pct=%+v", monthlyR, mPctR)
	}
	if mAmtR.Y <= monthlyR.Y+monthlyR.H {
		t.Fatalf("expected monthly dollar amount below bar: label=%+v amt=%+v", monthlyR, mAmtR)
	}
	if math.Abs(float64(mAmtR.Y-mResetR.Y)) > 2 || mResetR.X <= mAmtR.X {
		t.Fatalf("expected monthly amount left and countdown right: amt=%+v reset=%+v", mAmtR, mResetR)
	}
	if math.Abs(float64(hAmtR.Y-hResetR.Y)) > 2 || hResetR.X <= hAmtR.X {
		t.Fatalf("expected 5h amount left and countdown right: amt=%+v reset=%+v", hAmtR, hResetR)
	}
	if math.Abs(float64(wAmtR.Y-wResetR.Y)) > 2 || wResetR.X <= wAmtR.X {
		t.Fatalf("expected weekly amount left and countdown right: amt=%+v reset=%+v", wAmtR, wResetR)
	}
}

func TestRefreshAllQuotasLoadsNonActiveAccountsToo(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/whoami":
			_ = json.NewEncoder(w).Encode(map[string]any{"user_id": auth})
		case "/v1/billing/credits":
			credits := 5.0
			if auth == "Bearer sk-second" {
				credits = 1.25
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"credits": map[string]any{
					"planId":         "individual-go-v1",
					"monthlyCredits": credits,
				},
			})
		case "/v1/billing/subscriptions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"planId": "individual-go-v1", "status": "active"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	app := newTestGatewayApp(t, false)
	app.client.BaseURL = ts.URL
	if err := app.store.Upsert(accounts.Account{
		UserID:   "u-active",
		UserName: "ActiveAcc",
		Email:    "active@example.com",
		APIKey:   "sk-active",
	}, true); err != nil {
		t.Fatalf("Upsert active account: %v", err)
	}
	if err := app.store.Upsert(accounts.Account{
		UserID:   "u-second",
		UserName: "SecondAcc",
		Email:    "second@example.com",
		APIKey:   "sk-second",
	}, false); err != nil {
		t.Fatalf("Upsert second account: %v", err)
	}

	app.refreshAllQuotas()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		app.mu.RLock()
		q1, ok1 := app.quotas["u-active"]
		q2, ok2 := app.quotas["u-second"]
		loadingCount := len(app.quotaLoading)
		app.mu.RUnlock()
		if ok1 && ok2 && loadingCount == 0 {
			if q1.MonthlyCredits != 5.0 || q2.MonthlyCredits != 1.25 {
				t.Fatalf("unexpected quotas loaded: active=%+v second=%+v", q1, q2)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for refreshAllQuotas to populate both active and inactive accounts")
}

func TestQuotaSilentRefreshPreservesBarsAndShowsTimestampAndErrors(t *testing.T) {
	app := newTestGatewayApp(t, false)
	app.tab = tabAccounts
	if err := app.store.Upsert(accounts.Account{
		UserID:   "u-test",
		UserName: "TestUser",
		Email:    "test@example.com",
		APIKey:   "sk-test",
	}, true); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	now := time.Date(2026, 11, 29, 11, 10, 5, 0, time.Local)
	app.nowFn = func() time.Time { return now }
	app.quotas["u-test"] = cc.QuotaInfo{
		Plan:           "Go-v1 订阅",
		HasMonthly:     true,
		MonthlyCredits: 6.39,
		MonthlyCap:     10,
		MonthlyRatio:   0.639,
		MonthlyResetAt: now.Add(12*time.Hour + 5*time.Minute).UnixMilli(),
		HasFiveHour:    true,
		FiveHourUsed:   0,
		FiveHourCap:    3,
		FiveHourRatio:  1,
		HasWeekly:      true,
		WeeklyUsed:     1.4,
		WeeklyCap:      6,
		WeeklyRatio:    4.6 / 6,
		UpdatedAt:      now,
	}

	// 1. 静态展示：第 2 行右侧展示「更新于 11:10:05」且位于套餐徽章右侧。
	tt := ui.NewTester(app.view, 980, 700)
	planR, okPlan := tt.Find("Go-v1 订阅")
	updR, okUpd := tt.Find("更新于 11:10:05")
	if !okPlan || !okUpd {
		t.Fatalf("expected plan and updated timestamp: plan=%v upd=%v", okPlan, okUpd)
	}
	if updR.X <= planR.X || math.Abs(float64(updR.Y-planR.Y)) > 4 {
		t.Fatalf("expected updated timestamp on right of row 2: plan=%+v upd=%+v", planR, updR)
	}

	// 2. 已有配额期间再次后台刷新：不隐藏 3 列进度条，右上/第 2 行右侧改为提示「刷新中...」。
	app.quotaLoading["u-test"] = true
	ttLoading := ui.NewTester(app.view, 980, 700)
	if _, ok := ttLoading.Find("正在查询配额与订阅信息..."); ok {
		t.Fatalf("did not expect silent refresh to hide existing quota bars")
	}
	if _, ok := ttLoading.Find("$6.39 / $10"); !ok {
		t.Fatalf("expected existing monthly dollar amount to stay visible during silent refresh")
	}
	if _, ok := ttLoading.Find("刷新中..."); !ok {
		t.Fatalf("expected subtle loading status on row 2 during silent refresh")
	}

	// 3. 刷新失败保留旧值并在第 2 行右侧提示「更新于 11:10:05 · 刷新失败」。
	app.quotaLoading["u-test"] = false
	app.quotaSyncErr = map[string]string{"u-test": "timeout"}
	ttErr := ui.NewTester(app.view, 980, 700)
	if _, ok := ttErr.Find("$6.39 / $10"); !ok {
		t.Fatalf("expected existing quota bars to stay visible on transient refresh error")
	}
	if _, ok := ttErr.Find("更新于 11:10:05 · 刷新失败"); !ok {
		t.Fatalf("expected preserved timestamp with failure hint")
	}
}

func TestQuotaRefreshThrottlingForcedOn429AndBatchLogging(t *testing.T) {
	var creditsActive float64 = 5.0
	var creditsSecond float64 = 2.0
	var fiveHourResetOffset atomic.Int64
	var failNext atomic.Bool
	var hitCount atomic.Int32
	var mu sync.Mutex

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/billing/credits" {
			hitCount.Add(1)
		}
		if failNext.Load() {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream down"))
			return
		}
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/whoami":
			_ = json.NewEncoder(w).Encode(map[string]any{"user_id": auth})
		case "/v1/billing/credits":
			mu.Lock()
			c := creditsActive
			if auth == "Bearer sk-second" {
				c = creditsSecond
			}
			mu.Unlock()
			fiveHour := map[string]any{"used": 0.0, "cap": 3.0, "exceeded": false}
			if rst := fiveHourResetOffset.Load(); rst > 0 {
				fiveHour["resetAt"] = rst
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"credits": map[string]any{
					"planId":         "individual-go-v1",
					"monthlyCredits": c,
				},
				"windowLimits": map[string]any{
					"fiveHour": fiveHour,
				},
			})
		case "/v1/billing/subscriptions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"planId": "individual-go-v1", "status": "active"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	var fakeNowMu sync.Mutex
	fakeNow := time.Date(2026, 11, 29, 11, 0, 0, 0, time.Local)
	nowFn := func() time.Time {
		fakeNowMu.Lock()
		defer fakeNowMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		fakeNowMu.Lock()
		fakeNow = fakeNow.Add(d)
		fakeNowMu.Unlock()
	}

	app := newTestGatewayApp(t, false)
	app.client.BaseURL = ts.URL
	app.nowFn = nowFn
	app.quotaSyncInterval = 5 * time.Minute
	_ = app.store.Upsert(accounts.Account{UserID: "u-active", UserName: "ActiveAcc", APIKey: "sk-active"}, true)
	_ = app.store.Upsert(accounts.Account{UserID: "u-second", UserName: "SecondAcc", APIKey: "sk-second"}, false)

	waitQuotaHits := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			app.mu.RLock()
			loading := len(app.quotaLoading)
			app.mu.RUnlock()
			if loading == 0 && hitCount.Load() >= want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for hitCount >= %d (got %d)", want, hitCount.Load())
	}

	// 1. 首次启动全量刷新（共 2 个账号 = 2 次 credits 请求），从无到有变化应记录 1 条系统批摘要日志。
	fiveHourResetOffset.Store(nowFn().Add(2 * time.Minute).UnixMilli())
	app.maybeRefreshAllQuotas("启动", true)
	waitQuotaHits(2)
	time.Sleep(40 * time.Millisecond)

	entries, _ := app.logStore.Snapshot()
	if len(entries) != 1 || entries[0].Kind != logging.KindSystem || entries[0].Action != "account.quota_sync" {
		t.Fatalf("expected 1 startup quota sync summary log, got %+v", entries)
	}

	// 2. 冷却期内（+1m < 5m），普通 200 对话完成触发不应发请求。
	advance(1 * time.Minute)
	app.onProxyChatComplete(http.StatusOK)
	time.Sleep(80 * time.Millisecond)
	if got := hitCount.Load(); got != 2 {
		t.Fatalf("expected 200 within 5m cooldown not to hit upstream, hitCount=%d", got)
	}

	// 3. 冷却期内窗口 ResetAt 刚过去（now = +2m2s > ResetAt），应补刷一次确认重置。
	advance(1*time.Minute + 2*time.Second)
	fiveHourResetOffset.Store(0)
	mu.Lock()
	creditsActive = 4.9
	mu.Unlock()
	app.maybeRefreshAllQuotas("切页检查", false)
	waitQuotaHits(4)

	// 4. 冷却期内遇到 429 超限，无视 5 分钟冷却立即强制全刷并记录 1 条超限日志。
	advance(10 * time.Second)
	mu.Lock()
	creditsActive = 4.5
	mu.Unlock()
	app.onProxyChatComplete(http.StatusTooManyRequests)
	waitQuotaHits(6)
	time.Sleep(40 * time.Millisecond)
	entries, _ = app.logStore.Snapshot()
	if entries[0].Action != "account.quota_sync" || !strings.Contains(entries[0].Message, "超限强制") {
		t.Fatalf("expected latest log to mention 超限强制, got %+v", entries[0])
	}
	prevLogCount := len(entries)

	// 5. 超过 5 分钟周期后，切进账号页自动刷新全账号；若余额未变化且无失败，不增加新日志。
	advance(6 * time.Minute)
	app.maybeRefreshAllQuotas("切页检查", false)
	waitQuotaHits(8)
	time.Sleep(40 * time.Millisecond)
	entries, _ = app.logStore.Snapshot()
	if len(entries) != prevLogCount {
		t.Fatalf("expected unchanged auto-refresh not to add log entries: before=%d after=%d latest=%+v", prevLogCount, len(entries), entries[0])
	}

	// 6. 手动全刷（即使冷却期内且余额未变化），必记 1 条 KindAction 日志。
	app.refreshAllQuotasManual()
	waitQuotaHits(10)
	time.Sleep(40 * time.Millisecond)
	entries, _ = app.logStore.Snapshot()
	if len(entries) != prevLogCount+1 || entries[0].Kind != logging.KindAction || entries[0].Action != "account.quota_sync" {
		t.Fatalf("expected manual refresh to record 1 action log, got len=%d latest=%+v", len(entries), entries[0])
	}

	// 7. 后台刷新遇到临时失败：保留上次有效配额值并记失败错误，且写入失败摘要日志。
	advance(6 * time.Minute)
	failNext.Store(true)
	app.maybeRefreshAllQuotas("5分钟周期", false)
	waitQuotaHits(12)
	time.Sleep(40 * time.Millisecond)
	app.mu.RLock()
	kept := app.quotas["u-active"]
	syncErr := app.quotaSyncErr["u-active"]
	app.mu.RUnlock()
	if kept.Error != "" || kept.MonthlyCredits != 4.5 {
		t.Fatalf("expected previous valid quota to be preserved on transient error, got %+v", kept)
	}
	if syncErr == "" {
		t.Fatalf("expected quotaSyncErr populated on failed refresh")
	}
}

func TestOnProxyVersionUpgradePersistsAndLogs(t *testing.T) {
	cfgDir := t.TempDir()
	logStore, err := logging.NewStore("")
	if err != nil {
		t.Fatalf("logging.NewStore: %v", err)
	}
	app := &GatewayApp{
		configDir: cfgDir,
		logStore:  logStore,
		cfg: config.Config{
			ListenHost:         config.DefaultListenHost,
			Port:               config.DefaultPort,
			CommandCodeVersion: "1.96.2",
		},
	}

	app.onProxyVersionUpgrade("1.98.0")

	loaded, err := config.Load(cfgDir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if loaded.CommandCodeVersion != "1.98.0" {
		t.Fatalf("expected persisted command_code_version=1.98.0, got %q", loaded.CommandCodeVersion)
	}
	entries, _ := logStore.Snapshot()
	if len(entries) == 0 || entries[0].Action != "proxy.version" || entries[0].Target != "1.98.0" {
		t.Fatalf("expected proxy.version system log for 1.98.0, got %+v", entries)
	}

	// 更低版本号不应覆盖已升级的配置。
	app.onProxyVersionUpgrade("1.96.5")
	loaded2, _ := config.Load(cfgDir)
	if loaded2.CommandCodeVersion != "1.98.0" {
		t.Fatalf("expected version not downgraded to 1.96.5, got %q", loaded2.CommandCodeVersion)
	}
}
