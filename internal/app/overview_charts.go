package app

import (
	"fmt"
	"math"
	"time"

	"github.com/egoist/mygo/ui"

	"cmdc-proxy/internal/stats"
)

func (a *GatewayApp) currentOverviewSummary() stats.OverviewSummary {
	var events []stats.Event
	var ver uint64
	if a.statsStore != nil {
		events, ver = a.statsStore.Snapshot()
	}
	now := time.Now()
	cacheKey := fmt.Sprintf("%d|%s", a.overviewRangeIdx, now.Format("2006-01-02 15"))
	if a.statsStore != nil && a.cachedOverviewVer == ver && a.cachedOverviewKey == cacheKey {
		return a.cachedOverview
	}
	ov := stats.AggregateOverview(events, stats.OverviewRange(a.overviewRangeIdx), now)
	if a.statsStore != nil {
		a.cachedOverviewVer = ver
		a.cachedOverviewKey = cacheKey
		a.cachedOverview = ov
	}
	return ov
}

func (a *GatewayApp) viewOverviewHeatmapCard(c *ui.Context, t *ui.Theme, ov stats.OverviewSummary) {
	ui.Column(c).Width(286).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "30 天热力图").FontSize(13).Bold()
			ui.Spacer(c)
			ui.Text(c, "总量 "+formatCompactInt(ov.HeatmapTotalTokens)).FontSize(11).TextColor(t.TextMuted)
		})

		box := ui.Box(c.Key("ov-heatmap")).Height(138)
		px, py, over := box.PointerPosition()
		days := ov.Heatmap
		maxTok := ov.HeatmapMaxTokens
		box.Draw(func(p *ui.Painter, r ui.Rect) {
			drawCalendarHeatmap(p, t, r, days, maxTok, px, py, over)
		})

		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "0").FontSize(10).TextColor(t.TextMuted)
			for i := 0; i < 5; i++ {
				ratio := float64(i) / 4.0
				var col ui.Color
				if i == 0 {
					col = t.Surface
				} else {
					col = heatmapCellColor(t, ratio)
				}
				ui.Box(c.Key(fmt.Sprintf("hm-scale-%d", i))).Size(10, 10).Background(col).Border(1, t.Border).Radius(2)
			}
			ui.Spacer(c)
			ui.Text(c, "峰值 "+formatCompactInt(ov.HeatmapMaxTokens)).FontSize(10).TextColor(t.TextMuted)
		})
	})
}

func (a *GatewayApp) viewOverviewLineChartCard(c *ui.Context, t *ui.Theme, ov stats.OverviewSummary) {
	prefix := "24h 消耗: "
	if ov.Range == stats.Overview7Days {
		prefix = "7d 消耗: "
	}
	ui.Column(c).Grow(1).Padding(12).Gap(8).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "Token 消耗折线图").FontSize(13).Bold()
			ui.Spacer(c)
			ui.Text(c, prefix+formatCompactInt(ov.TotalTokens)+" Tokens").FontSize(11).TextColor(t.Success)
		})

		box := ui.Box(c.Key("ov-linechart")).Height(156)
		px, py, over := box.PointerPosition()
		buckets := ov.Trend
		box.Draw(func(p *ui.Painter, r ui.Rect) {
			drawLineTrendChart(p, t, r, buckets, px, py, over)
		})
	})
}

func drawCalendarHeatmap(p *ui.Painter, t *ui.Theme, r ui.Rect, days []stats.HeatmapDay, maxTok int64, px, py float32, over bool) {
	if len(days) == 0 || r.W < 80 || r.H < 100 {
		return
	}
	weekdays := []string{"一", "二", "三", "四", "五", "六", "日"}
	const (
		labelW float32 = 18
		cellSz float32 = 16
		gap    float32 = 3
	)

	firstWD := days[0].Weekday
	totalSlots := firstWD + len(days)
	cols := (totalSlots + 6) / 7
	gridW := float32(cols)*cellSz + float32(max(cols-1, 0))*gap
	startX := r.X + labelW + max((r.W-labelW-gridW)/2, 4)
	startY := r.Y + max((r.H-(7*cellSz+6*gap))/2, 2)

	for row := 0; row < 7; row++ {
		ly := startY + float32(row)*(cellSz+gap) + 2
		p.Text(r.X+2, ly, weekdays[row], 10, t.TextMuted)
	}

	hoverIdx := -1
	var hoverRect ui.Rect
	for i, d := range days {
		slot := firstWD + i
		col := slot / 7
		row := slot % 7
		cx := startX + float32(col)*(cellSz+gap)
		cy := startY + float32(row)*(cellSz+gap)
		cellRect := ui.Rect{X: cx, Y: cy, W: cellSz, H: cellSz}

		fillCol := t.Surface
		borderCol := t.Border
		if d.TotalTokens > 0 && maxTok > 0 {
			ratio := float64(d.TotalTokens) / float64(maxTok)
			fillCol = heatmapCellColor(t, ratio)
			borderCol = fillCol.Mix(t.Text, 0.2)
		}

		if over && px >= cx-r.X && px <= cx-r.X+cellSz && py >= cy-r.Y && py <= cy-r.Y+cellSz {
			hoverIdx = i
			hoverRect = cellRect
		}
		p.Fill(cellRect, fillCol, 3)
		p.Stroke(cellRect, borderCol, 3, 1)
	}

	if hoverIdx >= 0 {
		p.Stroke(hoverRect, t.Text, 3, 1.5)
		drawHeatmapTooltip(p, t, r, hoverRect, days[hoverIdx], weekdays[days[hoverIdx].Weekday])
	}
}

func heatmapCellColor(t *ui.Theme, ratio float64) ui.Color {
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	// 参照 0.8.6.1 感知指数插值，保证低用量格子也可清晰分辨
	k := float32(math.Pow(ratio, 0.55))
	low := t.Success.Mix(t.Background, 0.72)
	return low.Mix(t.Success, k)
}

func drawHeatmapTooltip(p *ui.Painter, t *ui.Theme, bounds, cell ui.Rect, d stats.HeatmapDay, wd string) {
	const tipW, tipH float32 = 166, 60
	tx := cell.X + cell.W + 6
	if tx+tipW > bounds.X+bounds.W-2 {
		tx = cell.X - tipW - 6
	}
	if tx < bounds.X+2 {
		tx = bounds.X + 2
	}
	ty := cell.Y - 6
	if ty+tipH > bounds.Y+bounds.H-2 {
		ty = bounds.Y + bounds.H - tipH - 2
	}
	if ty < bounds.Y+2 {
		ty = bounds.Y + 2
	}

	bgCol, fgCol := tooltipColors(t)
	box := ui.Rect{X: tx, Y: ty, W: tipW, H: tipH}
	p.Fill(box, bgCol, 6)
	p.Stroke(box, t.Border, 6, 1)
	p.Text(tx+8, ty+6, fmt.Sprintf("%s 周%s · %d次", d.DateStr[5:], wd, d.Requests), 10, fgCol)
	p.Text(tx+8, ty+24, fmt.Sprintf("消耗: %s Tokens", formatCompactInt(d.TotalTokens)), 10, fgCol)
	p.Text(tx+8, ty+40, fmt.Sprintf("缓存: %s Tokens", formatCompactInt(d.CacheReadTokens)), 10, fgCol)
}

func drawLineTrendChart(p *ui.Painter, t *ui.Theme, r ui.Rect, buckets []stats.TimeBucket, px, py float32, over bool) {
	if r.W <= 60 || r.H <= 50 || len(buckets) == 0 {
		return
	}
	const (
		padL float32 = 42
		padR float32 = 12
		padT float32 = 10
		padB float32 = 22
	)
	plot := ui.Rect{X: r.X + padL, Y: r.Y + padT, W: r.W - padL - padR, H: r.H - padT - padB}
	if plot.W <= 10 || plot.H <= 10 {
		return
	}

	var maxTok int64
	for _, b := range buckets {
		if b.TotalTokens > maxTok {
			maxTok = b.TotalTokens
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
	pts := make([][2]float32, n)
	for i, b := range buckets {
		var x float32
		if n == 1 {
			x = plot.X + plot.W/2
		} else {
			x = plot.X + float32(i)/float32(n-1)*plot.W
		}
		yFrac := float32(b.TotalTokens) / float32(maxTok)
		y := plot.Y + plot.H - yFrac*plot.H
		pts[i] = [2]float32{x, y}
	}

	// 柔和渐变填充面积
	if n >= 2 {
		var area ui.Path
		area.MoveTo(pts[0][0], plot.Y+plot.H)
		for _, pt := range pts {
			area.LineTo(pt[0], pt[1])
		}
		area.LineTo(pts[n-1][0], plot.Y+plot.H).Close()
		topCol := ui.Color{R: t.Success.R, G: t.Success.G, B: t.Success.B, A: 72}
		botCol := ui.Color{R: t.Success.R, G: t.Success.G, B: t.Success.B, A: 4}
		p.FillPathGradient(&area, ui.LinearGradient{From: topCol, To: botCol, Angle: 180})
		p.StrokePolyline(pts, 2, t.Success)
	}

	hoverIdx := -1
	if over && px >= padL-8 && px <= padL+plot.W+8 && py >= 0 && py <= r.H {
		if n == 1 {
			hoverIdx = 0
		} else {
			stepW := plot.W / float32(n-1)
			idx := int(math.Round(float64((px - padL) / stepW)))
			if idx >= 0 && idx < n {
				hoverIdx = idx
			}
		}
	}

	labelStep := 1
	if n > 12 {
		labelStep = 4
	}
	for i, pt := range pts {
		if buckets[i].TotalTokens > 0 || i == hoverIdx {
			var dot ui.Path
			rad := float32(2.5)
			if i == hoverIdx {
				rad = 4
			}
			dot.Circle(pt[0], pt[1], rad)
			p.FillPath(&dot, t.Success)
		}
		if i%labelStep == 0 || i == n-1 {
			lblX := pt[0] - float32(len(buckets[i].Label))*2.5
			if lblX < plot.X {
				lblX = plot.X
			}
			if lblX+28 > plot.X+plot.W {
				lblX = plot.X + plot.W - 28
			}
			p.Text(lblX, plot.Y+plot.H+5, buckets[i].Label, 10, t.TextMuted)
		}
	}

	if hoverIdx >= 0 {
		pt := pts[hoverIdx]
		p.Line(pt[0], plot.Y, pt[0], plot.Y+plot.H, 1, t.Border)
		drawLineTooltip(p, t, r, plot, pt, buckets[hoverIdx])
	}
}

func drawLineTooltip(p *ui.Painter, t *ui.Theme, bounds, plot ui.Rect, pt [2]float32, b stats.TimeBucket) {
	const tipW, tipH float32 = 166, 62
	tx := pt[0] + 10
	if tx+tipW > bounds.X+bounds.W-4 {
		tx = pt[0] - tipW - 10
	}
	if tx < bounds.X+4 {
		tx = bounds.X + 4
	}
	ty := plot.Y + 4

	bgCol, fgCol := tooltipColors(t)
	box := ui.Rect{X: tx, Y: ty, W: tipW, H: tipH}
	p.Fill(box, bgCol, 6)
	p.Stroke(box, t.Border, 6, 1)
	p.Text(tx+8, ty+6, fmt.Sprintf("%s · %d 次请求", b.Label, b.Requests), 10, fgCol)
	p.Text(tx+8, ty+24, fmt.Sprintf("消耗: %s (入%s/出%s)", formatCompactInt(b.TotalTokens), formatCompactInt(b.InputTokens), formatCompactInt(b.OutputTokens)), 10, fgCol)
	p.Text(tx+8, ty+40, fmt.Sprintf("缓存读取: %s", formatCompactInt(b.CacheReadTokens)), 10, fgCol)
}

func tooltipColors(t *ui.Theme) (bg, fg ui.Color) {
	if t.Dark {
		return t.SurfaceHover, t.Text
	}
	return t.Text, t.Background
}
