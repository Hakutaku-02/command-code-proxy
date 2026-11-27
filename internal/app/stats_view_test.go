package app

import (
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
