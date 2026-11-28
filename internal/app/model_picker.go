package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"

	"cmdc-proxy/internal/logging"
	"cmdc-proxy/internal/models"
)

func (a *GatewayApp) openModelPicker() {
	cache, err := a.catalog.LoadCachedCatalog()
	a.mu.Lock()
	a.pickerCache = cache
	if err != nil {
		a.pickerErr = err.Error()
	} else {
		a.pickerErr = ""
	}
	a.mu.Unlock()

	a.pickerFilter = ""
	a.pickerSelected = make(map[string]bool)
	a.showModelPicker = true
}

func (a *GatewayApp) refreshModelCacheAsync() {
	a.mu.Lock()
	if a.modelCacheRefreshing {
		a.mu.Unlock()
		return
	}
	a.modelCacheRefreshing = true
	a.pickerErr = ""
	a.mu.Unlock()
	if a.win != nil {
		a.win.Invalidate()
	}

	go func() {
		cache, err := a.catalog.RefreshCatalogCache(context.Background())
		a.mu.Lock()
		a.modelCacheRefreshing = false
		if err != nil {
			a.pickerErr = err.Error()
		} else {
			a.pickerCache = cache
			a.pickerErr = ""
		}
		a.mu.Unlock()
		if err != nil {
			a.logAction(logging.LevelError, "model.cache_refresh", "刷新官网模型缓存失败", "", nil, err.Error())
		} else {
			a.logAction(logging.LevelInfo, "model.cache_refresh", "刷新官网模型缓存", "", map[string]string{
				"count": strconv.Itoa(len(cache.Models)),
			}, "")
		}
		if a.win != nil {
			a.win.Invalidate()
		}
	}()
}

func (a *GatewayApp) viewModelPickerModal(c *ui.Context, t *ui.Theme, existing []models.ModelEntry) {
	if !a.showModelPicker {
		return
	}

	a.mu.RLock()
	refreshing := a.modelCacheRefreshing
	cache := a.pickerCache
	pickerErr := a.pickerErr
	a.mu.RUnlock()

	existingSet := make(map[string]bool, len(existing))
	for _, item := range existing {
		existingSet[strings.ToLower(item.ID)] = true
	}

	ui.Modal(c, &a.showModelPicker, func() {
		ui.Column(c).Width(640).Height(500).Gap(10).Children(func() {
			a.viewModelPickerHeader(c, t, cache, refreshing, pickerErr)
			ui.Divider(c)

			if len(cache.Models) == 0 {
				ui.Column(c).Grow(1).Center().Gap(8).Children(func() {
					ui.Text(c, "暂无模型").FontSize(15).Bold()
					ui.Text(c, "当前本地缓存中没有可用模型，点击右上角「从官网更新缓存」即可拉取").
						FontSize(12).TextColor(t.TextMuted)
				})
				a.viewModelPickerFooter(c, t, cache.Models, existingSet)
				return
			}

			a.viewModelPickerList(c, t, cache.Models, existingSet)
			a.viewModelPickerFooter(c, t, cache.Models, existingSet)
		})
	})
}

func (a *GatewayApp) viewModelPickerHeader(c *ui.Context, t *ui.Theme, cache models.CatalogCache, refreshing bool, pickerErr string) {
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).Gap(2).Children(func() {
			ui.Text(c, "添加放行模型").FontSize(15).Bold()
			if len(cache.Models) == 0 {
				ui.Text(c, "缓存状态：暂无缓存").FontSize(11).TextColor(t.TextMuted)
			} else {
				ui.Textf(c, "已缓存 %d 款模型 · 更新于 %s",
					len(cache.Models), cache.UpdatedAt.Local().Format("2006-01-02 15:04:05")).
					FontSize(11).TextColor(t.TextMuted)
			}
		})

		btnLabel := "从官网更新缓存"
		if refreshing {
			btnLabel = "正在更新..."
		}
		if ui.PrimaryButton(c.Key("picker-refresh"), btnLabel).Disabled(refreshing).Clicked() {
			a.refreshModelCacheAsync()
		}
	})

	if pickerErr != "" {
		ui.Text(c, pickerErr).FontSize(12).TextColor(t.Danger)
	}
}

func (a *GatewayApp) viewModelPickerList(c *ui.Context, t *ui.Theme, cached []models.ModelEntry, existingSet map[string]bool) {
	q := strings.ToLower(strings.TrimSpace(a.pickerFilter))
	filtered := make([]models.ModelEntry, 0, len(cached))
	for _, item := range cached {
		if q == "" || modelMatchesFilter(item, q) {
			filtered = append(filtered, item)
		}
	}

	availCount := 0
	allAvailSelected := true
	for _, item := range filtered {
		if existingSet[strings.ToLower(item.ID)] {
			continue
		}
		availCount++
		if !a.pickerSelected[item.ID] {
			allAvailSelected = false
		}
	}
	if availCount == 0 {
		allAvailSelected = false
	}

	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.TextInput(c.Key("picker-filter"), &a.pickerFilter).Grow(1).Placeholder("按模型名称或 ID 筛选...")
		toggleLabel := "全选未添加"
		if allAvailSelected {
			toggleLabel = "取消全选"
		}
		if neutralActionButton(c, t, "picker-sel-toggle", toggleLabel, availCount == 0).Clicked() {
			if allAvailSelected {
				for _, item := range filtered {
					if !existingSet[strings.ToLower(item.ID)] {
						delete(a.pickerSelected, item.ID)
					}
				}
			} else {
				if a.pickerSelected == nil {
					a.pickerSelected = make(map[string]bool)
				}
				for _, item := range filtered {
					if !existingSet[strings.ToLower(item.ID)] {
						a.pickerSelected[item.ID] = true
					}
				}
			}
		}
	})

	if len(filtered) == 0 {
		ui.Column(c).Grow(1).Center().Children(func() {
			ui.Text(c, "没有匹配筛选条件的模型").FontSize(13).TextColor(t.TextMuted)
		})
		return
	}

	ui.Scroll(c.Key("picker-scroll")).Grow(1).Children(func() {
		ui.Column(c).Gap(6).Padding(0, scrollTrackGutter, 6, 0).Children(func() {
			for _, item := range filtered {
				item := item
				added := existingSet[strings.ToLower(item.ID)]
				borderCol := t.Border
				checked := a.pickerSelected[item.ID]
				if added {
					checked = true
				} else if checked {
					borderCol = t.Accent
				}
				ui.Row(c.Key("prow-"+item.ID)).Padding(8, 10).Gap(10).Border(1, borderCol).Radius(6).AlignItems(ui.Center).Children(func() {
					if ui.Checkbox(c.Key("pchk-"+item.ID), &checked, "").Disabled(added).Changed() && !added {
						if a.pickerSelected == nil {
							a.pickerSelected = make(map[string]bool)
						}
						if checked {
							a.pickerSelected[item.ID] = true
						} else {
							delete(a.pickerSelected, item.ID)
						}
					}
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						name := item.Name
						if name == "" {
							name = item.ID
						}
						ui.Text(c, name).FontSize(13).Bold()
						ui.Text(c, item.ID).FontSize(11).TextColor(t.TextMuted)
					})
					if added {
						pillBadge(c, "已添加", t.Success)
					}
				})
			}
		})
	})
}

func (a *GatewayApp) viewModelPickerFooter(c *ui.Context, t *ui.Theme, cached []models.ModelEntry, existingSet map[string]bool) {
	selectedList := make([]models.ModelEntry, 0, len(a.pickerSelected))
	for _, item := range cached {
		if !existingSet[strings.ToLower(item.ID)] && a.pickerSelected[item.ID] {
			selectedList = append(selectedList, item)
		}
	}

	ui.Divider(c)
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Textf(c, "已选择 %d 款", len(selectedList)).FontSize(12).TextColor(t.TextMuted)
		ui.Spacer(c)
		if ui.Button(c.Key("picker-cancel"), "关闭").Clicked() {
			a.showModelPicker = false
		}
		confirmLabel := fmt.Sprintf("确认添加 (%d)", len(selectedList))
		if ui.PrimaryButton(c.Key("picker-confirm"), confirmLabel).Disabled(len(selectedList) == 0).Clicked() {
			added, err := a.catalog.AddModelsFromCache(selectedList)
			if err != nil {
				a.setTabNotice(tabModels, "添加模型失败: "+err.Error(), true)
				a.logAction(logging.LevelError, "model.add", "从缓存添加模型失败", "", map[string]string{
					"count": strconv.Itoa(len(selectedList)),
				}, err.Error())
				return
			}
			a.showModelPicker = false
			a.pickerSelected = nil
			a.setTabNotice(tabModels, fmt.Sprintf("已添加 %d 款模型（默认不放行）", added), false)
			a.logAction(logging.LevelInfo, "model.add", "从缓存添加模型", "", map[string]string{
				"count": strconv.Itoa(added),
			}, "")
		}
	})
}
