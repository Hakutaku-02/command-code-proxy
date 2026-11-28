package app

import (
	"math"
	"os"
	"path/filepath"
	"strings"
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

func newDiskLogTestApp(t *testing.T, logDir string) (*GatewayApp, *logging.Store) {
	t.Helper()
	dir := t.TempDir()
	store := accounts.NewStoreWithKey(dir, accounts.DeriveKey("log-test-key"))
	catalog, err := models.NewManager(dir, nil, cc.DefaultBaseURL)
	if err != nil {
		t.Fatalf("models.NewManager: %v", err)
	}
	st, err := stats.NewStore(dir)
	if err != nil {
		t.Fatalf("stats.NewStore: %v", err)
	}
	ls, err := logging.NewStore(logDir)
	if err != nil {
		t.Fatalf("logging.NewStore: %v", err)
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
		tab:          tabLogs,
		portInput:    "11459",
		hostInput:    "127.0.0.1",
	}
	app.srv = proxy.NewServer(store, app.client, catalog, cfg, nil)
	app.srv.SetStatsStore(st)
	app.srv.SetLogStore(ls)
	return app, ls
}

func TestLogsTabFormattingFilteringAndClearMemory(t *testing.T) {
	logDir := t.TempDir()
	app, ls := newDiskLogTestApp(t, logDir)
	defer ls.Close()

	now := time.Now()
	_ = ls.RecordRequest(now.Add(-3*time.Minute), logging.RequestInfo{
		Method:       "POST",
		Path:         "/v1/chat/completions",
		Model:        "deepseek/deepseek-v4.1-flash",
		Account:      "Tester",
		Stream:       true,
		Status:       200,
		DurationMs:   420,
		InputTokens:  1500,
		OutputTokens: 400,
	}, "")
	_ = ls.RecordAction(logging.LevelInfo, "account.switch", "切换当前账号", "Tester", nil, "")
	_ = ls.RecordSystem(logging.LevelWarn, "app.startup", "加载统计失败", "", "corrupt stats")
	_ = ls.RecordRequest(now.Add(-time.Minute), logging.RequestInfo{
		Method:     "POST",
		Path:       "/v1/chat/completions",
		Model:      "xiaomi/mimo-v2.6-flash",
		Status:     502,
		DurationMs: 900,
		Stage:      "upstream",
	}, "bad gateway")
	_ = ls.RecordRequest(now.Add(-30*time.Second), logging.RequestInfo{
		Method:     "POST",
		Path:       "/v1/chat/completions",
		Model:      "Qwen/Qwen4-Max",
		Stream:     true,
		Status:     200,
		DurationMs: 1200,
		Stage:      "stream",
	}, "stream failed")

	tt := ui.NewTester(app.view, 980, 700)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true, TextScale: 1})

	okReqText := "POST /v1/chat/completions  |  deepseek/deepseek-v4.1-flash  |  200 (420ms) stream  |  in:1500 out:400  |  acc:Tester"
	errReqText := "POST /v1/chat/completions  |  xiaomi/mimo-v2.6-flash  |  502 (900ms)  |  stage:upstream  |  bad gateway"
	streamErrReqText := "POST /v1/chat/completions  |  Qwen/Qwen4-Max  |  200 (1200ms) stream  |  stage:stream  |  stream failed"

	// 1. 全部视图：3 类日志同时展示，操作日志与失败流请求不得包含 in:0 out:0 或 0ms
	if _, ok := tt.Find("最近 5 条"); !ok {
		t.Fatal("expected 最近 5 条 counter")
	}
	if _, ok := tt.Find(okReqText); !ok {
		t.Fatalf("expected ok request log %q", okReqText)
	}
	if _, ok := tt.Find("切换当前账号 · Tester"); !ok {
		t.Fatal("expected formatted action log entry")
	}
	if _, ok := tt.Find("加载统计失败  |  corrupt stats"); !ok {
		t.Fatal("expected formatted system warn entry")
	}
	if _, ok := tt.Find(errReqText); !ok {
		t.Fatalf("expected failed request log %q", errReqText)
	}
	if _, ok := tt.Find(streamErrReqText); !ok {
		t.Fatalf("expected failed stream request log without in:0 out:0: %q", streamErrReqText)
	}
	if _, ok := tt.Find("in:0 out:0"); ok {
		t.Fatal("action/system logs must not render in:0 out:0")
	}

	// 2. 筛选「请求」
	if err := tt.Click("请求"); err != nil {
		t.Fatalf("click 请求 filter: %v", err)
	}
	if _, ok := tt.Find("显示 3 / 5 条"); !ok {
		t.Fatal("expected 显示 3 / 5 条 under 请求 filter")
	}
	if _, ok := tt.Find(okReqText); !ok {
		t.Fatal("ok request log should be visible under 请求 filter")
	}
	if _, ok := tt.Find("切换当前账号 · Tester"); ok {
		t.Fatal("action log should be hidden under 请求 filter")
	}

	// 3. 筛选「操作与系统」
	if err := tt.Click("操作与系统"); err != nil {
		t.Fatalf("click 操作与系统 filter: %v", err)
	}
	if _, ok := tt.Find("切换当前账号 · Tester"); !ok {
		t.Fatal("action log should be visible under 操作与系统 filter")
	}
	if _, ok := tt.Find(okReqText); ok {
		t.Fatal("request log should be hidden under 操作与系统 filter")
	}

	// 4. 筛选「仅异常」（warn + error）
	if err := tt.Click("仅异常"); err != nil {
		t.Fatalf("click 仅异常 filter: %v", err)
	}
	if _, ok := tt.Find("加载统计失败  |  corrupt stats"); !ok {
		t.Fatal("warn log should appear under 仅异常 filter")
	}
	if _, ok := tt.Find(errReqText); !ok {
		t.Fatal("error request log should appear under 仅异常 filter")
	}
	if _, ok := tt.Find(okReqText); ok {
		t.Fatal("info request log should not appear under 仅异常 filter")
	}
	if _, ok := tt.Find("切换当前账号 · Tester"); ok {
		t.Fatal("info action log should not appear under 仅异常 filter")
	}

	// 5. 点击「清空全部」只清内存显示，不删磁盘文件
	if err := tt.Click("清空全部"); err != nil {
		t.Fatalf("click 清空全部: %v", err)
	}
	if _, ok := tt.Find("暂无运行日志"); !ok {
		t.Fatal("expected 暂无运行日志 empty state after ClearMemory")
	}
	persisted, err := ls.LoadRecent(20)
	if err != nil || len(persisted) != 5 {
		t.Fatalf("expected 5 disk log entries preserved after 清空全部, err=%v len=%d", err, len(persisted))
	}
}

func TestUserActionsRecordedWithoutLeakingSecrets(t *testing.T) {
	logDir := t.TempDir()
	app, ls := newDiskLogTestApp(t, logDir)
	defer ls.Close()

	// 1. 保存网络设置（概览页）
	app.tab = tabOverview
	app.portInput = "12459"
	app.hostInput = "127.0.0.1"
	app.applyNetworkConfig()

	// 2. 通过真实 UI 开关切换模型放行状态（模型页），不得手工注入日志
	app.tab = tabModels
	tt := ui.NewTester(app.view, 980, 700)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true, TextScale: 1})
	allowR, okAllow := tt.Find("已放行")
	if !okAllow {
		t.Fatal("expected 已放行 switch label on models tab")
	}
	// 开关控件紧邻「已放行」标签右侧（Gap=6）
	tt.ClickAt(allowR.X+allowR.W+16, allowR.Y+allowR.H/2)
	if _, allowed := app.catalog.ResolveAllowed("deepseek/deepseek-v4.1-flash"); allowed {
		t.Fatal("expected deepseek/deepseek-v4.1-flash to be disabled after clicking UI switch")
	}

	// 3. 手动导入账号并验证日志绝不泄露 APIKey，再切换、删除账号
	if err := tt.Click("账号与配额"); err != nil {
		t.Fatalf("switch to 账号与配额: %v", err)
	}
	if err := tt.Click("手动导入 API Key"); err != nil {
		t.Fatalf("click 手动导入 API Key: %v", err)
	}
	const secretKey = "sk-secret-dont-log-12345"
	app.manualName = "WorkAccount"
	app.manualAPIKey = secretKey
	tt.Frame()
	if err := tt.Click("添加"); err != nil {
		t.Fatalf("click 添加 account: %v", err)
	}

	if err := app.store.Upsert(accounts.Account{
		UserID:   "u-backup",
		UserName: "BackupAcc",
		APIKey:   "sk-backup-secret",
	}, false); err != nil {
		t.Fatalf("Upsert backup: %v", err)
	}
	tt.Frame()
	if err := tt.Click("设为当前"); err != nil {
		t.Fatalf("click 设为当前: %v", err)
	}
	if err := tt.Click("删除"); err != nil {
		t.Fatalf("click 删除: %v", err)
	}

	// 4. 确认清空统计
	_ = app.statsStore.Record(stats.Event{Model: "deepseek/deepseek-v4.1-flash", Status: 200, Success: true})
	if err := tt.Click("数据统计"); err != nil {
		t.Fatalf("switch to 数据统计: %v", err)
	}
	if err := tt.Click("清空统计"); err != nil {
		t.Fatalf("click 清空统计: %v", err)
	}
	if err := tt.Click("确认清空"); err != nil {
		t.Fatalf("click 确认清空: %v", err)
	}

	entries, _ := ls.Snapshot()
	seen := make(map[string]logging.Entry)
	for _, e := range entries {
		if e.Kind == logging.KindAction {
			seen[e.Action] = e
		}
	}
	for _, wantAction := range []string{"config.network", "model.toggle", "account.import", "account.switch", "account.remove", "stats.clear"} {
		if _, ok := seen[wantAction]; !ok {
			t.Fatalf("expected action %q recorded in logs, got %v", wantAction, seen)
		}
	}
	if mt := seen["model.toggle"]; mt.Target != "deepseek/deepseek-v4.1-flash" || mt.Fields["enabled"] != "false" {
		t.Fatalf("unexpected model.toggle entry from real UI switch: %+v", mt)
	}

	// 检查磁盘日志文件中绝不包含明文 API Key
	files, err := os.ReadDir(logDir)
	if err != nil || len(files) == 0 {
		t.Fatalf("expected log file on disk, err=%v files=%d", err, len(files))
	}
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Join(logDir, f.Name()))
		if err != nil {
			t.Fatalf("ReadFile %s: %v", f.Name(), err)
		}
		if strings.Contains(string(raw), secretKey) || strings.Contains(string(raw), "sk-backup-secret") {
			t.Fatalf("log file %s leaked secret API key!", f.Name())
		}
	}
}

func TestLogsTabNarrowWindow740Alignment(t *testing.T) {
	app := newTestGatewayApp(t, false)
	_ = app.logStore.RecordSystem(logging.LevelInfo, "app.startup", "应用初始化完成", "127.0.0.1:11459", "")
	app.tab = tabLogs

	tt := ui.NewTester(app.view, 740, 540)
	startR, okStart := tt.Find("启动代理")
	clearR, okClear := tt.Find("清空全部")
	if !okStart || !okClear {
		t.Fatalf("expected 启动代理 and 清空全部 visible at 740px: start=%v clear=%v", okStart, okClear)
	}
	if math.Abs(float64((startR.X+startR.W)-(clearR.X+clearR.W))) > 2 {
		t.Fatalf("expected 清空全部 right edge aligned with 启动代理 at 740px: start=%+v clear=%+v", startR, clearR)
	}
}
