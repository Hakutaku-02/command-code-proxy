package stats

import (
	"fmt"
	"time"
)

// OverviewRange 定义首页概览卡片与折线图的时间窗口。
type OverviewRange int

const (
	Overview24Hours OverviewRange = iota
	Overview7Days
)

// HeatmapDay 表示 30 天日历热力图中的单天统计单元。
type HeatmapDay struct {
	Date            time.Time
	DateStr         string
	Weekday         int // 0=星期一 ... 6=星期日
	Requests        int64
	InputTokens     int64
	OutputTokens    int64
	CacheReadTokens int64
	TotalTokens     int64 // InputTokens + OutputTokens
}

// OverviewSummary 汇总首页所需的多维度持久化统计指标、30 天热力图与折线图数据。
type OverviewSummary struct {
	Range           OverviewRange
	Requests        int64
	SuccessRequests int64
	FailedRequests  int64
	InputTokens     int64
	OutputTokens    int64
	TotalTokens     int64
	CacheReadTokens int64
	CacheHitRate    float64

	Trend []TimeBucket

	Heatmap            []HeatmapDay
	HeatmapTotalTokens int64
	HeatmapMaxTokens   int64
}

// AggregateOverview 基于持久化事件计算首页 24h/7d 联动卡片、折线图及固定 30 天日历热力图。
func AggregateOverview(events []Event, r OverviewRange, now time.Time) OverviewSummary {
	if now.IsZero() {
		now = time.Now()
	}
	nowLocal := now.In(time.Local)
	y, m, d := nowLocal.Date()
	todayStart := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	curHourStart := time.Date(y, m, d, nowLocal.Hour(), 0, 0, 0, time.Local)

	out := OverviewSummary{
		Range:   r,
		Heatmap: make([]HeatmapDay, 0, 30),
	}

	// 1. 构造最近 30 天热力图骨架（today-29d .. today）
	heatmapIdx := make(map[string]int, 30)
	for i := 29; i >= 0; i-- {
		day := todayStart.AddDate(0, 0, -i)
		ds := day.Format("2006-01-02")
		wd := (int(day.Weekday()) + 6) % 7 // 0=Mon .. 6=Sun
		heatmapIdx[ds] = len(out.Heatmap)
		out.Heatmap = append(out.Heatmap, HeatmapDay{
			Date:    day,
			DateStr: ds,
			Weekday: wd,
		})
	}

	// 2. 构造 24h 或 7d 折线桶骨架与窗口起止边界
	var trendStart time.Time
	trendIdx := make(map[string]int)
	if r == Overview24Hours {
		trendStart = curHourStart.Add(-23 * time.Hour)
		out.Trend = make([]TimeBucket, 0, 24)
		for i := 0; i < 24; i++ {
			h := trendStart.Add(time.Duration(i) * time.Hour)
			key := h.Format("2006-01-02 15")
			trendIdx[key] = len(out.Trend)
			out.Trend = append(out.Trend, TimeBucket{
				Key:   key,
				Label: fmt.Sprintf("%02d:00", h.Hour()),
			})
		}
	} else {
		trendStart = todayStart.AddDate(0, 0, -6)
		out.Trend = make([]TimeBucket, 0, 7)
		for i := 0; i < 7; i++ {
			day := trendStart.AddDate(0, 0, i)
			key := day.Format("2006-01-02")
			trendIdx[key] = len(out.Trend)
			out.Trend = append(out.Trend, TimeBucket{
				Key:   key,
				Label: day.Format("01-02"),
			})
		}
	}

	// 3. 单遍扫描事件，分别归入 30 天热力图与 24h/7d 折线+卡片汇总
	for _, ev := range events {
		ts := ev.Timestamp.In(time.Local)
		if ts.After(nowLocal) {
			continue
		}

		// 热力图：按本地自然日匹配最近 30 天
		dayKey := ts.Format("2006-01-02")
		if idx, ok := heatmapIdx[dayKey]; ok {
			hd := &out.Heatmap[idx]
			hd.Requests++
			hd.InputTokens += ev.InputTokens
			hd.OutputTokens += ev.OutputTokens
			hd.CacheReadTokens += ev.CacheReadTokens
			tok := ev.InputTokens + ev.OutputTokens
			hd.TotalTokens += tok
			out.HeatmapTotalTokens += tok
		}

		// 顶部卡片与折线图：匹配 [trendStart, nowLocal]
		if ts.Before(trendStart) {
			continue
		}
		out.Requests++
		if ev.Success {
			out.SuccessRequests++
		} else {
			out.FailedRequests++
		}
		out.InputTokens += ev.InputTokens
		out.OutputTokens += ev.OutputTokens
		out.CacheReadTokens += ev.CacheReadTokens

		var bKey string
		if r == Overview24Hours {
			bKey = ts.Format("2006-01-02 15")
		} else {
			bKey = dayKey
		}
		if bIdx, ok := trendIdx[bKey]; ok {
			tb := &out.Trend[bIdx]
			tb.Requests++
			if ev.Success {
				tb.SuccessRequests++
			} else {
				tb.FailedRequests++
			}
			tb.InputTokens += ev.InputTokens
			tb.OutputTokens += ev.OutputTokens
			tb.CacheReadTokens += ev.CacheReadTokens
			tb.TotalTokens += ev.InputTokens + ev.OutputTokens
		}
	}

	out.TotalTokens = out.InputTokens + out.OutputTokens
	if denom := out.InputTokens + out.CacheReadTokens; denom > 0 {
		out.CacheHitRate = float64(out.CacheReadTokens) / float64(denom)
	}
	for _, hd := range out.Heatmap {
		if hd.TotalTokens > out.HeatmapMaxTokens {
			out.HeatmapMaxTokens = hd.TotalTokens
		}
	}
	return out
}
