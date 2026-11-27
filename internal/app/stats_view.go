package app

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"cmdc-proxy/internal/stats"
)

func (a *GatewayApp) currentStatsSummary() stats.Summary {
	if a.statsStore == nil {
		return stats.Summary{}
	}
	events, ver := a.statsStore.Snapshot()
	now := time.Now()
	cacheKey := fmt.Sprintf("%d|%s|%d|%s", a.statsRangeIdx, a.statsProjectDir, a.statsProjectSort, now.Format("2006-01-02 15"))
	if a.cachedStatsVer == ver && a.cachedStatsKey == cacheKey {
		return a.cachedSummary
	}
	summary := stats.Aggregate(events, stats.Filter{
		Range:       stats.TimeRange(a.statsRangeIdx),
		ProjectDir:  a.statsProjectDir,
		ProjectSort: stats.ProjectSort(a.statsProjectSort),
		Now:         now,
	})
	a.cachedStatsVer = ver
	a.cachedStatsKey = cacheKey
	a.cachedSummary = summary
	return summary
}

func (a *GatewayApp) viewStatsTab(c *ui.Context, t *ui.Theme) {
	summary := a.currentStatsSummary()

	ui.Column(c).Grow(1).Gap(10).Children(func() {
		a.viewStatsToolbar(c, t, summary)

		if summary.TotalRequests == 0 && len(summary.ProjectOptions) == 0 {
			ui.Column(c).Grow(1).Center().Gap(8).Children(func() {
				ui.Text(c, "暂无经过网关的 AI 请求统计").FontSize(15).Bold()
				ui.Text(c, "开启代理并接入 "+a.baseURL()+" 后，将自动持久化记录每次请求的 Token、模型、耗时与项目归属").
					FontSize(12).TextColor(t.TextMuted)
			})
			return
		}

		ui.Scroll(c.Key("stats-scroll")).Grow(1).Children(func() {
			ui.Column(c).Gap(12).Padding(0, 4, 8, 0).Children(func() {
				a.viewStatsKPIs(c, t, summary)
				a.viewTokenTrendCard(c, t, summary)
				ui.Row(c).Gap(12).Children(func() {
					a.viewModelsBreakdownCard(c, t, summary)
					a.viewHealthCard(c, t, summary)
				})
				a.viewProjectsCard(c, t, summary)
			})
		})
	})
}

func (a *GatewayApp) viewStatsToolbar(c *ui.Context, t *ui.Theme, summary stats.Summary) {
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Segmented(c.Key("stats-range"), &a.statsRangeIdx, "今天", "近 7 天", "近 30 天", "全部")

		// 构建项目筛选选项（保持全部项目 + 按请求量排序的各项目）
		const allProjectsLabel = "全部项目"
		optLabels := []string{allProjectsLabel}
		dirByLabel := map[string]string{allProjectsLabel: ""}
		selectedLabel := allProjectsLabel
		for _, opt := range summary.ProjectOptions {
			lbl := fmt.Sprintf("%s (%d)", opt.Label, opt.Requests)
			if _, dup := dirByLabel[lbl]; dup {
				lbl = fmt.Sprintf("%s · %s (%d)", opt.Label, truncateMiddle(opt.WorkingDir, 22), opt.Requests)
			}
			optLabels = append(optLabels, lbl)
			dirByLabel[lbl] = opt.WorkingDir
			if strings.EqualFold(opt.WorkingDir, a.statsProjectDir) {
				selectedLabel = lbl
			}
		}

		if ui.Select(c.Key("stats-proj-select"), &selectedLabel, optLabels).Changed() {
			a.statsProjectDir = dirByLabel[selectedLabel]
		}
		if a.statsProjectDir != "" {
			if ui.Button(c.Key("stats-proj-clear"), "全部项目").Clicked() {
				a.statsProjectDir = ""
			}
		}

		ui.Spacer(c)

		if a.statsConfirmClear {
			ui.Text(c, "清空全部历史？").FontSize(12).TextColor(t.Danger)
			if ui.Button(c.Key("stats-clear-yes"), "确认清空").Clicked() {
				a.statsConfirmClear = false
				if a.statsStore != nil {
					if err := a.statsStore.Clear(); err != nil {
						a.setNotice("清空统计失败: "+err.Error(), true)
					} else {
						a.statsProjectDir = ""
						a.setNotice("已清空全部历史统计数据", false)
					}
				}
			}
			if ui.Button(c.Key("stats-clear-no"), "取消").Clicked() {
				a.statsConfirmClear = false
			}
		} else {
			hasData := summary.TotalRequests > 0 || len(summary.ProjectOptions) > 0
			if ui.Button(c.Key("stats-clear-ask"), "清空统计").Disabled(!hasData).Clicked() {
				a.statsConfirmClear = true
			}
		}
	})
}

func (a *GatewayApp) viewStatsKPIs(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Row(c).Gap(10).Children(func() {
		kpiSubCard(c, t, "请求总量",
			formatCompactInt(s.TotalRequests),
			fmt.Sprintf("成功 %d · 失败 %d · 成功率 %.1f%%", s.SuccessRequests, s.FailedRequests, s.SuccessRate*100),
			t.Accent)
		kpiSubCard(c, t, "Token 总消耗",
			formatCompactInt(s.TotalTokens),
			fmt.Sprintf("输入 %s · 输出 %s", formatCompactInt(s.InputTokens), formatCompactInt(s.OutputTokens)),
			t.Success)
		kpiSubCard(c, t, "缓存读取节省",
			formatCompactInt(s.CacheReadTokens),
			fmt.Sprintf("缓存命中率 %.1f%%", s.CacheHitRate*100),
			t.Warning)
		kpiSubCard(c, t, "平均响应耗时",
			formatMs(s.AvgDurationMs),
			fmt.Sprintf("P95 %dms · 工具调用 %d 次", s.P95DurationMs, s.TotalToolCalls),
			t.Text)
	})
}

func kpiSubCard(c *ui.Context, t *ui.Theme, title, value, sub string, valColor ui.Color) {
	ui.Column(c).Grow(1).Padding(11).Gap(4).Border(1, t.Border).Radius(8).Children(func() {
		ui.Text(c, title).FontSize(12).TextColor(t.TextMuted)
		ui.Text(c, value).FontSize(18).Bold().TextColor(valColor)
		ui.Text(c, sub).FontSize(11).TextColor(t.TextMuted)
	})
}

func (a *GatewayApp) viewTokenTrendCard(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Column(c).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "Token 消耗趋势").FontSize(14).Bold()
			ui.Spacer(c)
			legendDot(c, t, "输入", t.Accent)
			legendDot(c, t, "输出", t.Success)
			legendDot(c, t, "缓存读取", t.Warning)
		})

		if len(s.Buckets) == 0 {
			ui.Column(c).Height(160).Center().Children(func() {
				ui.Text(c, "当前筛选条件下暂无趋势数据").FontSize(12).TextColor(t.TextMuted)
			})
			return
		}

		chartBox := ui.Box(c.Key("stats-trend-chart")).Height(196)
		px, py, over := chartBox.PointerPosition()
		buckets := s.Buckets
		chartBox.Draw(func(p *ui.Painter, r ui.Rect) {
			drawTokenTrendChart(p, t, r, buckets, px, py, over)
		})
	})
}

func legendDot(c *ui.Context, t *ui.Theme, label string, col ui.Color) {
	ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
		ui.Box(c).Size(10, 10).Background(col).Radius(3)
		ui.Text(c, label).FontSize(11).TextColor(t.TextMuted)
	})
}

func drawTokenTrendChart(p *ui.Painter, t *ui.Theme, r ui.Rect, buckets []stats.TimeBucket, px, py float32, over bool) {
	if r.W <= 60 || r.H <= 50 || len(buckets) == 0 {
		return
	}
	const (
		padL float32 = 46
		padR float32 = 12
		padT float32 = 12
		padB float32 = 24
	)
	plot := ui.Rect{X: r.X + padL, Y: r.Y + padT, W: r.W - padL - padR, H: r.H - padT - padB}
	if plot.W <= 10 || plot.H <= 10 {
		return
	}

	var maxTok int64
	for _, b := range buckets {
		sum := b.InputTokens + b.OutputTokens + b.CacheReadTokens
		if sum > maxTok {
			maxTok = sum
		}
	}
	if maxTok == 0 {
		maxTok = 1
	}

	gridCol := t.Border.Mix(t.Background, 0.4)
	for step := 0; step <= 3; step++ {
		frac := float32(step) / 3.0
		y := plot.Y + plot.H - frac*plot.H
		p.Line(plot.X, y, plot.X+plot.W, y, 1, gridCol)
		val := int64(math.Round(float64(maxTok) * float64(frac)))
		p.Text(r.X+2, y-6, formatCompactInt(val), 10, t.TextMuted)
	}

	n := len(buckets)
	slotW := plot.W / float32(n)
	barW := min(max(slotW*0.56, 4), 28)
	hoverIdx := -1
	if over && px >= padL && px <= padL+plot.W && py >= 0 && py <= r.H {
		idx := int((px - padL) / slotW)
		if idx >= 0 && idx < n {
			hoverIdx = idx
		}
	}

	labelStep := 1
	if n > 18 {
		labelStep = 4
	} else if n > 10 {
		labelStep = 2
	}

	for i, b := range buckets {
		cx := plot.X + (float32(i)+0.5)*slotW
		if i == hoverIdx {
			p.Fill(ui.Rect{X: plot.X + float32(i)*slotW, Y: plot.Y, W: slotW, H: plot.H}, t.SurfaceHover, 4)
		}

		// 从底部往上堆叠：输入 -> 输出 -> 缓存读取
		curY := plot.Y + plot.H
		segments := []struct {
			val int64
			col ui.Color
		}{
			{b.InputTokens, t.Accent},
			{b.OutputTokens, t.Success},
			{b.CacheReadTokens, t.Warning},
		}
		for _, seg := range segments {
			if seg.val <= 0 {
				continue
			}
			h := float32(float64(seg.val) / float64(maxTok) * float64(plot.H))
			if h < 2 {
				h = 2
			}
			if curY-h < plot.Y {
				h = curY - plot.Y
			}
			curY -= h
			p.Fill(ui.Rect{X: cx - barW/2, Y: curY, W: barW, H: h}, seg.col, 2)
		}

		if i%labelStep == 0 || i == n-1 {
			lblX := cx - float32(len(b.Label))*2.7
			if lblX < plot.X {
				lblX = plot.X
			}
			p.Text(lblX, plot.Y+plot.H+6, b.Label, 10, t.TextMuted)
		}
	}

	if hoverIdx >= 0 {
		drawBucketTooltip(p, t, r, plot, buckets[hoverIdx], hoverIdx, slotW)
	}
}

func drawBucketTooltip(p *ui.Painter, t *ui.Theme, r, plot ui.Rect, b stats.TimeBucket, idx int, slotW float32) {
	const tipW, tipH float32 = 178, 78
	tx := plot.X + (float32(idx)+0.5)*slotW + 10
	if tx+tipW > r.X+r.W-4 {
		tx = plot.X + (float32(idx)+0.5)*slotW - tipW - 10
	}
	if tx < r.X+4 {
		tx = r.X + 4
	}
	ty := plot.Y + 4

	bgCol := t.Text
	fgCol := t.Background
	if t.Dark {
		bgCol = t.SurfaceHover
		fgCol = t.Text
	}
	p.Fill(ui.Rect{X: tx, Y: ty, W: tipW, H: tipH}, bgCol, 6)
	p.Stroke(ui.Rect{X: tx, Y: ty, W: tipW, H: tipH}, t.Border, 6, 1)
	p.Text(tx+8, ty+6, fmt.Sprintf("%s · %d 次请求", b.Label, b.Requests), 11, fgCol)
	p.Text(tx+8, ty+24, fmt.Sprintf("输入: %s", formatCompactInt(b.InputTokens)), 10, fgCol)
	p.Text(tx+8, ty+40, fmt.Sprintf("输出: %s", formatCompactInt(b.OutputTokens)), 10, fgCol)
	p.Text(tx+8, ty+56, fmt.Sprintf("缓存读取: %s", formatCompactInt(b.CacheReadTokens)), 10, fgCol)
}

func (a *GatewayApp) viewModelsBreakdownCard(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Column(c).Grow(1).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "模型用量排行").FontSize(14).Bold()
			ui.Spacer(c)
			ui.Textf(c, "共 %d 款模型", len(s.Models)).FontSize(11).TextColor(t.TextMuted)
		})

		if len(s.Models) == 0 {
			ui.Text(c, "当前筛选范围内无模型调用记录").FontSize(12).TextColor(t.TextMuted)
			return
		}

		limit := len(s.Models)
		if limit > 8 {
			limit = 8
		}
		maxModelTok := s.Models[0].TotalTokens
		if maxModelTok == 0 {
			maxModelTok = s.Models[0].Requests
		}

		for i := 0; i < limit; i++ {
			m := s.Models[i]
			ui.Column(c.Key(fmt.Sprintf("mstat-%d", i))).Gap(3).Children(func() {
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, m.Model).FontSize(12).Bold()
					ui.Spacer(c)
					ui.Textf(c, "%d 次 · %s (%.1f%%)", m.Requests, formatCompactInt(m.TotalTokens), m.Share*100).
						FontSize(11).TextColor(t.TextMuted)
				})
				barRatio := float64(0)
				if maxModelTok > 0 {
					num := m.TotalTokens
					if m.TotalTokens == 0 && s.TotalTokens == 0 {
						num = m.Requests
					}
					barRatio = float64(num) / float64(maxModelTok)
				}
				inRatio := float64(1)
				if m.TotalTokens > 0 {
					inRatio = float64(m.InputTokens) / float64(m.TotalTokens)
				}
				ui.Box(c.Key(fmt.Sprintf("mbar-%d", i))).Height(8).Draw(func(p *ui.Painter, r ui.Rect) {
					p.Fill(r, t.Surface, 4)
					fillW := r.W * float32(barRatio)
					if fillW <= 0 {
						return
					}
					if fillW < 4 {
						fillW = 4
					}
					inW := fillW * float32(inRatio)
					outW := fillW - inW
					if inW > 0 {
						p.Fill(ui.Rect{X: r.X, Y: r.Y, W: inW, H: r.H}, t.Accent, 4)
					}
					if outW > 0 {
						p.Fill(ui.Rect{X: r.X + inW, Y: r.Y, W: outW, H: r.H}, t.Success, 4)
					}
				})
			})
		}
		if len(s.Models) > limit {
			ui.Textf(c, "其余 %d 款模型已省略（仅展示 Top %d）", len(s.Models)-limit, limit).
				FontSize(11).TextColor(t.TextMuted)
		}
	})
}

func (a *GatewayApp) viewHealthCard(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Column(c).Width(330).Padding(12).Gap(10).Border(1, t.Border).Radius(8).Children(func() {
		ui.Text(c, "请求健康度与延迟").FontSize(14).Bold()

		ui.Row(c).Gap(14).AlignItems(ui.Center).Children(func() {
			ui.Box(c.Key("health-donut")).Size(86, 86).Draw(func(p *ui.Painter, r ui.Rect) {
				cx := r.X + r.W/2
				cy := r.Y + r.H/2
				rad := min(r.W, r.H)/2 - 8
				const strokeW float32 = 10

				var bg ui.Path
				bg.Circle(cx, cy, rad).Cap(ui.ButtCap)
				p.StrokePath(&bg, strokeW, t.Surface)

				if s.TotalRequests > 0 {
					sr := float32(s.SuccessRate)
					if sr > 0 {
						var okArc ui.Path
						okArc.Circle(cx, cy, rad).Cap(ui.ButtCap).Trim(0, sr)
						p.StrokePath(&okArc, strokeW, t.Success)
					}
					if sr < 1 {
						var errArc ui.Path
						errArc.Circle(cx, cy, rad).Cap(ui.ButtCap).Trim(sr, 1)
						p.StrokePath(&errArc, strokeW, t.Danger)
					}
				}
				pctText := fmt.Sprintf("%.0f%%", s.SuccessRate*100)
				p.Text(cx-float32(len(pctText))*4.2, cy-7, pctText, 13, t.Text)
			})

			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Textf(c, "成功 / 失败：%d / %d", s.SuccessRequests, s.FailedRequests).FontSize(12)
				ui.Textf(c, "流式占比：%.1f%% (%d 次)", s.StreamRate*100, s.StreamRequests).FontSize(12).TextColor(t.TextMuted)
				ui.Textf(c, "P50 耗时：%dms", s.P50DurationMs).FontSize(12).TextColor(t.TextMuted)
				ui.Textf(c, "P95 耗时：%dms", s.P95DurationMs).FontSize(12).TextColor(t.TextMuted)
			})
		})

		ui.Divider(c)
		ui.Text(c, "异常与状态分布").FontSize(12).Bold()
		if len(s.Errors) == 0 {
			ui.Text(c, "当前筛选范围内无异常请求").FontSize(12).TextColor(t.Success)
		} else {
			limit := len(s.Errors)
			if limit > 5 {
				limit = 5
			}
			for i := 0; i < limit; i++ {
				e := s.Errors[i]
				ui.Row(c.Key(fmt.Sprintf("errstat-%d", i))).AlignItems(ui.Center).Children(func() {
					ui.Text(c, e.Label).FontSize(12).TextColor(t.Danger)
					ui.Spacer(c)
					ui.Badge(c, fmt.Sprintf("%d 次", e.Count)).TextColor(t.Danger)
				})
			}
		}
	})
}

func (a *GatewayApp) viewProjectsCard(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Column(c).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "按项目统计（工作目录）").FontSize(14).Bold()
			ui.Text(c, "点击项目行可联动筛选全页视图").FontSize(11).TextColor(t.TextMuted)
			ui.Spacer(c)
			ui.Segmented(c.Key("proj-sort"), &a.statsProjectSort, "按 Token", "按请求数", "按平均耗时")
		})

		if len(s.Projects) == 0 {
			ui.Text(c, "当前筛选条件下暂无项目数据").FontSize(12).TextColor(t.TextMuted)
			return
		}

		maxVal := float64(0)
		for _, p := range s.Projects {
			v := projectSortMetric(p, stats.ProjectSort(a.statsProjectSort))
			if v > maxVal {
				maxVal = v
			}
		}

		for i, proj := range s.Projects {
			proj := proj
			isSelected := strings.EqualFold(proj.WorkingDir, a.statsProjectDir)
			borderCol := t.Border
			if isSelected {
				borderCol = t.Accent
			}
			row := ui.Column(c.Key(fmt.Sprintf("proj-row-%d", i))).
				Padding(9).Gap(5).Border(1, borderCol).Radius(6).Cursor(ui.CursorPointer)
			if isSelected {
				row.Background(t.Surface)
			}
			row.Children(func() {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, proj.Project).FontSize(13).Bold()
					if proj.WorkingDir != "." {
						ui.Text(c, proj.WorkingDir).FontSize(11).TextColor(t.TextMuted)
					}
					if isSelected {
						ui.Badge(c, "已筛选").TextColor(t.Accent)
					}
					ui.Spacer(c)
					ui.Textf(c, "%d 次 (成功率 %.0f%%) · 均耗 %.0fms · 入 %s / 出 %s / 缓 %s",
						proj.Requests, proj.SuccessRate*100, proj.AvgDurationMs,
						formatCompactInt(proj.InputTokens),
						formatCompactInt(proj.OutputTokens),
						formatCompactInt(proj.CacheReadTokens),
					).FontSize(11).TextColor(t.TextMuted)
				})
				ratio := 0.0
				if maxVal > 0 {
					ratio = projectSortMetric(proj, stats.ProjectSort(a.statsProjectSort)) / maxVal
				}
				ui.Progress(c.Key(fmt.Sprintf("proj-bar-%d", i)), ratio).Height(6)
			})
			if row.Clicked() {
				if isSelected {
					a.statsProjectDir = ""
				} else {
					a.statsProjectDir = proj.WorkingDir
				}
			}
		}
	})
}

func projectSortMetric(p stats.ProjectStat, sortBy stats.ProjectSort) float64 {
	switch sortBy {
	case stats.SortByRequests:
		return float64(p.Requests)
	case stats.SortByAvgDuration:
		return p.AvgDurationMs
	default:
		if p.TotalTokens > 0 {
			return float64(p.TotalTokens)
		}
		return float64(p.Requests)
	}
}

func formatCompactInt(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000)
	case n >= 10_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	case n >= 1_000:
		return fmt.Sprintf("%.2fK", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatMs(ms float64) string {
	if ms >= 1000 {
		return fmt.Sprintf("%.2fs", ms/1000)
	}
	return fmt.Sprintf("%.0fms", ms)
}

func truncateMiddle(s string, maxLen int) string {
	if len(s) <= maxLen || maxLen < 6 {
		return s
	}
	keep := (maxLen - 3) / 2
	return s[:keep] + "..." + s[len(s)-keep:]
}
