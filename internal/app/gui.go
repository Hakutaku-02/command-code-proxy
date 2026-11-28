// Package app 集成桌面端界面、系统托盘、模型双配置管理与本地代理生命周期控制。
package app

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"cmdc-proxy/internal/accounts"
	"cmdc-proxy/internal/cc"
	"cmdc-proxy/internal/config"
	"cmdc-proxy/internal/models"
	"cmdc-proxy/internal/proxy"
	"cmdc-proxy/internal/stats"
)

// GatewayApp 持有桌面窗口、托盘、配置、模型目录、账号与代理服务运行时状态。
type GatewayApp struct {
	configDir  string
	store      *accounts.Store
	client     *cc.Client
	catalog    *models.Manager
	statsStore *stats.Store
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
	modelCacheRefreshing bool
	pickerCache          models.CatalogCache
	pickerErr            string
	oauthSess            *cc.OAuthSession
	oauthBusy            bool
	notice               string
	noticeErr            bool

	// 以下 UI 输入控件状态仅在主线程 view() 内读写。
	tab               int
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

	// 数据可视化页状态与聚合结果缓存（仅主线程 view() 读写）。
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

	// 测试可注入的剪贴板写入钩子；为空时使用系统原生剪贴板。
	clipboardWriter func(string)
}

// Run 初始化配置、账号存储、模型目录与本地代理并启动 mygo 主事件循环。
func Run() error {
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

	cliVer := cc.DetectCLIVersion(cfg.CommandCodeVersion)
	cfg.CommandCodeVersion = cliVer
	client := cc.NewClient(cliVer)

	catalog, err := models.NewManager(cfgDir, client.HTTP, cc.DefaultBaseURL)
	if err != nil {
		return fmt.Errorf("初始化模型目录失败: %w", err)
	}
	statsStore, err := stats.NewStore(cfgDir)
	if err != nil {
		log.Printf("加载历史统计失败，将从空统计起步: %v", err)
		statsStore, _ = stats.NewStore("")
	}

	app := &GatewayApp{
		configDir:    cfgDir,
		store:        store,
		client:       client,
		catalog:      catalog,
		statsStore:   statsStore,
		cfg:          cfg,
		quotas:       make(map[string]cc.QuotaInfo),
		quotaLoading: make(map[string]bool),
		portInput:    strconv.Itoa(cfg.Port),
		hostInput:    cfg.ListenHost,
	}
	app.srv = proxy.NewServer(store, client, catalog, cfg, app.onServiceUpdate)
	app.srv.SetStatsStore(statsStore)
	if statsStore != nil {
		statsStore.SetOnChange(app.onStatsUpdate)
	}
	if logDir, err := config.ResolveLogDir(); err != nil {
		msg := fmt.Sprintf("解析日志目录失败，将仅保留内存日志: %v", err)
		log.Print(msg)
		bootWarnings = append(bootWarnings, msg)
	} else if err := app.srv.EnableFileLogging(logDir); err != nil {
		msg := fmt.Sprintf("初始化磁盘日志失败 (%s): %v", logDir, err)
		log.Print(msg)
		bootWarnings = append(bootWarnings, msg)
	}
	for _, w := range bootWarnings {
		app.srv.RecordSystemLog("startup", 500, w)
	}

	mygo.App.SetName("CMDC Proxy")
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		app.quitting = true
		app.cancelOAuth()
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.srv.Stop(stopCtx)
		_ = app.srv.CloseLogger()
	})
	mygo.App.WhenReady(app.ready)
	return mygo.App.Run()
}

func (a *GatewayApp) ready() {
	startHidden := os.Getenv("CMDC_PROXY_START_HIDDEN") == "1"
	a.win = mygo.NewWindow(mygo.WindowOptions{
		Title:     "Command Code 本地网关",
		Width:     980,
		Height:    700,
		MinWidth:  740,
		MinHeight: 540,
		Hidden:    startHidden,
		Content:   ui.View(a.view),
	})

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
		Icon:    buildTrayIconPNG(),
		ToolTip: "Command Code 本地网关",
		Menu:    menu,
	})
	if err != nil {
		msg := fmt.Sprintf("初始化系统托盘失败: %v", err)
		log.Print(msg)
		a.srv.RecordSystemLog("tray", 500, msg)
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
	if active, err := a.store.Active(); err == nil {
		a.refreshQuotaAsync(active)
	}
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

func (a *GatewayApp) syncTrayLabel() {
	stats, _ := a.srv.Snapshot()
	if a.toggleMI != nil {
		if stats.Running {
			a.toggleMI.SetLabel("停止代理")
		} else {
			a.toggleMI.SetLabel("启动代理")
		}
	}
	if a.tray != nil {
		if stats.Running {
			a.tray.SetToolTip("CMDC 网关运行中: " + a.baseURL())
		} else {
			a.tray.SetToolTip("CMDC 网关已停止")
		}
	}
}

func (a *GatewayApp) showWindow() {
	if a.win != nil {
		a.win.Show()
		a.win.Invalidate()
	}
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
	a.setNotice("已复制接口地址: "+u, false)
}

func (a *GatewayApp) setNotice(msg string, isErr bool) {
	a.mu.Lock()
	a.notice = msg
	a.noticeErr = isErr
	a.mu.Unlock()
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *GatewayApp) startProxy() {
	if err := a.srv.Start(); err != nil {
		a.setNotice("启动代理失败: "+err.Error(), true)
		return
	}
	a.setNotice("代理已在 "+a.baseURL()+" 持续监听", false)
}

func (a *GatewayApp) stopProxy() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.srv.Stop(ctx); err != nil {
		a.setNotice("停止代理出错: "+err.Error(), true)
		return
	}
	a.setNotice("本地代理已停止", false)
}

func (a *GatewayApp) toggleProxy() {
	stats, _ := a.srv.Snapshot()
	if stats.Running {
		a.stopProxy()
	} else {
		a.startProxy()
	}
}

func (a *GatewayApp) applyNetworkConfig() {
	port, err := strconv.Atoi(strings.TrimSpace(a.portInput))
	if err != nil || port <= 0 || port > 65535 {
		a.setNotice("端口必须在 1 到 65535 之间", true)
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

	if err := config.Save(a.configDir, cfg); err != nil {
		a.setNotice("保存配置失败: "+err.Error(), true)
		return
	}
	a.srv.UpdateConfig(cfg)

	stats, _ := a.srv.Snapshot()
	if stats.Running {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = a.srv.Stop(cancelCtxWrap(ctx, cancel))
		a.startProxy()
		return
	}
	a.setNotice("网络设置已保存", false)
}

func cancelCtxWrap(ctx context.Context, cancel context.CancelFunc) context.Context {
	go func() {
		<-ctx.Done()
		cancel()
	}()
	return ctx
}

func (a *GatewayApp) saveConfigField() {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	if err := config.Save(a.configDir, cfg); err != nil {
		a.setNotice("保存配置失败: "+err.Error(), true)
		return
	}
	a.srv.UpdateConfig(cfg)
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
		a.setNotice("发起 OAuth 登录失败: "+err.Error(), true)
		return
	}
	a.oauthSess = sess
	a.oauthBusy = true
	a.mu.Unlock()

	if err := mygo.Shell.OpenExternal(sess.AuthURL); err != nil {
		a.setNotice("打开浏览器失败，请检查默认浏览器设置: "+err.Error(), true)
	} else {
		a.setNotice("已打开浏览器登录页，请完成授权...", false)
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
			a.setNotice("登录未完成: "+err.Error(), true)
			return
		}
		acc := accounts.Account{
			UserID:     res.UserID,
			UserName:   res.UserName,
			Email:      res.Email,
			APIKey:     res.APIKey,
			BoundToken: res.BoundToken,
		}
		if err := a.store.Upsert(acc, true); err != nil {
			a.setNotice("保存登录账号失败: "+err.Error(), true)
			return
		}
		name := acc.UserName
		if name == "" {
			name = acc.Email
		}
		a.setNotice("已添加并启用账号: "+name, false)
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
	}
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

	go func() {
		info := a.client.FetchQuota(context.Background(), acc.APIKey)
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
		a.mu.Lock()
		delete(a.quotaLoading, acc.UserID)
		a.quotas[acc.UserID] = info
		a.mu.Unlock()
		if a.win != nil {
			a.win.Invalidate()
		}
	}()
}

func (a *GatewayApp) refreshAllQuotas() {
	_, list := a.store.Snapshot()
	for _, acc := range list {
		a.refreshQuotaAsync(acc)
	}
}

func (a *GatewayApp) view(c *ui.Context) {
	t := c.Theme()
	stats, logs := a.srv.Snapshot()
	activeID, accList := a.store.Snapshot()
	var activeAcc accounts.Account
	for _, item := range accList {
		if item.UserID == activeID {
			activeAcc = item
			break
		}
	}

	ui.Column(c).Fill().Padding(18).Gap(12).Children(func() {
		a.viewHeader(c, t, stats, activeAcc)

		a.mu.RLock()
		notice, noticeErr := a.notice, a.noticeErr
		a.mu.RUnlock()
		if notice != "" {
			col := t.Accent
			if noticeErr {
				col = t.Danger
			}
			ui.Text(c, notice).FontSize(12).TextColor(col)
		}

		ui.Tabs(c, &a.tab, "概览与设置", "数据统计", "模型配置", "账号与配额", "请求日志")
		ui.Divider(c)

		switch a.tab {
		case 0:
			a.viewOverviewTab(c, t)
		case 1:
			a.viewStatsTab(c, t)
		case 2:
			a.viewModelsTab(c, t)
		case 3:
			a.viewAccountsTab(c, t, activeID, accList)
		default:
			a.viewLogsTab(c, t, logs)
		}
	})
}

func (a *GatewayApp) viewHeader(c *ui.Context, t *ui.Theme, stats proxy.Stats, active accounts.Account) {
	ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).Gap(4).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "Command Code 本地网关").FontSize(19).Bold()
				if stats.Running {
					ui.Badge(c, "运行中 · "+a.baseURL()).TextColor(t.Success)
				} else {
					ui.Badge(c, "已停止").TextColor(t.TextMuted)
				}
			})
			accText := "未选择账号（请前往账号页登录）"
			if active.UserID != "" {
				label := active.UserName
				if label == "" {
					label = active.Email
				}
				if label == "" {
					label = active.UserID
				}
				accText = "当前账号: " + label
			}
			ui.Text(c, accText).FontSize(12).TextColor(t.TextMuted)
		})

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
}

func (a *GatewayApp) viewOverviewTab(c *ui.Context, t *ui.Theme) {
	ov := a.currentOverviewSummary()
	enabledCnt, totalCnt := a.catalog.AllowedCount()
	rangeLabel := "近 24 小时"
	if ov.Range == stats.Overview7Days {
		rangeLabel = "近 7 天"
	}

	ui.Scroll(c.Key("overview-scroll")).Grow(1).Children(func() {
		ui.Column(c).Gap(10).Padding(0, 4, 6, 0).Children(func() {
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
								a.saveConfigField()
							}
							ui.Text(c, "启动时自动开启代理").FontSize(12).Shrink(0)
						})
						ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
							v := closeTray
							if ui.Switch(c.Key("closetray"), &v).Changed() {
								a.mu.Lock()
								a.cfg.CloseToTray = v
								a.mu.Unlock()
								a.saveConfigField()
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
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			if ui.PrimaryButton(c, "拉取模型列表").Clicked() {
				a.openModelPicker()
			}
			if ui.Button(c, "回退到上次配置").Disabled(!hasPrev).Clicked() {
				if err := a.catalog.RestorePrevious(); err != nil {
					a.setNotice("回退失败: "+err.Error(), true)
				} else {
					a.setNotice("已恢复为上一次保存的模型配置", false)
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

		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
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
					a.setNotice("批量更新放行状态失败: "+err.Error(), true)
				} else {
					a.modelSelected = make(map[string]bool)
					if nextEnabled {
						a.setNotice(fmt.Sprintf("已批量放行 %d 款模型", updated), false)
					} else {
						a.setNotice(fmt.Sprintf("已批量禁用 %d 款模型", updated), false)
					}
				}
			}

			batchLabel := "批量删除"
			if len(selectedIDs) > 0 {
				batchLabel = fmt.Sprintf("批量删除 (%d)", len(selectedIDs))
			}
			if dangerActionButton(c, t, "model-batch-del", batchLabel, len(selectedIDs) == 0).Clicked() {
				removed, err := a.catalog.RemoveMany(selectedIDs)
				if err != nil {
					a.setNotice("批量删除失败: "+err.Error(), true)
				} else {
					a.modelSelected = make(map[string]bool)
					a.setNotice(fmt.Sprintf("已批量移除 %d 款模型", removed), false)
				}
			}
		})

		ui.Scroll(c.Key("model-scroll")).Grow(1).Children(func() {
			ui.Column(c).Gap(6).Children(func() {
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
							displayName := item.Name
							if displayName == "" {
								displayName = item.ID
							}
							ui.Text(c, displayName).FontSize(13).Bold()
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								ui.Text(c, item.ID).FontSize(11).TextColor(t.TextMuted)
								if ui.Button(c.Key("mcopy-"+item.ID), "复制 ID").Padding(2, 8).FontSize(11).Clicked() {
									a.writeClipboard(item.ID)
									a.setNotice("已复制模型 ID: "+item.ID, false)
								}
							})
						})
						enabled := item.Enabled
						if allowSwitchControl(c, t, "msw-"+item.ID, &enabled) {
							if err := a.catalog.SetEnabled(item.ID, enabled); err != nil {
								a.setNotice("保存放行状态失败: "+err.Error(), true)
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
	a.mu.RUnlock()

	ui.Column(c).Grow(1).Gap(10).Children(func() {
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
				a.refreshAllQuotas()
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
					if err := a.store.Upsert(acc, true); err != nil {
						a.setNotice("添加失败: "+err.Error(), true)
					} else {
						a.manualName = ""
						a.manualAPIKey = ""
						a.showManualAccount = false
						a.setNotice("已添加并切换至新账号", false)
						a.refreshAllQuotas()
					}
				}
			})
		}

		if len(list) == 0 {
			ui.Column(c).Grow(1).Center().Gap(8).Children(func() {
				ui.Text(c, "暂无 Command Code 账号").FontSize(15).Bold()
				ui.Text(c, "点击上方「浏览器 OAuth 登录」或「手动导入 API Key」即可开始转发").FontSize(12).TextColor(t.TextMuted)
			})
			return
		}

		ui.Scroll(c.Key("acc-scroll")).Grow(1).Children(func() {
			ui.Column(c).Gap(8).Children(func() {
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
					ui.Column(c.Key("acc-"+acc.UserID)).Padding(12).Gap(8).Border(1, borderCol).Radius(8).Children(func() {
						ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
							ui.Text(c, title).FontSize(14).Bold()
							if acc.Email != "" && acc.Email != title {
								ui.Text(c, acc.Email).FontSize(12).TextColor(t.TextMuted)
							}
							if q, ok := quotas[acc.UserID]; ok && q.Error == "" && q.Plan != "" {
								ui.Badge(c, q.Plan).TextColor(t.Accent)
							}
							if isActive {
								ui.Badge(c, "当前使用").TextColor(t.Success)
							}
							ui.Spacer(c)
							if !isActive {
								if ui.PrimaryButton(c.Key("use-"+acc.UserID), "设为当前").Clicked() {
									if err := a.store.SetActive(acc.UserID); err != nil {
										a.setNotice("切换失败: "+err.Error(), true)
									} else {
										a.setNotice("已切换当前账号为 "+title, false)
										a.syncTrayLabel()
									}
								}
							}
							if ui.Button(c.Key("q-"+acc.UserID), "刷新配额").Disabled(loading[acc.UserID]).Clicked() {
								a.refreshQuotaAsync(acc)
							}
							if ui.Button(c.Key("del-"+acc.UserID), "删除").Clicked() {
								_ = a.store.Remove(acc.UserID)
								a.setNotice("已移除账号 "+title, false)
								a.syncTrayLabel()
							}
						})

						if loading[acc.UserID] {
							ui.Text(c, "正在查询配额与订阅信息...").FontSize(12).TextColor(t.TextMuted)
						} else if q, ok := quotas[acc.UserID]; ok {
							if q.Error != "" {
								ui.Text(c, q.Error).FontSize(12).TextColor(t.Danger)
							} else if q.HasMonthly || q.HasFiveHour || q.HasWeekly {
								ui.Column(c).Gap(6).Children(func() {
									if q.HasMonthly {
										monthlyCap := q.MonthlyCap
										if monthlyCap <= 0 {
											monthlyCap = 10
										}
										pct := int(q.MonthlyRatio*100 + 0.5)
										line := fmt.Sprintf("月度额度：剩余 $%.2f / $%.2f (%d%%)", q.MonthlyCredits, monthlyCap, pct)
										col := t.TextMuted
										if q.MonthlyCredits <= 0.15 {
											line += " · 已耗尽"
											col = t.Danger
										}
										ui.Text(c, line).FontSize(12).TextColor(col)
										ui.Progress(c.Key("mbar-"+acc.UserID), q.MonthlyRatio).Height(6)
									}
									if q.HasFiveHour {
										rem := q.FiveHourCap - q.FiveHourUsed
										if rem < 0 {
											rem = 0
										}
										pct := int(q.FiveHourRatio*100 + 0.5)
										line := fmt.Sprintf("5 小时配额：剩余 %.1f / 上限 %.1f (已用 %.1f · %d%%)", rem, q.FiveHourCap, q.FiveHourUsed, pct)
										col := t.TextMuted
										if q.FiveHourExceeded {
											line += " · 已超限"
											col = t.Danger
										}
										ui.Text(c, line).FontSize(12).TextColor(col)
										ui.Progress(c.Key("hbar-"+acc.UserID), q.FiveHourRatio).Height(6)
									}
									if q.HasWeekly {
										rem := q.WeeklyCap - q.WeeklyUsed
										if rem < 0 {
											rem = 0
										}
										pct := int(q.WeeklyRatio*100 + 0.5)
										line := fmt.Sprintf("周配额：剩余 %.1f / 上限 %.1f (已用 %.1f · %d%%)", rem, q.WeeklyCap, q.WeeklyUsed, pct)
										if q.WeeklyResetAt > 0 {
											line += " · " + formatResetCountdown(q.WeeklyResetAt)
										}
										col := t.TextMuted
										if q.WeeklyExceeded {
											col = t.Danger
										}
										ui.Text(c, line).FontSize(12).TextColor(col)
										ui.Progress(c.Key("wbar-"+acc.UserID), q.WeeklyRatio).Height(6)
									}
								})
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

func (a *GatewayApp) viewLogsTab(c *ui.Context, t *ui.Theme, logs []proxy.LogEntry) {
	ui.Column(c).Grow(1).Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Textf(c, "最近 %d 条记录", len(logs)).FontSize(13).TextColor(t.TextMuted)
			ui.Spacer(c)
			if ui.Button(c, "清空日志").Disabled(len(logs) == 0).Clicked() {
				a.srv.ClearLogs()
			}
		})

		if len(logs) == 0 {
			ui.Column(c).Grow(1).Center().Children(func() {
				ui.Text(c, "暂无请求日志").FontSize(14).TextColor(t.TextMuted)
			})
			return
		}

		ui.Scroll(c.Key("log-scroll")).Grow(1).Children(func() {
			ui.Column(c).Gap(6).Children(func() {
				for idx, entry := range logs {
					col := t.Text
					if entry.Error != "" || entry.Status >= 400 {
						col = t.Danger
					}
					line := fmt.Sprintf("[%s] %s %s  |  %s  |  %d (%dms)  |  in:%d out:%d",
						entry.Timestamp.Format("15:04:05"),
						entry.Method,
						entry.Path,
						entry.Model,
						entry.Status,
						entry.DurationMs,
						entry.InputTokens,
						entry.OutputTokens,
					)
					if entry.CacheReadTokens > 0 {
						line += fmt.Sprintf(" cached:%d", entry.CacheReadTokens)
					}
					if entry.RequestBytes > 0 {
						line += "  |  req:" + formatByteSize(entry.RequestBytes)
					}
					if entry.Error != "" {
						line += "  |  " + entry.Error
					}
					ui.Text(c.Key(fmt.Sprintf("log-%d", idx)), line).FontSize(12).TextColor(col)
				}
			})
		})
	})
}

func formatByteSize(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
	)
	switch {
	case n >= mb:
		return fmt.Sprintf("%.1fMB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1fKB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%dB", n)
	}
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
		return fmt.Sprintf("将在 %d 天 %d 小时后重置", days, hrs%24)
	}
	if hrs > 0 {
		return fmt.Sprintf("将在 %d 小时 %d 分钟后重置", hrs, mins%60)
	}
	return fmt.Sprintf("将在 %d 分钟后重置", mins)
}

func buildTrayIconPNG() []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	bg := color.NRGBA{R: 37, G: 99, B: 235, A: 255}
	fg := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	draw.Draw(img, image.Rect(2, 2, 30, 30), image.NewUniform(bg), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(8, 10, 24, 13), image.NewUniform(fg), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(8, 15, 20, 18), image.NewUniform(fg), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(8, 20, 24, 23), image.NewUniform(fg), image.Point{}, draw.Src)
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
