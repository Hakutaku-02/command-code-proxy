package app

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"cmdc-proxy/internal/logging"
	"cmdc-proxy/internal/stats"
)

type tokenSeg struct {
	label string
	val   int64
	col   ui.Color
}

func (a *GatewayApp) currentStatsSummary() stats.Summary {
	if a.statsStore == nil {
		return stats.Summary{}
	}
	events, ver := a.statsStore.Snapshot()
	now := time.Now()
	cacheKey := fmt.Sprintf("%d|%s|%d|%d|%s",
		a.statsRangeIdx, a.statsProjectDir, a.statsProjectSort, a.statsTopSortIdx, now.Format("2006-01-02 15"))
	if a.cachedStatsVer == ver && a.cachedStatsKey == cacheKey {
		return a.cachedSummary
	}
	summary := stats.Aggregate(events, stats.Filter{
		Range:       stats.TimeRange(a.statsRangeIdx),
		ProjectDir:  a.statsProjectDir,
		ProjectSort: stats.ProjectSort(a.statsProjectSort),
		TopSort:     stats.TopSort(a.statsTopSortIdx),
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
			ui.Column(c).Grow(1).Center().Gap(8).Padding(0, scrollTrackGutter, 0, 0).Children(func() {
				ui.Text(c, "暂无经过网关的 AI 请求统计").FontSize(15).Bold()
				ui.Text(c, "开启代理并接入 "+a.baseURL()+" 后，将自动持久化记录每次请求的 Token、模型、耗时与项目归属").
					FontSize(12).TextColor(t.TextMuted)
			})
			return
		}

		ui.Scroll(c.Key("stats-scroll")).Grow(1).Children(func() {
			ui.Column(c).Gap(12).Padding(0, scrollTrackGutter, 8, 0).Children(func() {
				a.viewTokenBreakdownOverview(c, t, summary)
				a.viewTokenTrendCard(c, t, summary)
				a.viewModelsBreakdownCard(c, t, summary)
				a.viewProjectsCard(c, t, summary)
				a.viewTopRequestsCard(c, t, summary)
				a.viewCompactHealthBar(c, t, summary)
			})
		})
	})
}

func (a *GatewayApp) viewStatsToolbar(c *ui.Context, t *ui.Theme, summary stats.Summary) {
	ui.Row(c).Wrap().GapX(8).GapY(8).Padding(0, scrollTrackGutter, 0, 0).AlignItems(ui.Center).Children(func() {
		ui.Segmented(c.Key("stats-range"), &a.statsRangeIdx, "今天", "近 7 天", "近 30 天", "全部")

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
			if ui.Button(c.Key("stats-proj-clear"), "全部项目").Shrink(0).Clicked() {
				a.statsProjectDir = ""
			}
		}

		ui.Spacer(c)

		if a.statsConfirmClear {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
				ui.Text(c, "清空全部历史？").FontSize(12).TextColor(t.Danger).Shrink(0)
				if ui.Button(c.Key("stats-clear-yes"), "确认清空").Shrink(0).Clicked() {
					a.statsConfirmClear = false
					if a.statsStore != nil {
						if err := a.statsStore.Clear(); err != nil {
							a.setTabNotice(tabStats, "清空统计失败: "+err.Error(), true)
							a.logAction(logging.LevelError, "stats.clear", "清空历史统计失败", "", nil, err.Error())
						} else {
							a.statsProjectDir = ""
							a.setTabNotice(tabStats, "已清空全部历史统计数据", false)
							a.logAction(logging.LevelWarn, "stats.clear", "清空全部历史统计数据", "", nil, "")
						}
					}
				}
				if ui.Button(c.Key("stats-clear-no"), "取消").Shrink(0).Clicked() {
					a.statsConfirmClear = false
				}
			})
		} else {
			hasData := summary.TotalRequests > 0 || len(summary.ProjectOptions) > 0
			if ui.Button(c.Key("stats-clear-ask"), "清空统计").Shrink(0).Disabled(!hasData).Clicked() {
				a.statsConfirmClear = true
			}
		}
	})
}

func activeTokenSegments(t *ui.Theme, inTok, readTok, reasonTok, textOutTok int64, includeZeroCore bool) []tokenSeg {
	reasonCol := t.Success.Mix(t.Accent, 0.45)

	segs := make([]tokenSeg, 0, 4)
	if includeZeroCore || inTok > 0 {
		segs = append(segs, tokenSeg{label: "新输入", val: inTok, col: t.Accent})
	}
	if includeZeroCore || readTok > 0 {
		segs = append(segs, tokenSeg{label: "缓存读取", val: readTok, col: t.Warning})
	}
	if reasonTok > 0 {
		segs = append(segs, tokenSeg{label: "思考", val: reasonTok, col: reasonCol})
	}
	if includeZeroCore || textOutTok > 0 {
		segs = append(segs, tokenSeg{label: "正文输出", val: textOutTok, col: t.Success})
	}
	return segs
}

func (a *GatewayApp) viewTokenBreakdownOverview(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Column(c).Gap(10).Children(func() {
		ui.Column(c).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
			ui.Row(c).Wrap().GapX(10).GapY(4).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "Token 使用拆解").FontSize(14).Bold().Shrink(0)
				ui.Spacer(c)
				ui.Textf(c, "共吞吐 %s · 净消耗 %s",
					formatCompactInt(s.TotalProcessedTokens), formatCompactInt(s.TotalTokens)).
					FontSize(12).TextColor(t.TextMuted).Shrink(0)
			})

			segs := activeTokenSegments(t, s.InputTokens, s.CacheReadTokens, s.ReasoningTokens, s.TextOutputTokens, true)
			ui.Box(c.Key("stats-pano-bar")).Height(14).Draw(func(p *ui.Painter, r ui.Rect) {
				drawSegmentedBar(p, r, 1.0, segs, t.Surface, 4)
			})

			ui.Row(c).Wrap().GapX(14).GapY(6).AlignItems(ui.Center).Children(func() {
				for _, seg := range segs {
					pct := 0.0
					if s.TotalProcessedTokens > 0 {
						pct = float64(seg.val) / float64(s.TotalProcessedTokens) * 100
					}
					legendDot(c, t, fmt.Sprintf("%s %s (%.1f%%)", seg.label, formatCompactInt(seg.val), pct), seg.col)
				}
			})
		})

		ratioVal := "—"
		if s.OutputTokens > 0 {
			ratioVal = fmt.Sprintf("%.1f : 1", s.InputOutputRatio)
		}
		ui.Row(c).Gap(10).AlignItems(ui.Stretch).Children(func() {
			kpiSubCard(c, t, "上下文命中率",
				fmt.Sprintf("%.1f%%", s.CacheHitRate*100),
				fmt.Sprintf("缓存复用 %s / 总上下文 %s", formatCompactInt(s.CacheReadTokens), formatCompactInt(s.TotalContextTokens)),
				t.Warning)
			kpiSubCard(c, t, "单次平均体量",
				formatCompactInt(int64(math.Round(s.AvgContextPerReq)))+" 上文",
				fmt.Sprintf("平均输出 %s · 共 %d 次请求", formatCompactInt(int64(math.Round(s.AvgOutputPerReq))), s.TotalRequests),
				t.Accent)
			kpiSubCard(c, t, "输入 / 输出比",
				ratioVal,
				fmt.Sprintf("总上下文 %s · 总输出 %s", formatCompactInt(s.TotalContextTokens), formatCompactInt(s.OutputTokens)),
				t.Success)
		})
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
		ui.Row(c).Wrap().GapX(10).GapY(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "Token 趋势与缓存效率").FontSize(14).Bold().Shrink(0)
			ui.Spacer(c)
			if a.statsTrendModeIdx == 0 {
				for _, seg := range activeTokenSegments(t, 1, 1, s.ReasoningTokens, 1, false) {
					legendDot(c, t, seg.label, seg.col)
				}
			} else {
				legendDot(c, t, "缓存命中率 (%)", t.Warning)
			}
			ui.Segmented(c.Key("stats-trend-mode"), &a.statsTrendModeIdx, "用量构成", "缓存命中率")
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
		mode := a.statsTrendModeIdx
		chartBox.Draw(func(p *ui.Painter, r ui.Rect) {
			if mode == 1 {
				drawCacheHitRateChart(p, t, r, buckets, px, py, over)
			} else {
				drawTokenTrendChart(p, t, r, buckets, px, py, over)
			}
		})
	})
}

func legendDot(c *ui.Context, t *ui.Theme, label string, col ui.Color) {
	ui.Row(c).Gap(5).AlignItems(ui.Center).Shrink(0).Children(func() {
		swatch := ui.Box(c).Size(10, 10).Background(col).Radius(3)
		if col == t.Surface {
			swatch.Border(1, t.Border)
		}
		ui.Text(c, label).FontSize(11).TextColor(t.TextMuted).Shrink(0)
	})
}

func viewTokenBarLegend(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Row(c).Wrap().GapX(12).GapY(4).AlignItems(ui.Center).Children(func() {
		for _, seg := range activeTokenSegments(t, 1, 1, s.ReasoningTokens, 1, true) {
			legendDot(c, t, seg.label, seg.col)
		}
		legendDot(c, t, "相对最高项差额", t.Surface)
	})
}

func drawSegmentedBar(p *ui.Painter, r ui.Rect, widthRatio float64, segs []tokenSeg, trackCol ui.Color, radius float32) {
	if r.W <= 2 || r.H <= 2 {
		return
	}
	p.Fill(r, trackCol, radius)
	var total int64
	for _, s := range segs {
		if s.val > 0 {
			total += s.val
		}
	}
	if total <= 0 || widthRatio <= 0 {
		return
	}
	if widthRatio > 1 {
		widthRatio = 1
	}
	fillW := r.W * float32(widthRatio)
	if fillW < 4 {
		fillW = 4
	}
	curX := r.X
	endX := r.X + fillW
	for i, s := range segs {
		if s.val <= 0 {
			continue
		}
		segW := fillW * float32(float64(s.val)/float64(total))
		if i == len(segs)-1 || curX+segW > endX {
			segW = endX - curX
		}
		if segW <= 0.5 {
			continue
		}
		segRad := float32(0)
		if curX == r.X || curX+segW >= endX-0.5 {
			segRad = radius
		}
		p.Fill(ui.Rect{X: curX, Y: r.Y, W: segW, H: r.H}, s.col, segRad)
		curX += segW
	}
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
		sum := b.InputTokens + b.CacheReadTokens + b.TextOutputTokens + b.ReasoningTokens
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

	labelStep := bucketLabelStep(n)
	for i, b := range buckets {
		cx := plot.X + (float32(i)+0.5)*slotW
		if i == hoverIdx {
			p.Fill(ui.Rect{X: plot.X + float32(i)*slotW, Y: plot.Y, W: slotW, H: plot.H}, t.SurfaceHover, 4)
		}

		curY := plot.Y + plot.H
		segs := activeTokenSegments(t, b.InputTokens, b.CacheReadTokens, b.ReasoningTokens, b.TextOutputTokens, false)
		for _, seg := range segs {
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
			lblX := max(cx-float32(len(b.Label))*2.7, plot.X)
			p.Text(lblX, plot.Y+plot.H+6, b.Label, 10, t.TextMuted)
		}
	}

	if hoverIdx >= 0 {
		drawBucketTooltip(p, t, r, plot, buckets[hoverIdx], hoverIdx, slotW)
	}
}

func drawCacheHitRateChart(p *ui.Painter, t *ui.Theme, r ui.Rect, buckets []stats.TimeBucket, px, py float32, over bool) {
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

	gridCol := t.Border.Mix(t.Background, 0.4)
	for step := 0; step <= 4; step++ {
		frac := float32(step) / 4.0
		y := plot.Y + plot.H - frac*plot.H
		p.Line(plot.X, y, plot.X+plot.W, y, 1, gridCol)
		p.Text(r.X+2, y-6, fmt.Sprintf("%.0f%%", frac*100), 10, t.TextMuted)
	}

	n := len(buckets)
	slotW := plot.W / float32(n)
	hoverIdx := -1
	if over && px >= padL && px <= padL+plot.W && py >= 0 && py <= r.H {
		idx := int((px - padL) / slotW)
		if idx >= 0 && idx < n {
			hoverIdx = idx
		}
	}

	var line ui.Path
	ptsX := make([]float32, n)
	ptsY := make([]float32, n)
	for i, b := range buckets {
		cx := plot.X + (float32(i)+0.5)*slotW
		cy := plot.Y + plot.H - float32(b.CacheHitRate)*plot.H
		ptsX[i], ptsY[i] = cx, cy
		if i == 0 {
			line.MoveTo(cx, cy)
		} else {
			line.LineTo(cx, cy)
		}
	}
	p.StrokePath(&line, 2, t.Warning)

	labelStep := bucketLabelStep(n)
	for i, b := range buckets {
		if b.Requests > 0 {
			p.Fill(ui.Rect{X: ptsX[i] - 3, Y: ptsY[i] - 3, W: 6, H: 6}, t.Warning, 3)
		}
		if i%labelStep == 0 || i == n-1 {
			lblX := max(ptsX[i]-float32(len(b.Label))*2.7, plot.X)
			p.Text(lblX, plot.Y+plot.H+6, b.Label, 10, t.TextMuted)
		}
	}

	if hoverIdx >= 0 {
		b := buckets[hoverIdx]
		p.Line(ptsX[hoverIdx], plot.Y, ptsX[hoverIdx], plot.Y+plot.H, 1, t.Border)
		p.Fill(ui.Rect{X: ptsX[hoverIdx] - 4, Y: ptsY[hoverIdx] - 4, W: 8, H: 8}, t.Warning, 4)

		const tipW, tipH float32 = 186, 56
		tx := ptsX[hoverIdx] + 10
		if tx+tipW > r.X+r.W-4 {
			tx = ptsX[hoverIdx] - tipW - 10
		}
		tx = max(tx, r.X+4)
		ty := plot.Y + 4
		bgCol, fgCol := tooltipPalette(t)
		p.Fill(ui.Rect{X: tx, Y: ty, W: tipW, H: tipH}, bgCol, 6)
		p.Stroke(ui.Rect{X: tx, Y: ty, W: tipW, H: tipH}, t.Border, 6, 1)
		p.Text(tx+8, ty+6, fmt.Sprintf("%s · %d 次请求", b.Label, b.Requests), 11, fgCol)
		p.Text(tx+8, ty+24, fmt.Sprintf("缓存命中率: %.1f%%", b.CacheHitRate*100), 10, t.Warning)
		p.Text(tx+8, ty+39, fmt.Sprintf("复用 %s / 总上文 %s", formatCompactInt(b.CacheReadTokens), formatCompactInt(b.InputTokens+b.CacheReadTokens)), 10, fgCol)
	}
}

func bucketLabelStep(n int) int {
	if n > 18 {
		return 4
	}
	if n > 10 {
		return 2
	}
	return 1
}

func tooltipPalette(t *ui.Theme) (bg, fg ui.Color) {
	if t.Dark {
		return t.SurfaceHover, t.Text
	}
	return t.Text, t.Background
}

func drawBucketTooltip(p *ui.Painter, t *ui.Theme, r, plot ui.Rect, b stats.TimeBucket, idx int, slotW float32) {
	lines := []string{
		fmt.Sprintf("%s · %d 次请求", b.Label, b.Requests),
		fmt.Sprintf("新输入: %s", formatCompactInt(b.InputTokens)),
		fmt.Sprintf("缓存读取: %s", formatCompactInt(b.CacheReadTokens)),
		fmt.Sprintf("输出: %s", formatCompactInt(b.OutputTokens)),
	}
	if b.ReasoningTokens > 0 {
		lines = append(lines, fmt.Sprintf("思考输出: %s", formatCompactInt(b.ReasoningTokens)))
	}

	const tipW float32 = 178
	tipH := float32(16 + len(lines)*16)
	tx := plot.X + (float32(idx)+0.5)*slotW + 10
	if tx+tipW > r.X+r.W-4 {
		tx = plot.X + (float32(idx)+0.5)*slotW - tipW - 10
	}
	tx = max(tx, r.X+4)
	ty := plot.Y + 4

	bgCol, fgCol := tooltipPalette(t)
	p.Fill(ui.Rect{X: tx, Y: ty, W: tipW, H: tipH}, bgCol, 6)
	p.Stroke(ui.Rect{X: tx, Y: ty, W: tipW, H: tipH}, t.Border, 6, 1)
	for i, line := range lines {
		sz := float32(10)
		if i == 0 {
			sz = 11
		}
		p.Text(tx+8, ty+6+float32(i)*16, line, sz, fgCol)
	}
}

func formatTokenDetailLine(inTok, readTok, textOut, reasonTok int64) string {
	parts := []string{
		"新输入 " + formatCompactInt(inTok),
		"缓存读取 " + formatCompactInt(readTok),
	}
	if reasonTok > 0 {
		parts = append(parts, fmt.Sprintf("输出 %s (含思考 %s)", formatCompactInt(textOut+reasonTok), formatCompactInt(reasonTok)))
	} else {
		parts = append(parts, "输出 "+formatCompactInt(textOut))
	}
	return strings.Join(parts, " · ")
}

func (a *GatewayApp) viewModelsBreakdownCard(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Column(c).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).Wrap().GapX(10).GapY(4).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "模型 Token 拆解").FontSize(14).Bold().Shrink(0)
			ui.Spacer(c)
			ui.Textf(c, "共 %d 款模型", len(s.Models)).FontSize(11).TextColor(t.TextMuted).Shrink(0)
		})

		if len(s.Models) == 0 {
			ui.Text(c, "当前筛选范围内无模型调用记录").FontSize(12).TextColor(t.TextMuted)
			return
		}
		viewTokenBarLegend(c, t, s)

		limit := min(len(s.Models), 8)
		maxVol := modelBreakdownMaxVol(s.Models[:limit])

		for i := 0; i < limit; i++ {
			m := s.Models[i]
			barRatio, segs := modelBreakdownBarSpec(t, m, maxVol)

			ui.Column(c.Key(fmt.Sprintf("mstat-%d", i))).Padding(9).Gap(5).Border(1, t.Border).Radius(6).Children(func() {
				ui.Row(c).Wrap().GapX(8).GapY(4).AlignItems(ui.Center).Children(func() {
					ui.Text(c, m.Model).FontSize(12).Bold().Shrink(0)
					if m.TotalContextTokens > 0 {
						pillBadge(c, fmt.Sprintf("命中 %.1f%%", m.CacheHitRate*100), t.Warning)
					}
					ui.Spacer(c)
					ui.Textf(c, "%d 次 · 总吞吐 %s (%.1f%%) · 净消耗 %s · 单次均 %s · 均耗时 %s",
						m.Requests, formatCompactInt(m.TotalProcessedTokens), m.Share*100,
						formatCompactInt(m.TotalTokens),
						formatCompactInt(int64(math.Round(m.AvgContextTokens))), formatMs(m.AvgDurationMs)).
						FontSize(11).TextColor(t.TextMuted).Shrink(0)
				})

				ui.Box(c.Key(fmt.Sprintf("mbar-%d", i))).Height(8).Draw(func(p *ui.Painter, r ui.Rect) {
					drawSegmentedBar(p, r, barRatio, segs, t.Surface, 4)
				})

				detailLine := formatTokenDetailLine(m.InputTokens, m.CacheReadTokens, m.TextOutputTokens, m.ReasoningTokens) +
					fmt.Sprintf(" · 缓存命中率 %.1f%%", m.CacheHitRate*100)
				ui.Text(c, detailLine).
					FontSize(11).TextColor(t.TextMuted)
			})
		}
		if len(s.Models) > limit {
			ui.Textf(c, "其余 %d 款模型已省略（仅展示 Top %d）", len(s.Models)-limit, limit).
				FontSize(11).TextColor(t.TextMuted)
		}
	})
}

func modelBreakdownMaxVol(list []stats.ModelStat) int64 {
	var maxVol int64
	for _, m := range list {
		vol := m.TotalProcessedTokens
		if vol == 0 {
			vol = m.Requests
		}
		if vol > maxVol {
			maxVol = vol
		}
	}
	return maxVol
}

func modelBreakdownBarSpec(t *ui.Theme, m stats.ModelStat, maxVol int64) (float64, []tokenSeg) {
	vol := m.TotalProcessedTokens
	if vol == 0 && maxVol > 0 {
		vol = m.Requests
	}
	ratio := 0.0
	if maxVol > 0 {
		ratio = float64(vol) / float64(maxVol)
	}
	segs := activeTokenSegments(t, m.InputTokens, m.CacheReadTokens, m.ReasoningTokens, m.TextOutputTokens, false)
	return ratio, segs
}

func (a *GatewayApp) viewProjectsCard(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Column(c).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).Wrap().GapX(10).GapY(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "按项目拆解（工作目录）").FontSize(14).Bold().Shrink(0)
			ui.Text(c, "点击项目可联动筛选全页").FontSize(11).TextColor(t.TextMuted).Shrink(0)
			ui.Spacer(c)
			ui.Segmented(c.Key("proj-sort"), &a.statsProjectSort, "按净消耗", "按请求数", "按平均耗时")
		})

		if len(s.Projects) == 0 {
			ui.Text(c, "当前筛选条件下暂无项目数据").FontSize(12).TextColor(t.TextMuted)
			return
		}
		viewTokenBarLegend(c, t, s)

		maxVal := float64(0)
		for _, p := range s.Projects {
			if v := projectSortMetric(p, stats.ProjectSort(a.statsProjectSort)); v > maxVal {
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
			segs := activeTokenSegments(t, proj.InputTokens, proj.CacheReadTokens, proj.ReasoningTokens, proj.TextOutputTokens, false)
			ratio := 0.0
			if maxVal > 0 {
				ratio = projectSortMetric(proj, stats.ProjectSort(a.statsProjectSort)) / maxVal
			}

			row := ui.Column(c.Key(fmt.Sprintf("proj-row-%d", i))).
				Padding(9).Gap(5).Border(1, borderCol).Radius(6).Cursor(ui.CursorPointer)
			if isSelected {
				row.Background(t.Surface)
			}
			row.Children(func() {
				ui.Row(c).Wrap().GapX(8).GapY(4).AlignItems(ui.Center).Children(func() {
					ui.Text(c, proj.Project).FontSize(13).Bold().Shrink(0)
					if proj.WorkingDir != "." {
						ui.Text(c, truncateMiddle(proj.WorkingDir, 36)).FontSize(11).TextColor(t.TextMuted)
					}
					if isSelected {
						pillBadge(c, "已筛选", t.Accent)
					}
					if proj.TotalContextTokens > 0 {
						pillBadge(c, fmt.Sprintf("命中 %.1f%%", proj.CacheHitRate*100), t.Warning)
					}
					ui.Spacer(c)
					ui.Textf(c, "%d 次 · 单次均 %s · 工具 %d 次 · 均耗时 %s",
						proj.Requests, formatCompactInt(int64(math.Round(proj.AvgContextTokens))),
						proj.ToolCalls, formatMs(proj.AvgDurationMs)).
						FontSize(11).TextColor(t.TextMuted).Shrink(0)
				})
				ui.Box(c.Key(fmt.Sprintf("proj-bar-%d", i))).Height(7).Draw(func(p *ui.Painter, r ui.Rect) {
					drawSegmentedBar(p, r, ratio, segs, t.Surface, 3)
				})
				ui.Text(c, formatTokenDetailLine(proj.InputTokens, proj.CacheReadTokens, proj.TextOutputTokens, proj.ReasoningTokens)).
					FontSize(11).TextColor(t.TextMuted)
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

func (a *GatewayApp) viewTopRequestsCard(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Column(c).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).Wrap().GapX(8).GapY(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "高消耗请求 Top 10").FontSize(14).Bold().Shrink(0)
			ui.Text(c, "定位突发峰值与重上下文对话").FontSize(11).TextColor(t.TextMuted).Shrink(0)
			ui.Spacer(c)
			ui.Segmented(c.Key("stats-top-sort"), &a.statsTopSortIdx, "净消耗", "总上下文")
		})

		if len(s.TopRequests) == 0 {
			ui.Text(c, "当前筛选范围内无请求明细").FontSize(12).TextColor(t.TextMuted)
			return
		}

		for i, tr := range s.TopRequests {
			tr := tr
			valLabel := "净消耗 " + formatCompactInt(tr.NetTokens)
			valCol := t.Accent
			if a.statsTopSortIdx == int(stats.TopSortTotalContext) {
				valLabel = "总上下文 " + formatCompactInt(tr.TotalContextTokens)
				valCol = t.Warning
			}

			ui.Column(c.Key(fmt.Sprintf("topreq-%d", i))).Padding(8).Gap(4).Border(1, t.Border).Radius(6).Children(func() {
				ui.Row(c).Wrap().GapX(8).GapY(4).AlignItems(ui.Center).Children(func() {
					pillBadge(c, fmt.Sprintf("#%d", i+1), t.TextMuted)
					ui.Text(c, tr.Timestamp.Format("01-02 15:04")).FontSize(11).TextColor(t.TextMuted).Shrink(0)
					ui.Text(c, tr.Project).FontSize(12).Bold().Shrink(0)
					ui.Text(c, tr.Model).FontSize(12).TextColor(t.TextMuted).Shrink(0)
					if !tr.Success {
						pillBadge(c, "失败", t.Danger)
					}
					ui.Spacer(c)
					ui.Text(c, valLabel).FontSize(12).Bold().TextColor(valCol).Shrink(0)
					ui.Textf(c, "%s · %d 工具", formatMs(float64(tr.DurationMs)), tr.ToolCalls).
						FontSize(11).TextColor(t.TextMuted).Shrink(0)
				})
				ui.Text(c, formatTokenDetailLine(tr.InputTokens, tr.CacheReadTokens, tr.TextOutputTokens, tr.ReasoningTokens)).
					FontSize(11).TextColor(t.TextMuted)
			})
		}
	})
}

func (a *GatewayApp) viewCompactHealthBar(c *ui.Context, t *ui.Theme, s stats.Summary) {
	ui.Row(c).Wrap().GapX(14).GapY(6).AlignItems(ui.Center).Padding(10).Border(1, t.Border).Radius(8).Children(func() {
		ui.Text(c, "服务健康摘要").FontSize(12).Bold().Shrink(0)

		rateCol := t.Success
		if s.TotalRequests > 0 && s.SuccessRate < 0.95 {
			rateCol = t.Danger
		}
		ui.Textf(c, "成功率 %.1f%% (%d/%d)", s.SuccessRate*100, s.SuccessRequests, s.TotalRequests).
			FontSize(12).TextColor(rateCol).Shrink(0)
		ui.Textf(c, "流式占比 %.1f%%", s.StreamRate*100).FontSize(12).TextColor(t.TextMuted).Shrink(0)
		ui.Textf(c, "延迟 P50 %dms / P95 %dms", s.P50DurationMs, s.P95DurationMs).
			FontSize(12).TextColor(t.TextMuted).Shrink(0)

		if len(s.Errors) == 0 {
			ui.Text(c, "无异常记录").FontSize(12).TextColor(t.Success).Shrink(0)
		} else {
			limit := min(len(s.Errors), 3)
			for i := 0; i < limit; i++ {
				e := s.Errors[i]
				pillBadge(c, fmt.Sprintf("%s ×%d", e.Label, e.Count), t.Danger)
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
