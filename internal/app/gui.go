// Package app 集成桌面端界面、系统托盘、模型双配置管理与本地代理生命周期控制。
package app

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"cmdc-proxy/internal/accounts"
	"cmdc-proxy/internal/cc"
	"cmdc-proxy/internal/config"
	"cmdc-proxy/internal/logging"
	"cmdc-proxy/internal/models"
	"cmdc-proxy/internal/proxy"
	"cmdc-proxy/internal/stats"
)

const (
	tabOverview = 0
	tabStats    = 1
	tabModels   = 2
	tabAccounts = 3
	tabLogs     = 4

	// 外层右边距让出 14px 给 ui.Scroll（滚动条宽 12px），非滚动区与滚动内容右边界内缩 14px，
	// 从而让滚动条右移至外侧留白区，不与卡片右边框重合且上下边界依然与标题按钮对齐。
	windowEdgePadding = 18
	scrollTrackGutter = 14

	// 配额自动同步周期与窗口重置容错时间，兼顾数据时效与上游接口频率控制。
	defaultQuotaSyncInterval = 5 * time.Minute
	quotaCountdownTick       = 1 * time.Minute
	quotaResetGraceMs        = int64(2000)
)

// GatewayApp 持有桌面窗口、托盘、配置、模型目录、账号与代理服务运行时状态。
type GatewayApp struct {
	configDir  string
	store      *accounts.Store
	client     *cc.Client
	catalog    *models.Manager
	statsStore *stats.Store
	logStore   *logging.Store
	srv        *proxy.Server

	win      *mygo.Window
	tray     *mygo.Tray
	toggleMI *mygo.MenuItem
	quitting bool

	// 以下字段由后台任务更新、主线程视图读取，通过 mu 保证并发安全。
	mu                   sync.RWMutex
	cfg                  config.Config
	quotas               map[string]cc.QuotaInfo
	quotaLoading         map[string]bool
	quotaSyncErr         map[string]string
	lastQuotaSyncAt      time.Time
	quotaSyncInterval    time.Duration
	nowFn                func() time.Time
	quotaLoopCancel      context.CancelFunc
	modelCacheRefreshing bool
	pickerCache          models.CatalogCache
	pickerErr            string
	oauthSess            *cc.OAuthSession
	oauthBusy            bool
	notice               string
	noticeErr            bool
	noticeTab            int
	proxyErr             string

	// 以下 UI 输入控件状态仅在主线程 view() 内读写（activeTabAtomic 供后台定时器只读判断当前页）。
	tab               int
	activeTabAtomic   atomic.Int32
	portInput         string
	hostInput         string
	modelFilter       string
	modelSelected     map[string]bool
	showModelPicker   bool
	pickerFilter      string
	pickerSelected    map[string]bool
	showManualAccount bool
	manualName        string
	manualAPIKey      string

	// 数据可视化与日志页状态（仅主线程 view() 读写）。
	overviewRangeIdx  int
	cachedOverviewVer uint64
	cachedOverviewKey string
	cachedOverview    stats.OverviewSummary

	statsRangeIdx     int
	statsProjectDir   string
	statsProjectSort  int
	statsTrendModeIdx int
	statsTopSortIdx   int
	statsConfirmClear bool
	cachedStatsVer    uint64
	cachedStatsKey    string
	cachedSummary     stats.Summary

	logFilterIdx int

	// 测试可注入的剪贴板写入钩子；为空时使用系统原生剪贴板。
	clipboardWriter func(string)
}

// Run 初始化配置、账号存储、模型目录与本地代理并启动 mygo 主事件循环。
func Run() error {
	// 单实例守卫必须在任何文件 IO 之前：第二次启动会把自己的命令行转发给
	// 已有实例后返回 false，本进程立即退出。否则多份进程会同时读写同一个
	// 配置目录与日志文件、争抢同一监听端口，并注册同一个托盘 ID。
	mygo.App.SetName(appName)
	if !mygo.App.RequestSingleInstanceLock() {
		return nil
	}
	cfgDir, err := config.ResolveDir()
	if err != nil {
		return err
	}
	var bootWarnings []string
	cfg, err := config.Load(cfgDir)
	if err != nil {
		msg := fmt.Sprintf("加载配置失败，使用默认值: %v", err)
		log.Print(msg)
		bootWarnings = append(bootWarnings, msg)
		cfg = config.Default()
	}
	store, err := accounts.NewStore(cfgDir)
	if err != nil {
		return fmt.Errorf("初始化账号存储失败: %w", err)
	}
	if err := store.Load(); err != nil {
		msg := fmt.Sprintf("读取已有账号池失败: %v", err)
		log.Print(msg)
		bootWarnings = append(bootWarnings, msg)
	}

	detectedVer := cc.DetectCLIVersion(cfg.CommandCodeVersion)
	if config.CompareSemver(detectedVer, cfg.CommandCodeVersion) > 0 {
		cfg.CommandCodeVersion = detectedVer
		if err := config.Save(cfgDir, cfg); err != nil {
			msg := fmt.Sprintf("保存升级后的 CLI 版本配置失败: %v", err)
			log.Print(msg)
			bootWarnings = append(bootWarnings, msg)
		}
	}
	client := cc.NewClient(cfg.CommandCodeVersion)

	catalog, err := models.NewManager(cfgDir, client.HTTP, cc.DefaultBaseURL)
	if err != nil {
		return fmt.Errorf("初始化模型目录失败: %w", err)
	}
	if warn := catalog.LoadWarning(); warn != "" {
		log.Print(warn)
		bootWarnings = append(bootWarnings, warn)
	}
	statsStore, err := stats.NewStore(cfgDir)
	if err != nil {
		msg := fmt.Sprintf("加载历史统计失败，将从空统计起步: %v", err)
		log.Print(msg)
		bootWarnings = append(bootWarnings, msg)
		statsStore, _ = stats.NewStore("")
	}

	var logStore *logging.Store
	if logDir, err := config.ResolveLogDir(); err != nil {
		msg := fmt.Sprintf("解析日志目录失败，将仅保留内存日志: %v", err)
		log.Print(msg)
		bootWarnings = append(bootWarnings, msg)
		logStore, _ = logging.NewStore("")
	} else if ls, err := logging.NewStore(logDir); err != nil {
		msg := fmt.Sprintf("初始化磁盘日志失败 (%s): %v", logDir, err)
		log.Print(msg)
		bootWarnings = append(bootWarnings, msg)
		logStore, _ = logging.NewStore("")
	} else {
		logStore = ls
	}

	app := &GatewayApp{
		configDir:    cfgDir,
		store:        store,
		client:       client,
		catalog:      catalog,
		statsStore:   statsStore,
		logStore:     logStore,
		cfg:               cfg,
		quotas:            make(map[string]cc.QuotaInfo),
		quotaLoading:      make(map[string]bool),
		quotaSyncErr:      make(map[string]string),
		quotaSyncInterval: defaultQuotaSyncInterval,
		nowFn:             time.Now,
		portInput:         strconv.Itoa(cfg.Port),
		hostInput:         cfg.ListenHost,
	}
	app.srv = proxy.NewServer(store, client, catalog, cfg, app.onServiceUpdate)
	app.srv.SetStatsStore(statsStore)
	app.srv.SetLogStore(logStore)
	app.srv.SetOnChatComplete(app.onProxyChatComplete)
	app.srv.SetOnVersionUpgrade(app.onProxyVersionUpgrade)
	if statsStore != nil {
		statsStore.SetOnChange(app.onStatsUpdate)
	}
	if logStore != nil {
		logStore.SetOnChange(app.onLogUpdate)
	}
	for _, w := range bootWarnings {
		app.logSystem(logging.LevelWarn, "app.startup", w, "", "")
	}
	app.logSystem(logging.LevelInfo, "app.startup", "应用初始化完成", fmt.Sprintf("%s:%d", cfg.ListenHost, cfg.Port), "")

	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		app.quitting = true
		app.stopQuotaSyncLoop()
		app.cancelOAuth()
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.srv.Stop(stopCtx)
		app.logSystem(logging.LevelInfo, "app.quit", "应用退出", "", "")
		if app.logStore != nil {
			_ = app.logStore.Close()
		}
	})
	// 第二次启动时把已有窗口叫回前台；窗口可能还没建好，showWindow 自带判空。
	mygo.App.OnSecondInstance(func([]string, string) { app.showWindow() })
	mygo.App.WhenReady(app.ready)
	return mygo.App.Run()
}

// displayName 是全部对外可见的产品名。仅影响界面与安装包文案，
// 配置目录、日志目录、托盘 ID、注册表路径一律沿用旧值，避免升级时丢失账号数据。
const displayName = "Parcel"

// appName 是单实例锁与系统托盘共用的应用标识。锁的身份取自它，
// 因此必须在 RequestSingleInstanceLock 之前确定，且跨版本保持稳定；
// 刻意不复用 displayName，改品牌名不会连带改变锁身份。
const appName = "CMDC Proxy"

func (a *GatewayApp) ready() {
	startHidden := os.Getenv("CMDC_PROXY_START_HIDDEN") == "1"
	a.win = mygo.NewWindow(mygo.WindowOptions{
		Title:     displayName,
		Width:     980,
		Height:    700,
		MinWidth:  740,
		MinHeight: 540,
		Hidden:    startHidden,
		Content:   ui.View(a.view),
	})

	// 标题栏与任务栏按钮使用与打包产物一致的图标；失败不阻塞启动。
	if err := a.win.SetIcon(windowIconPNG); err != nil {
		log.Printf("设置窗口图标失败: %v", err)
		a.logSystem(logging.LevelWarn, "app.icon", "设置窗口图标失败", "", err.Error())
	}

	a.win.OnClose(func(e *mygo.CloseEvent) {
		a.mu.RLock()
		hideToTray := a.cfg.CloseToTray
		a.mu.RUnlock()
		if !a.quitting && hideToTray {
			e.PreventDefault()
			a.win.Hide()
		}
	})

	a.toggleMI = &mygo.MenuItem{
		Label: "启动代理",
		Click: func(*mygo.MenuItem, *mygo.Window) { a.toggleProxy() },
	}
	menu := mygo.NewMenu([]*mygo.MenuItem{
		{Label: "打开主界面", Click: func(*mygo.MenuItem, *mygo.Window) { a.showWindow() }},
		a.toggleMI,
		{Label: "复制接口地址", Click: func(*mygo.MenuItem, *mygo.Window) { a.copyBaseURL() }},
		mygo.Separator(),
		{Label: "退出网关", Click: func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() }},
	})

	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:      "cmdc-proxy-tray",
		Icon:    trayIconPNG,
		ToolTip: displayName,
		Menu:    menu,
	})
	if err != nil {
		msg := fmt.Sprintf("初始化系统托盘失败: %v", err)
		log.Print(msg)
		a.logSystem(logging.LevelError, "app.tray", "初始化系统托盘失败", "", err.Error())
	} else {
		a.tray = tray
		tray.OnClick(func() {
			if a.win.IsVisible() {
				a.win.Hide()
			} else {
				a.showWindow()
			}
		})
		mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
			tray.Destroy()
		})
	}

	a.mu.RLock()
	autoStart := a.cfg.AutoStartProxy
	a.mu.RUnlock()
	if autoStart {
		a.startProxy()
	}
	// 启动后后台异步拉取全部账号配额，并开启 5 分钟周期的自动同步循环。
	a.maybeRefreshAllQuotas("启动", true)
	a.startQuotaSyncLoop()
	a.syncTrayLabel()
}

func (a *GatewayApp) onServiceUpdate() {
	if a.win != nil {
		a.win.Invalidate()
	}
	mygo.RunOnMain(a.syncTrayLabel)
}

func (a *GatewayApp) onStatsUpdate() {
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *GatewayApp) onLogUpdate() {
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *GatewayApp) logAction(level logging.Level, action, message, target string, fields map[string]string, errMsg string) {
	if a.logStore == nil {
		return
	}
	_ = a.logStore.RecordAction(level, action, message, target, fields, errMsg)
}

func (a *GatewayApp) logSystem(level logging.Level, action, message, target, errMsg string) {
	if a.logStore == nil {
		return
	}
	_ = a.logStore.RecordSystem(level, action, message, target, errMsg)
}

func (a *GatewayApp) syncTrayLabel() {
	stats := a.srv.Snapshot()
	if a.toggleMI != nil {
		if stats.Running {
			a.toggleMI.SetLabel("停止代理")
		} else {
			a.toggleMI.SetLabel("启动代理")
		}
	}
	if a.tray != nil {
		if stats.Running {
			a.tray.SetToolTip(displayName + " 运行中: " + a.baseURL())
		} else {
			a.tray.SetToolTip(displayName + " 已停止")
		}
	}
}

func (a *GatewayApp) showWindow() {
	if a.win != nil {
		// 最小化的窗口只 Show 不会回到前台，先还原。
		if a.win.IsMinimized() {
			a.win.Restore()
		}
		a.win.Show()
		a.win.Invalidate()
	}
	a.maybeRefreshAllQuotas("打开窗口", false)
}

func (a *GatewayApp) baseURL() string {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	host := cfg.ListenHost
	if host == "0.0.0.0" || host == "" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s:%d/v1", host, cfg.Port)
}

func (a *GatewayApp) writeClipboard(text string) {
	if a.clipboardWriter != nil {
		a.clipboardWriter(text)
		return
	}
	mygo.Clipboard.WriteText(text)
}

func (a *GatewayApp) copyBaseURL() {
	u := a.baseURL()
	a.writeClipboard(u)
	a.setTabNotice(a.tab, "已复制接口地址: "+u, false)
}

func (a *GatewayApp) setTabNotice(tab int, msg string, isErr bool) {
	a.mu.Lock()
	a.notice = msg
	a.noticeErr = isErr
	a.noticeTab = tab
	a.mu.Unlock()
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *GatewayApp) clearNotice() {
	a.mu.Lock()
	a.notice = ""
	a.noticeErr = false
	a.mu.Unlock()
}

func (a *GatewayApp) setProxyErr(msg string) {
	a.mu.Lock()
	a.proxyErr = msg
	a.mu.Unlock()
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *GatewayApp) currentProxyErr() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.proxyErr
}

func (a *GatewayApp) startProxy() {
	if err := a.srv.Start(); err != nil {
		a.setProxyErr("启动代理失败: " + err.Error())
		a.logAction(logging.LevelError, "proxy.start", "启动代理失败", a.baseURL(), nil, err.Error())
		return
	}
	a.setProxyErr("")
	a.logAction(logging.LevelInfo, "proxy.start", "启动本地代理", a.baseURL(), nil, "")
}

func (a *GatewayApp) stopProxy() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.srv.Stop(ctx); err != nil {
		a.setProxyErr("停止代理出错: " + err.Error())
		a.logAction(logging.LevelError, "proxy.stop", "停止代理失败", "", nil, err.Error())
		return
	}
	a.setProxyErr("")
	a.logAction(logging.LevelInfo, "proxy.stop", "停止本地代理", "", nil, "")
}

func (a *GatewayApp) toggleProxy() {
	stats := a.srv.Snapshot()
	if stats.Running {
		a.stopProxy()
	} else {
		a.startProxy()
	}
}

func (a *GatewayApp) applyNetworkConfig() {
	port, err := strconv.Atoi(strings.TrimSpace(a.portInput))
	if err != nil || port <= 0 || port > 65535 {
		a.setTabNotice(tabOverview, "端口必须在 1 到 65535 之间", true)
		return
	}
	host := strings.TrimSpace(a.hostInput)
	if host == "" {
		host = config.DefaultListenHost
	}

	a.mu.Lock()
	a.cfg.ListenHost = host
	a.cfg.Port = port
	cfg := a.cfg
	a.mu.Unlock()

	target := fmt.Sprintf("%s:%d", host, port)
	if err := config.Save(a.configDir, cfg); err != nil {
		a.setTabNotice(tabOverview, "保存配置失败: "+err.Error(), true)
		a.logAction(logging.LevelError, "config.network", "保存网络配置失败", target, nil, err.Error())
		return
	}
	a.srv.UpdateConfig(cfg)

	stats := a.srv.Snapshot()
	if stats.Running {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = a.srv.Stop(cancelCtxWrap(ctx, cancel))
		a.startProxy()
		a.logAction(logging.LevelInfo, "config.network", "保存网络配置", target, map[string]string{"restarted": "true"}, "")
		if a.currentProxyErr() == "" {
			a.setTabNotice(tabOverview, "网络设置已保存并重启代理", false)
		}
		return
	}
	a.logAction(logging.LevelInfo, "config.network", "保存网络配置", target, map[string]string{"restarted": "false"}, "")
	a.setTabNotice(tabOverview, "网络设置已保存", false)
}

func cancelCtxWrap(ctx context.Context, cancel context.CancelFunc) context.Context {
	go func() {
		<-ctx.Done()
		cancel()
	}()
	return ctx
}

func (a *GatewayApp) saveConfigField(optionKey string, enabled bool) {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	fields := map[string]string{"enabled": strconv.FormatBool(enabled)}
	if err := config.Save(a.configDir, cfg); err != nil {
		a.setTabNotice(tabOverview, "保存配置失败: "+err.Error(), true)
		a.logAction(logging.LevelError, "config.option", "保存开关配置失败", optionKey, fields, err.Error())
		return
	}
	a.srv.UpdateConfig(cfg)
	a.logAction(logging.LevelInfo, "config.option", "更新开关配置", optionKey, fields, "")
}

func (a *GatewayApp) startOAuth() {
	a.mu.Lock()
	if a.oauthBusy {
		a.mu.Unlock()
		return
	}
	sess, err := cc.StartOAuth(cc.DefaultWebURL)
	if err != nil {
		a.mu.Unlock()
		a.setTabNotice(tabAccounts, "发起 OAuth 登录失败: "+err.Error(), true)
		a.logAction(logging.LevelError, "account.oauth_start", "发起 OAuth 登录失败", "", nil, err.Error())
		return
	}
	a.oauthSess = sess
	a.oauthBusy = true
	a.mu.Unlock()

	if err := mygo.Shell.OpenExternal(sess.AuthURL); err != nil {
		a.setTabNotice(tabAccounts, "打开浏览器失败，请检查默认浏览器设置: "+err.Error(), true)
		a.logAction(logging.LevelWarn, "account.oauth_start", "打开浏览器登录页失败", "", nil, err.Error())
	} else {
		a.setTabNotice(tabAccounts, "已打开浏览器登录页，请完成授权...", false)
		a.logAction(logging.LevelInfo, "account.oauth_start", "发起 OAuth 登录", "", nil, "")
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		res, err := sess.Wait(ctx)
		a.mu.Lock()
		a.oauthBusy = false
		a.oauthSess = nil
		a.mu.Unlock()
		if err != nil {
			a.setTabNotice(tabAccounts, "登录未完成: "+err.Error(), true)
			a.logAction(logging.LevelWarn, "account.oauth_complete", "OAuth 登录未完成", "", nil, err.Error())
			return
		}
		acc := accounts.Account{
			UserID:     res.UserID,
			UserName:   res.UserName,
			Email:      res.Email,
			APIKey:     res.APIKey,
			BoundToken: res.BoundToken,
		}
		name := acc.UserName
		if name == "" {
			name = acc.Email
		}
		if name == "" {
			name = acc.UserID
		}
		if err := a.store.Upsert(acc, true); err != nil {
			a.setTabNotice(tabAccounts, "保存登录账号失败: "+err.Error(), true)
			a.logAction(logging.LevelError, "account.oauth_complete", "保存 OAuth 登录账号失败", name, nil, err.Error())
			return
		}
		a.setTabNotice(tabAccounts, "已添加并启用账号: "+name, false)
		a.logAction(logging.LevelInfo, "account.oauth_complete", "OAuth 登录成功并启用账号", name, nil, "")
		a.refreshQuotaAsync(acc)
	}()
}

func (a *GatewayApp) cancelOAuth() {
	a.mu.Lock()
	sess := a.oauthSess
	a.oauthSess = nil
	a.oauthBusy = false
	a.mu.Unlock()
	if sess != nil {
		sess.Close()
		a.logAction(logging.LevelWarn, "account.oauth_cancel", "取消 OAuth 登录", "", nil, "")
	}
}

func (a *GatewayApp) currentTime() time.Time {
	if a.nowFn != nil {
		return a.nowFn()
	}
	return time.Now()
}

func (a *GatewayApp) quotaTTL() time.Duration {
	if a.quotaSyncInterval > 0 {
		return a.quotaSyncInterval
	}
	return defaultQuotaSyncInterval
}

func (a *GatewayApp) startQuotaSyncLoop() {
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	if a.quotaLoopCancel != nil {
		a.quotaLoopCancel()
	}
	a.quotaLoopCancel = cancel
	a.mu.Unlock()

	go func() {
		ticker := time.NewTicker(quotaCountdownTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if a.quitting {
					return
				}
				a.maybeRefreshAllQuotas("5分钟周期", false)
				// 停留在「账号与配额」页时每分钟重绘一次，让重置倒计时平滑走字。
				if a.win != nil && a.activeTabAtomic.Load() == tabAccounts {
					a.win.Invalidate()
				}
			}
		}
	}()
}

func (a *GatewayApp) stopQuotaSyncLoop() {
	a.mu.Lock()
	cancel := a.quotaLoopCancel
	a.quotaLoopCancel = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *GatewayApp) onProxyChatComplete(status int) {
	if status == http.StatusPaymentRequired || status == http.StatusTooManyRequests {
		a.maybeRefreshAllQuotas("超限强制", true)
		return
	}
	a.maybeRefreshAllQuotas("对话完成", false)
}

func (a *GatewayApp) onProxyVersionUpgrade(newVer string) {
	norm, ok := config.NormalizeSemver(newVer)
	if !ok {
		return
	}
	a.mu.Lock()
	if config.CompareSemver(norm, a.cfg.CommandCodeVersion) <= 0 {
		a.mu.Unlock()
		return
	}
	a.cfg.CommandCodeVersion = norm
	cfg := a.cfg
	dir := a.configDir
	a.mu.Unlock()

	if dir != "" {
		if err := config.Save(dir, cfg); err != nil {
			a.logSystem(logging.LevelWarn, "proxy.version", "自动适配 CLI 版本后保存配置失败", norm, err.Error())
			return
		}
	}
	a.logSystem(logging.LevelWarn, "proxy.version", "检测到上游要求升级 CLI 版本，已自动适配", norm, "")
}

func (a *GatewayApp) accountNeedsRefreshLocked(userID string, now time.Time, ttl time.Duration) bool {
	if a.quotaLoading[userID] {
		return false
	}
	q, ok := a.quotas[userID]
	if !ok || q.UpdatedAt.IsZero() || q.Error != "" {
		return true
	}
	if now.Sub(q.UpdatedAt) >= ttl {
		return true
	}
	nowMs := now.UnixMilli()
	updMs := q.UpdatedAt.UnixMilli()
	for _, rst := range []int64{q.MonthlyResetAt, q.FiveHourResetAt, q.WeeklyResetAt} {
		if rst > 0 && nowMs >= rst+quotaResetGraceMs && updMs < rst+quotaResetGraceMs {
			return true
		}
	}
	return false
}

func (a *GatewayApp) refreshQuotaAsync(acc accounts.Account) {
	a.mu.Lock()
	if a.quotaLoading[acc.UserID] {
		a.mu.Unlock()
		return
	}
	a.quotaLoading[acc.UserID] = true
	a.mu.Unlock()
	if a.win != nil {
		a.win.Invalidate()
	}
	a.runQuotaBatch([]accounts.Account{acc}, "自动同步", false)
}

func (a *GatewayApp) refreshSingleQuotaManual(acc accounts.Account) {
	a.mu.Lock()
	if a.quotaLoading[acc.UserID] {
		a.mu.Unlock()
		return
	}
	a.quotaLoading[acc.UserID] = true
	a.mu.Unlock()
	if a.win != nil {
		a.win.Invalidate()
	}
	a.runQuotaBatch([]accounts.Account{acc}, "手动刷新", true)
}

func (a *GatewayApp) refreshAllQuotas() {
	a.maybeRefreshAllQuotas("启动", true)
}

func (a *GatewayApp) refreshAllQuotasManual() {
	a.maybeRefreshAllQuotas("手动全刷", true)
}

func (a *GatewayApp) maybeRefreshAllQuotas(reason string, force bool) {
	_, list := a.store.Snapshot()
	if len(list) == 0 {
		return
	}
	now := a.currentTime()
	ttl := a.quotaTTL()

	a.mu.Lock()
	shouldRun := force || a.lastQuotaSyncAt.IsZero() || now.Sub(a.lastQuotaSyncAt) >= ttl
	if !shouldRun {
		for _, acc := range list {
			if a.accountNeedsRefreshLocked(acc.UserID, now, ttl) {
				shouldRun = true
				break
			}
		}
	}
	if !shouldRun {
		a.mu.Unlock()
		return
	}
	targets := make([]accounts.Account, 0, len(list))
	for _, acc := range list {
		if !a.quotaLoading[acc.UserID] {
			a.quotaLoading[acc.UserID] = true
			targets = append(targets, acc)
		}
	}
	if len(targets) == 0 {
		a.mu.Unlock()
		return
	}
	a.lastQuotaSyncAt = now
	a.mu.Unlock()

	if a.win != nil {
		a.win.Invalidate()
	}
	isManual := reason == "手动全刷" || reason == "手动刷新"
	a.runQuotaBatch(targets, reason, isManual)
}

func (a *GatewayApp) runQuotaBatch(targets []accounts.Account, reason string, isManual bool) {
	go func() {
		var (
			wg           sync.WaitGroup
			resMu        sync.Mutex
			changedCount int
			failCount    int
		)
		for _, acc := range targets {
			acc := acc
			wg.Add(1)
			go func() {
				defer wg.Done()
				info := a.client.FetchQuota(context.Background(), acc.APIKey)
				changed, failed := a.applyQuotaResult(acc, info, reason)
				resMu.Lock()
				if changed {
					changedCount++
				}
				if failed {
					failCount++
				}
				resMu.Unlock()
			}()
		}
		wg.Wait()

		if isManual || reason == "超限强制" || changedCount > 0 || failCount > 0 {
			a.logQuotaBatchSummary(len(targets), changedCount, failCount, reason, isManual)
		}
	}()
}

func (a *GatewayApp) applyQuotaResult(acc accounts.Account, info cc.QuotaInfo, reason string) (changed bool, failed bool) {
	if info.Error == "" && ((acc.Email == "" && info.Email != "") || (acc.UserName == "" && info.UserName != "")) {
		updated := acc
		if updated.Email == "" {
			updated.Email = info.Email
		}
		if updated.UserName == "" {
			updated.UserName = info.UserName
		}
		_ = a.store.Upsert(updated, false)
	}

	now := a.currentTime()
	a.mu.Lock()
	delete(a.quotaLoading, acc.UserID)
	if a.quotaSyncErr == nil {
		a.quotaSyncErr = make(map[string]string)
	}
	prev, hasPrev := a.quotas[acc.UserID]
	if info.Error != "" {
		failed = true
		// 若已有有效的历史配额，保留旧进度条不清空，仅标记本次刷新失败提示。
		if hasPrev && prev.Error == "" {
			a.quotaSyncErr[acc.UserID] = info.Error
			changed = true
		} else {
			a.quotas[acc.UserID] = info
			delete(a.quotaSyncErr, acc.UserID)
			changed = quotaMeaningfullyChanged(prev, hasPrev, info)
		}
	} else {
		info.UpdatedAt = now
		changed = quotaMeaningfullyChanged(prev, hasPrev, info)
		a.quotas[acc.UserID] = info
		delete(a.quotaSyncErr, acc.UserID)
	}
	a.mu.Unlock()

	if info.Error != "" {
		label := acc.UserName
		if label == "" {
			label = acc.Email
		}
		if label == "" {
			label = acc.UserID
		}
		a.logAction(logging.LevelWarn, "account.quota_fetch", "查询账号配额失败", label, map[string]string{"reason": reason}, info.Error)
	}
	if a.win != nil {
		a.win.Invalidate()
	}
	return changed, failed
}

func (a *GatewayApp) logQuotaBatchSummary(total, changedCount, failCount int, reason string, isManual bool) {
	if a.logStore == nil {
		return
	}
	lv := logging.LevelInfo
	if failCount > 0 {
		lv = logging.LevelWarn
	}
	msg := fmt.Sprintf("已同步 %d 个账号配额（来源: %s，变化 %d，失败 %d）", total, reason, changedCount, failCount)
	fields := map[string]string{
		"reason":  reason,
		"total":   strconv.Itoa(total),
		"changed": strconv.Itoa(changedCount),
		"failed":  strconv.Itoa(failCount),
	}
	if isManual {
		a.logAction(lv, "account.quota_sync", msg, "", fields, "")
		return
	}
	_ = a.logStore.Record(logging.Entry{
		Kind:    logging.KindSystem,
		Level:   lv,
		Action:  "account.quota_sync",
		Message: msg,
		Fields:  fields,
	})
}

func quotaFloatEqual(a, b float64) bool {
	return math.Abs(a-b) <= 1e-6
}

func quotaMeaningfullyChanged(prev cc.QuotaInfo, hasPrev bool, next cc.QuotaInfo) bool {
	if !hasPrev {
		return true
	}
	if prev.Error != next.Error {
		return true
	}
	if next.Error != "" {
		return false
	}
	return prev.Plan != next.Plan ||
		prev.SubStatus != next.SubStatus ||
		prev.HasMonthly != next.HasMonthly ||
		!quotaFloatEqual(prev.MonthlyCredits, next.MonthlyCredits) ||
		!quotaFloatEqual(prev.MonthlyCap, next.MonthlyCap) ||
		!quotaFloatEqual(prev.Ratio, next.Ratio) ||
		prev.HasFiveHour != next.HasFiveHour ||
		!quotaFloatEqual(prev.FiveHourUsed, next.FiveHourUsed) ||
		!quotaFloatEqual(prev.FiveHourCap, next.FiveHourCap) ||
		prev.FiveHourExceeded != next.FiveHourExceeded ||
		prev.FiveHourResetAt != next.FiveHourResetAt ||
		prev.HasWeekly != next.HasWeekly ||
		!quotaFloatEqual(prev.WeeklyUsed, next.WeeklyUsed) ||
		!quotaFloatEqual(prev.WeeklyCap, next.WeeklyCap) ||
		prev.WeeklyExceeded != next.WeeklyExceeded ||
		prev.WeeklyResetAt != next.WeeklyResetAt ||
		prev.MonthlyResetAt != next.MonthlyResetAt ||
		prev.LimitSummary != next.LimitSummary
}

func (a *GatewayApp) view(c *ui.Context) {
	t := c.Theme()
	stats := a.srv.Snapshot()
	activeID, accList := a.store.Snapshot()
	var activeAcc accounts.Account
	for _, item := range accList {
		if item.UserID == activeID {
			activeAcc = item
			break
		}
	}

	ui.Column(c).Fill().Padding(windowEdgePadding, windowEdgePadding-scrollTrackGutter, windowEdgePadding, windowEdgePadding).Gap(12).Children(func() {
		ui.Column(c).Gap(12).Padding(0, scrollTrackGutter, 0, 0).Children(func() {
			a.viewHeader(c, t, stats, activeAcc)
			a.viewProxyStatusBar(c, t, stats, activeAcc, a.currentProxyErr())

			prevTab := a.tab
			ui.Tabs(c, &a.tab, "概览与设置", "数据统计", "模型配置", "账号与配额", "运行日志")
			a.activeTabAtomic.Store(int32(a.tab))
			if a.tab != prevTab {
				a.clearNotice()
				if a.tab == tabAccounts {
					a.maybeRefreshAllQuotas("切页检查", false)
				}
			}
			ui.Divider(c)

			a.mu.RLock()
			notice, noticeErr, noticeTab := a.notice, a.noticeErr, a.noticeTab
			a.mu.RUnlock()
			if notice != "" && noticeTab == a.tab {
				col := t.Accent
				if noticeErr {
					col = t.Danger
				}
				ui.Text(c, notice).FontSize(12).TextColor(col)
			}
		})

		switch a.tab {
		case tabOverview:
			a.viewOverviewTab(c, t)
		case tabStats:
			a.viewStatsTab(c, t)
		case tabModels:
			a.viewModelsTab(c, t)
		case tabAccounts:
			a.viewAccountsTab(c, t, activeID, accList)
		default:
			a.viewLogsTab(c, t)
		}
	})
}

func pillBadge(c *ui.Context, text string, col ui.Color) ui.Element {
	return ui.Badge(c, text).
		TextColor(col).
		Padding(2, 8).
		AlignItems(ui.Center).
		Justify(ui.Center)
}

func (a *GatewayApp) viewHeader(c *ui.Context, t *ui.Theme, stats proxy.Stats, active accounts.Account) {
	ui.Column(c).Gap(6).Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, displayName).FontSize(19).Bold()
			ui.Spacer(c)
			if ui.Button(c, "复制地址").Clicked() {
				a.copyBaseURL()
			}
			if stats.Running {
				if ui.Button(c, "停止代理").Clicked() {
					a.stopProxy()
				}
			} else {
				if ui.PrimaryButton(c, "启动代理").Clicked() {
					a.startProxy()
				}
			}
		})

		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "当前账号").FontSize(12).TextColor(t.TextMuted)
			if active.UserID != "" {
				label := active.UserName
				if label == "" {
					label = active.Email
				}
				if label == "" {
					label = active.UserID
				}
				pillBadge(c, label, t.Accent)
			} else {
				pillBadge(c, "未登录 · 请前往账号页", t.Warning)
			}
		})
	})
}

func (a *GatewayApp) viewProxyStatusBar(c *ui.Context, t *ui.Theme, stats proxy.Stats, active accounts.Account, proxyErr string) {
	errText := strings.TrimSpace(proxyErr)
	if errText == "" {
		errText = strings.TrimSpace(stats.LastError)
	}
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		switch {
		case errText != "":
			pillBadge(c, "监听异常", t.Danger)
			ui.Text(c, errText).FontSize(12).TextColor(t.Danger)
		case stats.Running && active.UserID == "":
			pillBadge(c, "运行中 · 未登录账号", t.Warning)
			ui.Text(c, a.baseURL()+" · 请前往账号页登录").FontSize(12).TextColor(t.TextMuted)
		case stats.Running:
			pillBadge(c, "运行中", t.Success)
			ui.Text(c, a.baseURL()).FontSize(12).TextColor(t.TextMuted)
		default:
			pillBadge(c, "已停止", t.TextMuted)
			ui.Text(c, "代理未监听").FontSize(12).TextColor(t.TextMuted)
		}
	})
}

func (a *GatewayApp) viewOverviewTab(c *ui.Context, t *ui.Theme) {
	ov := a.currentOverviewSummary()
	enabledCnt, totalCnt := a.catalog.AllowedCount()
	rangeLabel := "近 24 小时"
	if ov.Range == stats.Overview7Days {
		rangeLabel = "近 7 天"
	}

	ui.Scroll(c.Key("overview-scroll")).Grow(1).Children(func() {
		ui.Column(c).Gap(10).Padding(0, scrollTrackGutter, 6, 0).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "用量概览").FontSize(13).Bold()
				ui.Spacer(c)
				ui.Segmented(c.Key("ov-range"), &a.overviewRangeIdx, "24小时", "7天")
			})

			ui.Row(c).Gap(10).AlignItems(ui.Stretch).Children(func() {
				kpiSubCard(c, t, "请求次数",
					formatCompactInt(ov.Requests),
					fmt.Sprintf("%s · 成功 %d / 失败 %d", rangeLabel, ov.SuccessRequests, ov.FailedRequests),
					t.Accent)
				kpiSubCard(c, t, "输入 / 输出 Tokens",
					formatCompactInt(ov.TotalTokens),
					fmt.Sprintf("入 %s · 出 %s", formatCompactInt(ov.InputTokens), formatCompactInt(ov.OutputTokens)),
					t.Text)
				kpiSubCard(c, t, "缓存读取",
					formatCompactInt(ov.CacheReadTokens),
					fmt.Sprintf("命中率约 %.1f%%", ov.CacheHitRate*100),
					t.Success)
				kpiSubCard(c, t, "已放行模型",
					fmt.Sprintf("%d / %d 款", enabledCnt, totalCnt),
					"仅放行列表启用模型",
					t.Text)
			})

			ui.Row(c).Gap(10).AlignItems(ui.Stretch).Children(func() {
				a.viewOverviewHeatmapCard(c, t, ov)
				a.viewOverviewLineChartCard(c, t, ov)
			})

			base := strings.TrimSuffix(a.baseURL(), "/v1")
			ui.Row(c).Gap(10).AlignItems(ui.Stretch).Children(func() {
				ui.Column(c.Key("ov-card-params")).Grow(1).Basis(0).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
					ui.Text(c, "网关参数").FontSize(13).Bold()
					// 窄窗口（最小宽度 740）下半区宽度仅约 320px，表单行与开关行需支持自动换行且子项不收缩，避免文字断行或按钮溢出右侧卡片
					ui.Row(c).Wrap().GapX(8).GapY(8).AlignItems(ui.Center).Children(func() {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
							ui.Text(c, "地址").FontSize(12).TextColor(t.TextMuted).Shrink(0)
							ui.TextInput(c.Key("host"), &a.hostInput).Width(110).Placeholder("127.0.0.1")
						})
						ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
							ui.Text(c, "端口").FontSize(12).TextColor(t.TextMuted).Shrink(0)
							ui.TextInput(c.Key("port"), &a.portInput).Width(68).Placeholder("11459")
						})
						if ui.PrimaryButton(c, "保存并应用").Shrink(0).Clicked() {
							a.applyNetworkConfig()
						}
					})

					a.mu.RLock()
					autoStart := a.cfg.AutoStartProxy
					closeTray := a.cfg.CloseToTray
					a.mu.RUnlock()

					ui.Row(c).Wrap().GapX(16).GapY(6).AlignItems(ui.Center).Children(func() {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
							v := autoStart
							if ui.Switch(c.Key("autostart"), &v).Changed() {
								a.mu.Lock()
								a.cfg.AutoStartProxy = v
								a.mu.Unlock()
								a.saveConfigField("auto_start_proxy", v)
							}
							ui.Text(c, "启动时自动开启代理").FontSize(12).Shrink(0)
						})
						ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
							v := closeTray
							if ui.Switch(c.Key("closetray"), &v).Changed() {
								a.mu.Lock()
								a.cfg.CloseToTray = v
								a.mu.Unlock()
								a.saveConfigField("close_to_tray", v)
							}
							ui.Text(c, "关闭窗口最小化到托盘").FontSize(12).Shrink(0)
						})
					})
				})

				ui.Column(c.Key("ov-card-endpoint")).Grow(1).Basis(0).Padding(12).Gap(6).Border(1, t.Border).Radius(8).Children(func() {
					ui.Text(c, "接入端点（API Key 填入任意文本）").FontSize(13).Bold()
					ui.Text(c, "端点: "+base+"/v1/chat/completions").FontSize(12).TextColor(t.TextMuted)
					ui.Text(c, "使用协议类型：Chat Completions")
					ui.Text(c, "模型列表请求端点："+base+"/v1/models").FontSize(12).TextColor(t.TextMuted)
				})
			})
		})
	})
}

func (a *GatewayApp) viewModelsTab(c *ui.Context, t *ui.Theme) {
	cfg := a.catalog.Snapshot()
	hasPrev := a.catalog.HasPrevious()
	enabledCnt, totalCnt := a.catalog.AllowedCount()

	ui.Column(c).Grow(1).Gap(10).Children(func() {
		ui.Column(c).Gap(10).Padding(0, scrollTrackGutter, 0, 0).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				if ui.PrimaryButton(c, "拉取模型列表").Clicked() {
					a.openModelPicker()
				}
				if ui.Button(c, "回退到上次配置").Disabled(!hasPrev).Clicked() {
					if err := a.catalog.RestorePrevious(); err != nil {
						a.setTabNotice(tabModels, "回退失败: "+err.Error(), true)
						a.logAction(logging.LevelError, "model.restore", "回退模型配置失败", "", nil, err.Error())
					} else {
						a.setTabNotice(tabModels, "已恢复为上一次保存的模型配置", false)
						a.logAction(logging.LevelInfo, "model.restore", "回退到上次模型配置", "", nil, "")
					}
				}
			})

			prevStatus := "暂无备份"
			if hasPrev {
				prevStatus = "已备份可回退"
			}
			ui.Textf(c, "本次配置: %s · 上次配置: %s (%s) · 已放行 %d / %d 款",
				models.CurrentFileName, models.PreviousFileName, prevStatus, enabledCnt, totalCnt).
				FontSize(12).TextColor(t.TextMuted)
		})

		q := strings.ToLower(strings.TrimSpace(a.modelFilter))
		filtered := make([]models.ModelEntry, 0, len(cfg.Models))
		for _, item := range cfg.Models {
			if q == "" || modelMatchesFilter(item, q) {
				filtered = append(filtered, item)
			}
		}

		// 统计当前仍存在且被勾选的模型 ID（用于全选切换、批量放行/禁用与批量删除）。
		existingIDs := make(map[string]bool, len(cfg.Models))
		for _, item := range cfg.Models {
			existingIDs[item.ID] = true
		}
		for id := range a.modelSelected {
			if !existingIDs[id] {
				delete(a.modelSelected, id)
			}
		}

		var selectedIDs []string
		allSelectedEnabled := true
		for _, item := range cfg.Models {
			if a.modelSelected[item.ID] {
				selectedIDs = append(selectedIDs, item.ID)
				if !item.Enabled {
					allSelectedEnabled = false
				}
			}
		}

		allFilteredSelected := len(filtered) > 0
		for _, item := range filtered {
			if !a.modelSelected[item.ID] {
				allFilteredSelected = false
				break
			}
		}

		ui.Row(c).Gap(8).Padding(0, scrollTrackGutter, 0, 0).AlignItems(ui.Center).Children(func() {
			ui.TextInput(c.Key("model-filter"), &a.modelFilter).Grow(1).Placeholder("按模型名称或 ID 筛选...")

			selToggleLabel := "全选"
			if allFilteredSelected {
				selToggleLabel = "取消全选"
			}
			if neutralActionButton(c, t, "model-sel-toggle", selToggleLabel, len(filtered) == 0).Clicked() {
				if allFilteredSelected {
					for _, item := range filtered {
						delete(a.modelSelected, item.ID)
					}
				} else {
					if a.modelSelected == nil {
						a.modelSelected = make(map[string]bool)
					}
					for _, item := range filtered {
						a.modelSelected[item.ID] = true
					}
				}
			}

			allowLabel := "批量放行"
			nextEnabled := true
			if len(selectedIDs) > 0 {
				if allSelectedEnabled {
					allowLabel = fmt.Sprintf("批量禁用 (%d)", len(selectedIDs))
					nextEnabled = false
				} else {
					allowLabel = fmt.Sprintf("批量放行 (%d)", len(selectedIDs))
				}
			}
			if accentActionButton(c, t, "model-batch-allow", allowLabel, len(selectedIDs) == 0).Clicked() {
				updated, err := a.catalog.SetManyEnabled(selectedIDs, nextEnabled)
				if err != nil {
					a.setTabNotice(tabModels, "批量更新放行状态失败: "+err.Error(), true)
					a.logAction(logging.LevelError, "model.batch_toggle", "批量更新模型放行状态失败", "", map[string]string{
						"count":   strconv.Itoa(len(selectedIDs)),
						"enabled": strconv.FormatBool(nextEnabled),
					}, err.Error())
				} else {
					a.modelSelected = make(map[string]bool)
					msg := fmt.Sprintf("已批量禁用 %d 款模型", updated)
					if nextEnabled {
						msg = fmt.Sprintf("已批量放行 %d 款模型", updated)
					}
					a.setTabNotice(tabModels, msg, false)
					a.logAction(logging.LevelInfo, "model.batch_toggle", msg, "", map[string]string{
						"count":   strconv.Itoa(updated),
						"enabled": strconv.FormatBool(nextEnabled),
					}, "")
				}
			}

			batchLabel := "批量删除"
			if len(selectedIDs) > 0 {
				batchLabel = fmt.Sprintf("批量删除 (%d)", len(selectedIDs))
			}
			if dangerActionButton(c, t, "model-batch-del", batchLabel, len(selectedIDs) == 0).Clicked() {
				removed, err := a.catalog.RemoveMany(selectedIDs)
				if err != nil {
					a.setTabNotice(tabModels, "批量删除失败: "+err.Error(), true)
					a.logAction(logging.LevelError, "model.batch_remove", "批量移除模型失败", "", map[string]string{
						"count": strconv.Itoa(len(selectedIDs)),
					}, err.Error())
				} else {
					a.modelSelected = make(map[string]bool)
					a.setTabNotice(tabModels, fmt.Sprintf("已批量移除 %d 款模型", removed), false)
					a.logAction(logging.LevelInfo, "model.batch_remove", "批量移除模型", "", map[string]string{
						"count": strconv.Itoa(removed),
					}, "")
				}
			}
		})

		ui.Scroll(c.Key("model-scroll")).Grow(1).Children(func() {
			ui.Column(c).Gap(6).Padding(0, scrollTrackGutter, 6, 0).Children(func() {
				for _, item := range filtered {
					item := item
					borderCol := t.Border
					if item.Enabled {
						borderCol = t.Accent
					}
					ui.Row(c.Key("mrow-"+item.ID)).Padding(10).Gap(10).Border(1, borderCol).Radius(8).AlignItems(ui.Center).Children(func() {
						checked := a.modelSelected[item.ID]
						if ui.Checkbox(c.Key("msel-"+item.ID), &checked, "").Changed() {
							if a.modelSelected == nil {
								a.modelSelected = make(map[string]bool)
							}
							if checked {
								a.modelSelected[item.ID] = true
							} else {
								delete(a.modelSelected, item.ID)
							}
						}
						ui.Column(c).Grow(1).Gap(4).Children(func() {
							label := item.Name
							if label == "" {
								label = item.ID
							}
							ui.Text(c, label).FontSize(13).Bold()
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								ui.Text(c, item.ID).FontSize(11).TextColor(t.TextMuted)
								if ui.Button(c.Key("mcopy-"+item.ID), "复制 ID").Padding(2, 8).FontSize(11).Clicked() {
									a.writeClipboard(item.ID)
									a.setTabNotice(tabModels, "已复制模型 ID: "+item.ID, false)
								}
							})
						})
						enabled := item.Enabled
						if allowSwitchControl(c, t, "msw-"+item.ID, &enabled) {
							if err := a.catalog.SetEnabled(item.ID, enabled); err != nil {
								a.setTabNotice(tabModels, "保存放行状态失败: "+err.Error(), true)
								a.logAction(logging.LevelError, "model.toggle", "更新模型放行状态失败", item.ID, map[string]string{"enabled": strconv.FormatBool(enabled)}, err.Error())
							} else {
								a.logAction(logging.LevelInfo, "model.toggle", "更新模型放行状态", item.ID, map[string]string{"enabled": strconv.FormatBool(enabled)}, "")
							}
						}
					})
				}
			})
		})
	})

	a.viewModelPickerModal(c, t, cfg.Models)
}

func modelMatchesFilter(m models.ModelEntry, q string) bool {
	return strings.Contains(strings.ToLower(m.ID), q) || strings.Contains(strings.ToLower(m.Name), q)
}

func allowSwitchControl(c *ui.Context, t *ui.Theme, key string, enabled *bool) bool {
	label := "未放行"
	labelCol := t.TextMuted
	if *enabled {
		label = "已放行"
		labelCol = t.Accent
	}
	var changed bool
	ui.Row(c.Key(key + "-wrap")).
		Height(28).
		Gap(6).
		AlignItems(ui.Center).
		Children(func() {
			ui.Text(c, label).FontSize(12).TextColor(labelCol)
			if ui.Switch(c.Key(key), enabled).Changed() {
				changed = true
			}
		})
	return changed
}

func neutralActionButton(c *ui.Context, t *ui.Theme, key, label string, disabled bool) ui.Element {
	return styledActionButton(c, t, key, label, disabled,
		t.Surface, t.SurfaceHover, t.SurfacePressed, t.Border, t.Text)
}

func accentActionButton(c *ui.Context, t *ui.Theme, key, label string, disabled bool) ui.Element {
	return styledActionButton(c, t, key, label, disabled,
		t.Accent.Mix(t.Background, 0.90),
		t.Accent.Mix(t.Background, 0.82),
		t.Accent.Mix(t.Background, 0.72),
		t.Accent.Mix(t.Background, 0.45),
		t.Accent)
}

func dangerActionButton(c *ui.Context, t *ui.Theme, key, label string, disabled bool) ui.Element {
	return styledActionButton(c, t, key, label, disabled,
		t.Danger.Mix(t.Background, 0.90),
		t.Danger.Mix(t.Background, 0.82),
		t.Danger.Mix(t.Background, 0.72),
		t.Danger.Mix(t.Background, 0.55),
		t.Danger)
}

func styledActionButton(c *ui.Context, t *ui.Theme, key, label string, disabled bool, baseBg, hoverBg, pressedBg, borderCol, fgCol ui.Color) ui.Element {
	b := ui.ButtonBase(c.Key(key)).
		Height(28).
		Padding(0, 10).
		Radius(t.Radius).
		AlignItems(ui.Center).
		Justify(ui.Center).
		Cursor(ui.CursorPointer).
		Disabled(disabled)
	bg, border, fg := baseBg, borderCol, fgCol
	if disabled {
		bg = t.Surface
		border = t.Border
		fg = t.TextMuted
	} else if b.Pressed() {
		bg = pressedBg
	} else if b.Hovered() {
		bg = hoverBg
	}
	return b.Background(bg).Border(1, border).Children(func() {
		ui.Text(c, label).FontSize(12).TextColor(fg)
	})
}

func (a *GatewayApp) viewAccountsTab(c *ui.Context, t *ui.Theme, activeID string, list []accounts.Account) {
	a.mu.RLock()
	oauthBusy := a.oauthBusy
	quotas := make(map[string]cc.QuotaInfo, len(a.quotas))
	for k, v := range a.quotas {
		quotas[k] = v
	}
	loading := make(map[string]bool, len(a.quotaLoading))
	for k, v := range a.quotaLoading {
		loading[k] = v
	}
	syncErrors := make(map[string]string, len(a.quotaSyncErr))
	for k, v := range a.quotaSyncErr {
		syncErrors[k] = v
	}
	a.mu.RUnlock()

	ui.Column(c).Grow(1).Gap(10).Children(func() {
		ui.Column(c).Gap(10).Padding(0, scrollTrackGutter, 0, 0).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				if oauthBusy {
					if ui.Button(c, "取消 OAuth 登录").Clicked() {
						a.cancelOAuth()
					}
				} else {
					if ui.PrimaryButton(c, "+ 浏览器 OAuth 登录").Clicked() {
						a.startOAuth()
					}
				}
				if ui.Button(c, "手动导入 API Key").Clicked() {
					a.showManualAccount = !a.showManualAccount
				}
				ui.Spacer(c)
				if ui.Button(c, "刷新全部配额").Disabled(len(list) == 0).Clicked() {
					a.refreshAllQuotasManual()
				}
			})

			if a.showManualAccount {
				ui.Row(c).Padding(10).Gap(8).Border(1, t.Border).Radius(8).AlignItems(ui.Center).Children(func() {
					ui.TextInput(c.Key("mname"), &a.manualName).Width(160).Placeholder("备注名称（可选）")
					ui.TextInput(c.Key("mkey"), &a.manualAPIKey).Grow(1).Password().Placeholder("粘贴 Command Code API Key")
					if ui.PrimaryButton(c, "添加").Disabled(strings.TrimSpace(a.manualAPIKey) == "").Clicked() {
						acc := accounts.Account{
							UserName: strings.TrimSpace(a.manualName),
							APIKey:   strings.TrimSpace(a.manualAPIKey),
						}
						targetName := acc.UserName
						if targetName == "" {
							targetName = "未命名账号"
						}
						if err := a.store.Upsert(acc, true); err != nil {
							a.setTabNotice(tabAccounts, "添加失败: "+err.Error(), true)
							a.logAction(logging.LevelError, "account.import", "手动导入账号失败", targetName, nil, err.Error())
						} else {
							a.manualName = ""
							a.manualAPIKey = ""
							a.showManualAccount = false
							a.setTabNotice(tabAccounts, "已添加并切换至新账号", false)
							a.logAction(logging.LevelInfo, "account.import", "手动导入并启用账号", targetName, nil, "")
							a.maybeRefreshAllQuotas("手动导入", true)
						}
					}
				})
			}
		})

		if len(list) == 0 {
			ui.Column(c).Grow(1).Center().Gap(8).Padding(0, scrollTrackGutter, 0, 0).Children(func() {
				ui.Text(c, "暂无 Command Code 账号").FontSize(15).Bold()
				ui.Text(c, "点击上方「浏览器 OAuth 登录」或「手动导入 API Key」即可开始转发").FontSize(12).TextColor(t.TextMuted)
			})
			return
		}

		ui.Scroll(c.Key("acc-scroll")).Grow(1).Children(func() {
			ui.Column(c).Gap(8).Padding(0, scrollTrackGutter, 6, 0).Children(func() {
				for _, acc := range list {
					acc := acc
					isActive := acc.UserID == activeID
					title := acc.UserName
					if title == "" {
						title = acc.Email
					}
					if title == "" {
						title = acc.UserID
					}

					borderCol := t.Border
					if isActive {
						borderCol = t.Accent
					}
					card := ui.Column(c.Key("acc-"+acc.UserID)).Padding(12, 14).Gap(10).Border(1, borderCol).Radius(8)
					if isActive {
						// 当前激活卡片使用淡主色底纹强化视觉区分
						card.Background(t.Accent.Mix(t.Background, 0.94))
					}
					card.Children(func() {
						// 头部第一行：账号名称与紧凑操作按钮
						ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
							ui.Text(c, title).FontSize(15).Bold()
							ui.Spacer(c)
							if !isActive {
								if ui.PrimaryButton(c.Key("use-"+acc.UserID), "设为当前").Height(24).Padding(0, 10).FontSize(12).Clicked() {
									if err := a.store.SetActive(acc.UserID); err != nil {
										a.setTabNotice(tabAccounts, "切换失败: "+err.Error(), true)
										a.logAction(logging.LevelError, "account.switch", "切换当前账号失败", title, nil, err.Error())
									} else {
										a.setTabNotice(tabAccounts, "已切换当前账号为 "+title, false)
										a.logAction(logging.LevelInfo, "account.switch", "切换当前账号", title, nil, "")
										a.syncTrayLabel()
									}
								}
							}
							if ui.Button(c.Key("q-"+acc.UserID), "刷新配额").Height(24).Padding(0, 10).FontSize(12).Disabled(loading[acc.UserID]).Clicked() {
								a.refreshSingleQuotaManual(acc)
							}
							if ui.Button(c.Key("del-"+acc.UserID), "删除").Height(24).Padding(0, 10).FontSize(12).Clicked() {
								if err := a.store.Remove(acc.UserID); err != nil {
									a.setTabNotice(tabAccounts, "移除失败: "+err.Error(), true)
									a.logAction(logging.LevelError, "account.remove", "移除账号失败", title, nil, err.Error())
								} else {
									a.setTabNotice(tabAccounts, "已移除账号 "+title, false)
									a.logAction(logging.LevelInfo, "account.remove", "移除账号", title, nil, "")
									a.syncTrayLabel()
								}
							}
						})

						// 头部第二行：左侧统一 12px 量级的邮箱与状态徽章，右侧展示更新时间与静默刷新/失败提示
						q, hasQuota := quotas[acc.UserID]
						isLoading := loading[acc.UserID]
						syncErr := syncErrors[acc.UserID]
						hasEmail := acc.Email != "" && acc.Email != title
						hasPlan := hasQuota && q.Error == "" && q.Plan != ""
						hasTime := hasQuota && q.Error == "" && !q.UpdatedAt.IsZero()
						statusText, statusCol := formatAccountSyncStatus(t, isLoading, hasQuota, hasTime, q.UpdatedAt, syncErr)
						if hasEmail || hasPlan || isActive || statusText != "" {
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								if hasEmail || hasPlan || isActive {
									ui.Row(c).Wrap().GapX(6).GapY(4).AlignItems(ui.Center).Children(func() {
										if hasEmail {
											ui.Text(c, acc.Email).FontSize(12).TextColor(t.TextMuted)
										}
										if hasEmail && (hasPlan || isActive) {
											ui.Text(c, "·").FontSize(12).TextColor(t.TextMuted)
										}
										if hasPlan {
											pillBadge(c, q.Plan, t.Accent)
										}
										if isActive {
											pillBadge(c, "当前使用", t.Success)
										}
									})
								}
								if statusText != "" {
									ui.Spacer(c)
									ui.Text(c, statusText).FontSize(11).TextColor(statusCol)
								}
							})
						}

						ui.Divider(c)

						// 已有历史数据时静默刷新，保持三列进度条不闪烁消失。
						if !hasQuota && isLoading {
							ui.Text(c, "正在查询配额与订阅信息...").FontSize(12).TextColor(t.TextMuted)
						} else if hasQuota {
							if q.Error != "" {
								ui.Text(c, q.Error).FontSize(12).TextColor(t.Danger)
							} else if q.HasMonthly || q.HasFiveHour || q.HasWeekly {
								viewAccountQuotaColumns(c, t, acc.UserID, q)
							} else {
								summary := q.LimitSummary
								if q.Plan != "" && !strings.Contains(summary, q.Plan) {
									summary = q.Plan + " · " + summary
								}
								ui.Text(c, summary).FontSize(12).TextColor(t.TextMuted)
								if q.HasRatio {
									ui.Progress(c.Key("bar-"+acc.UserID), q.Ratio).Height(6)
								}
							}
						} else {
							ui.Text(c, "点击「刷新配额」获取最新余额与套餐状态").FontSize(12).TextColor(t.TextMuted)
						}
					})
				}
			})
		})
	})
}

func formatAccountSyncStatus(t *ui.Theme, isLoading, hasQuota, hasTime bool, updatedAt time.Time, syncErr string) (string, ui.Color) {
	softGray := t.TextMuted.Mix(t.Background, 0.35)
	switch {
	case isLoading && hasQuota:
		return "刷新中...", softGray
	case syncErr != "" && hasTime:
		return "更新于 " + updatedAt.Format("15:04:05") + " · 刷新失败", t.Danger
	case syncErr != "":
		return "刷新失败", t.Danger
	case hasTime:
		return "更新于 " + updatedAt.Format("15:04:05"), softGray
	default:
		return "", softGray
	}
}

func viewAccountQuotaColumns(c *ui.Context, t *ui.Theme, userID string, q cc.QuotaInfo) {
	ui.Row(c).Gap(14).AlignItems(ui.Stretch).Children(func() {
		if q.HasMonthly {
			monthlyCap := q.MonthlyCap
			if monthlyCap <= 0 {
				monthlyCap = 10
			}
			pct := int(q.MonthlyRatio*100 + 0.5)
			danger := q.MonthlyCredits <= 0.15
			rightSub := formatWindowResetHint(q.MonthlyResetAt, danger, pct, "已耗尽", "", "按账单周期重置")
			quotaMiniColumn(
				c, t,
				"月配额",
				fmt.Sprintf("%d%%", pct),
				"mbar-"+userID,
				q.MonthlyRatio,
				fmt.Sprintf("%s / %s", formatQuotaDollar(q.MonthlyCredits), formatQuotaDollar(monthlyCap)),
				rightSub,
			)
		}
		if q.HasFiveHour {
			rem := q.FiveHourCap - q.FiveHourUsed
			if rem < 0 {
				rem = 0
			}
			pct := int(q.FiveHourRatio*100 + 0.5)
			rightSub := formatWindowResetHint(q.FiveHourResetAt, q.FiveHourExceeded, pct, "已超限", "未开始计时", "5h 滚动重置")
			quotaMiniColumn(
				c, t,
				"5 小时配额",
				fmt.Sprintf("%d%%", pct),
				"hbar-"+userID,
				q.FiveHourRatio,
				fmt.Sprintf("%s / %s", formatQuotaDollar(rem), formatQuotaDollar(q.FiveHourCap)),
				rightSub,
			)
		}
		if q.HasWeekly {
			rem := q.WeeklyCap - q.WeeklyUsed
			if rem < 0 {
				rem = 0
			}
			pct := int(q.WeeklyRatio*100 + 0.5)
			rightSub := formatWindowResetHint(q.WeeklyResetAt, q.WeeklyExceeded, pct, "已超限", "未开始计时", "7天滚动重置")
			quotaMiniColumn(
				c, t,
				"周配额",
				fmt.Sprintf("%d%%", pct),
				"wbar-"+userID,
				q.WeeklyRatio,
				fmt.Sprintf("%s / %s", formatQuotaDollar(rem), formatQuotaDollar(q.WeeklyCap)),
				rightSub,
			)
		}
	})
}

func formatWindowResetHint(resetAtMs int64, danger bool, pct int, dangerText, idleText, rollingText string) string {
	if s := formatResetCountdown(resetAtMs); s != "" {
		return s
	}
	if danger && dangerText != "" {
		return dangerText
	}
	if pct >= 100 && idleText != "" {
		return idleText
	}
	return rollingText
}

func quotaMiniColumn(c *ui.Context, t *ui.Theme, label, metric, barKey string, ratio float64, leftSub, rightSub string) {
	// 刷新提示统一弱化为淡灰色，保持三列视觉一致。
	rightCol := t.TextMuted.Mix(t.Background, 0.35)
	ui.Column(c).Grow(1).Basis(0).Gap(5).Children(func() {
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, label).FontSize(12).TextColor(t.TextMuted)
			ui.Spacer(c)
			ui.Text(c, metric).FontSize(12).Bold()
		})
		ui.Progress(c.Key(barKey), ratio).Height(6)
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, leftSub).FontSize(11).TextColor(t.TextMuted)
			if rightSub != "" {
				ui.Spacer(c)
				ui.Text(c, rightSub).FontSize(11).TextColor(rightCol)
			}
		})
	})
}

func formatQuotaDollar(v float64) string {
	if v < 0 {
		v = 0
	}
	s := strconv.FormatFloat(v, 'f', 2, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return "$" + s
}

func formatResetCountdown(resetAtMs int64) string {
	if resetAtMs <= 0 {
		return ""
	}
	diff := time.Until(time.UnixMilli(resetAtMs))
	if diff <= 0 {
		return "已重置"
	}
	mins := int(diff.Minutes())
	hrs := mins / 60
	days := hrs / 24
	if days > 0 {
		return fmt.Sprintf("%d 天 %d 小时后重置", days, hrs%24)
	}
	if hrs > 0 {
		if mins%60 == 0 {
			return fmt.Sprintf("%dh后重置", hrs)
		}
		return fmt.Sprintf("%dh %dm后重置", hrs, mins%60)
	}
	return fmt.Sprintf("%dm后重置", mins)
}

