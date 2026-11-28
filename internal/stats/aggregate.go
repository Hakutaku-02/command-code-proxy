package stats

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// TimeRange 定义统计时间窗口。
type TimeRange int

const (
	RangeToday TimeRange = iota
	Range7Days
	Range30Days
	RangeAll
)

// ProjectSort 定义项目统计排行排序方式。
type ProjectSort int

const (
	SortByTokens ProjectSort = iota
	SortByRequests
	SortByAvgDuration
)

// TopSort 定义高消耗请求 Top 榜的排序口径。
type TopSort int

const (
	TopSortNetTokens    TopSort = iota // 按净消耗（新输入 + 缓存写入 + 总输出）
	TopSortTotalContext                // 按总上下文与吞吐体量（含缓存读取）
)

// Filter 指定聚合查询的时间窗口、项目过滤和基准时间。
type Filter struct {
	Range       TimeRange
	ProjectDir  string // 为空表示全部项目；非空时按 WorkingDir 精确匹配（Windows 路径大小写不敏感）。
	ProjectSort ProjectSort
	TopSort     TopSort
	Now         time.Time
}

// TimeBucket 表示趋势图上的单个时间分桶。
type TimeBucket struct {
	Key              string
	Label            string
	Requests         int64
	SuccessRequests  int64
	FailedRequests   int64
	InputTokens      int64
	OutputTokens     int64
	TextOutputTokens int64
	ReasoningTokens  int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	TotalTokens      int64
	CacheHitRate     float64
}

// ModelStat 汇总单个模型的调用量与 Token 构成。
type ModelStat struct {
	Model              string
	Requests           int64
	SuccessRequests    int64
	FailedRequests     int64
	InputTokens        int64
	OutputTokens       int64
	TextOutputTokens   int64
	ReasoningTokens    int64
	CacheReadTokens    int64
	CacheWriteTokens   int64
	TotalTokens        int64
	TotalContextTokens int64
	CacheHitRate       float64
	AvgContextTokens   float64
	AvgOutputTokens    float64
	AvgDurationMs      float64
	Share              float64 // 占当前筛选下总 Token 比例（总 Token 为 0 时按请求占比）。
}

// ProjectStat 汇总单个项目（工作目录）的用量与健康指标。
type ProjectStat struct {
	WorkingDir         string
	Project            string
	Requests           int64
	SuccessRequests    int64
	FailedRequests     int64
	SuccessRate        float64
	InputTokens        int64
	OutputTokens       int64
	TextOutputTokens   int64
	ReasoningTokens    int64
	CacheReadTokens    int64
	CacheWriteTokens   int64
	TotalTokens        int64
	TotalContextTokens int64
	ToolCalls          int64
	CacheHitRate       float64
	AvgContextTokens   float64
	AvgDurationMs      float64
	Share              float64
}

// TopRequestStat 表示高消耗单次请求明细。
type TopRequestStat struct {
	Timestamp          time.Time
	Model              string
	WorkingDir         string
	Project            string
	DurationMs         int64
	ToolCalls          int
	Success            bool
	InputTokens        int64
	CacheWriteTokens   int64
	CacheReadTokens    int64
	OutputTokens       int64
	TextOutputTokens   int64
	ReasoningTokens    int64
	NetTokens          int64 // 新输入 + 缓存写入 + 总输出
	TotalContextTokens int64 // 新输入 + 缓存写入 + 缓存读取 + 总输出
}

// ErrorStat 汇总错误/状态码分类统计。
type ErrorStat struct {
	Label string
	Count int64
}

// ProjectOption 描述项目筛选下拉选项。
type ProjectOption struct {
	WorkingDir string
	Label      string
	Requests   int64
}

// Summary 保存给定筛选条件下的全部聚合结果，供界面直接渲染。
type Summary struct {
	TotalRequests   int64
	SuccessRequests int64
	FailedRequests  int64
	SuccessRate     float64
	StreamRequests  int64
	StreamRate      float64

	InputTokens          int64
	OutputTokens         int64
	TextOutputTokens     int64
	ReasoningTokens      int64
	CacheReadTokens      int64
	CacheWriteTokens     int64
	TotalTokens          int64 // 净消耗：新输入 + 缓存写入 + 总输出
	TotalContextTokens   int64 // 总输入上下文：新输入 + 缓存写入 + 缓存读取
	TotalProcessedTokens int64 // 全景吞吐：总输入上下文 + 总输出
	CacheHitRate         float64
	AvgContextPerReq     float64
	AvgOutputPerReq      float64
	InputOutputRatio     float64
	TotalToolCalls       int64

	AvgDurationMs float64
	P50DurationMs int64
	P95DurationMs int64

	Buckets        []TimeBucket
	Models         []ModelStat
	Projects       []ProjectStat
	TopRequests    []TopRequestStat
	ProjectOptions []ProjectOption
	Errors         []ErrorStat
}

// Aggregate 按时间范围和项目筛选对原始事件做完整聚合计算。
func Aggregate(events []Event, f Filter) Summary {
	now := f.Now
	if now.IsZero() {
		now = time.Now()
	}
	nowLocal := now.In(time.Local)
	start, end := timeWindowBounds(f.Range, nowLocal)

	// 先筛选时间范围内的事件，生成项目下拉列表（即使当前选定了某个项目也能看到所有可选项目）。
	inWindow := make([]Event, 0, len(events))
	projCounts := make(map[string]*ProjectOption)
	var minTS, maxTS time.Time

	for _, ev := range events {
		ts := ev.Timestamp.In(time.Local)
		if !start.IsZero() && ts.Before(start) {
			continue
		}
		if !end.IsZero() && ts.After(end) {
			continue
		}
		inWindow = append(inWindow, ev)
		if minTS.IsZero() || ts.Before(minTS) {
			minTS = ts
		}
		if maxTS.IsZero() || ts.After(maxTS) {
			maxTS = ts
		}
		key := projectKey(ev.WorkingDir)
		opt, ok := projCounts[key]
		if !ok {
			opt = &ProjectOption{WorkingDir: ev.WorkingDir, Label: ev.Project}
			projCounts[key] = opt
		}
		opt.Requests++
	}

	var out Summary
	out.ProjectOptions = buildProjectOptions(projCounts)

	wantProjKey := projectKey(f.ProjectDir)
	filtered := make([]Event, 0, len(inWindow))
	durations := make([]int64, 0, len(inWindow))
	var durationSum int64

	modelMap := make(map[string]*ModelStat)
	projMap := make(map[string]*ProjectStat)
	errMap := make(map[string]int64)
	var modelDurSum = make(map[string]int64)
	var projDurSum = make(map[string]int64)

	for _, ev := range inWindow {
		if wantProjKey != "" && projectKey(ev.WorkingDir) != wantProjKey {
			continue
		}
		filtered = append(filtered, ev)

		out.TotalRequests++
		if ev.Success {
			out.SuccessRequests++
		} else {
			out.FailedRequests++
			errLabel := classifyError(ev)
			errMap[errLabel]++
		}
		if ev.Stream {
			out.StreamRequests++
		}

		textOut, reasoning := splitOutputTokens(ev.OutputTokens, ev.ReasoningTokens)
		outTotal := textOut + reasoning
		netTok := ev.InputTokens + ev.CacheWriteTokens + outTotal
		ctxTok := ev.InputTokens + ev.CacheWriteTokens + ev.CacheReadTokens

		out.InputTokens += ev.InputTokens
		out.OutputTokens += outTotal
		out.TextOutputTokens += textOut
		out.ReasoningTokens += reasoning
		out.CacheReadTokens += ev.CacheReadTokens
		out.CacheWriteTokens += ev.CacheWriteTokens
		out.TotalToolCalls += int64(ev.ToolCalls)
		durationSum += ev.DurationMs
		durations = append(durations, ev.DurationMs)

		// 模型维度
		ms, ok := modelMap[ev.Model]
		if !ok {
			ms = &ModelStat{Model: ev.Model}
			modelMap[ev.Model] = ms
		}
		ms.Requests++
		if ev.Success {
			ms.SuccessRequests++
		} else {
			ms.FailedRequests++
		}
		ms.InputTokens += ev.InputTokens
		ms.OutputTokens += outTotal
		ms.TextOutputTokens += textOut
		ms.ReasoningTokens += reasoning
		ms.CacheReadTokens += ev.CacheReadTokens
		ms.CacheWriteTokens += ev.CacheWriteTokens
		ms.TotalTokens += netTok
		ms.TotalContextTokens += ctxTok
		modelDurSum[ev.Model] += ev.DurationMs

		// 项目维度
		pkey := projectKey(ev.WorkingDir)
		ps, ok := projMap[pkey]
		if !ok {
			ps = &ProjectStat{WorkingDir: ev.WorkingDir, Project: ev.Project}
			projMap[pkey] = ps
		}
		ps.Requests++
		if ev.Success {
			ps.SuccessRequests++
		} else {
			ps.FailedRequests++
		}
		ps.InputTokens += ev.InputTokens
		ps.OutputTokens += outTotal
		ps.TextOutputTokens += textOut
		ps.ReasoningTokens += reasoning
		ps.CacheReadTokens += ev.CacheReadTokens
		ps.CacheWriteTokens += ev.CacheWriteTokens
		ps.TotalTokens += netTok
		ps.TotalContextTokens += ctxTok
		ps.ToolCalls += int64(ev.ToolCalls)
		projDurSum[pkey] += ev.DurationMs
	}

	out.TotalTokens = out.InputTokens + out.CacheWriteTokens + out.OutputTokens
	out.TotalContextTokens = out.InputTokens + out.CacheWriteTokens + out.CacheReadTokens
	out.TotalProcessedTokens = out.TotalContextTokens + out.OutputTokens
	if out.TotalRequests > 0 {
		out.SuccessRate = float64(out.SuccessRequests) / float64(out.TotalRequests)
		out.StreamRate = float64(out.StreamRequests) / float64(out.TotalRequests)
		out.AvgDurationMs = float64(durationSum) / float64(out.TotalRequests)
		out.AvgContextPerReq = float64(out.TotalContextTokens) / float64(out.TotalRequests)
		out.AvgOutputPerReq = float64(out.OutputTokens) / float64(out.TotalRequests)
		out.P50DurationMs = percentile(durations, 0.50)
		out.P95DurationMs = percentile(durations, 0.95)
	}
	if out.OutputTokens > 0 {
		out.InputOutputRatio = float64(out.TotalContextTokens) / float64(out.OutputTokens)
	}
	out.CacheHitRate = calcCacheHitRate(out.InputTokens, out.CacheWriteTokens, out.CacheReadTokens)

	out.Buckets = buildBuckets(filtered, f.Range, nowLocal, minTS, maxTS)
	out.Models = buildModelStats(modelMap, modelDurSum, out.TotalTokens, out.TotalRequests)
	out.Projects = buildProjectStats(projMap, projDurSum, out.TotalTokens, out.TotalRequests, f.ProjectSort)
	out.TopRequests = buildTopRequests(filtered, f.TopSort, 10)
	out.Errors = buildErrorStats(errMap)
	return out
}

func timeWindowBounds(r TimeRange, nowLocal time.Time) (start, end time.Time) {
	y, m, d := nowLocal.Date()
	todayStart := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	switch r {
	case RangeToday:
		return todayStart, todayStart.Add(24 * time.Hour).Add(-time.Nanosecond)
	case Range7Days:
		return todayStart.AddDate(0, 0, -6), todayStart.Add(24 * time.Hour).Add(-time.Nanosecond)
	case Range30Days:
		return todayStart.AddDate(0, 0, -29), todayStart.Add(24 * time.Hour).Add(-time.Nanosecond)
	default:
		return time.Time{}, time.Time{}
	}
}

func buildBuckets(events []Event, r TimeRange, nowLocal, minTS, maxTS time.Time) []TimeBucket {
	granularity := "day"
	switch r {
	case RangeToday:
		granularity = "hour"
	case RangeAll:
		if len(events) > 0 {
			span := maxTS.Sub(minTS)
			if span <= 48*time.Hour {
				granularity = "hour"
			} else if span > 90*24*time.Hour {
				granularity = "month"
			}
		}
	}

	var buckets []TimeBucket
	idxByKey := make(map[string]int)

	addSlot := func(key, label string) {
		if _, exists := idxByKey[key]; exists {
			return
		}
		idxByKey[key] = len(buckets)
		buckets = append(buckets, TimeBucket{Key: key, Label: label})
	}

	y, m, d := nowLocal.Date()
	todayStart := time.Date(y, m, d, 0, 0, 0, 0, time.Local)

	switch r {
	case RangeToday:
		for h := 0; h < 24; h++ {
			t := todayStart.Add(time.Duration(h) * time.Hour)
			addSlot(t.Format("2006-01-02 15"), fmt.Sprintf("%02d:00", h))
		}
	case Range7Days:
		for i := 6; i >= 0; i-- {
			t := todayStart.AddDate(0, 0, -i)
			addSlot(t.Format("2006-01-02"), t.Format("01-02"))
		}
	case Range30Days:
		for i := 29; i >= 0; i-- {
			t := todayStart.AddDate(0, 0, -i)
			addSlot(t.Format("2006-01-02"), t.Format("01-02"))
		}
	case RangeAll:
		if len(events) > 0 {
			switch granularity {
			case "hour":
				cur := time.Date(minTS.Year(), minTS.Month(), minTS.Day(), minTS.Hour(), 0, 0, 0, time.Local)
				end := time.Date(maxTS.Year(), maxTS.Month(), maxTS.Day(), maxTS.Hour(), 0, 0, 0, time.Local)
				for !cur.After(end) {
					addSlot(cur.Format("2006-01-02 15"), cur.Format("01-02 15h"))
					cur = cur.Add(time.Hour)
				}
			case "day":
				cur := time.Date(minTS.Year(), minTS.Month(), minTS.Day(), 0, 0, 0, 0, time.Local)
				end := time.Date(maxTS.Year(), maxTS.Month(), maxTS.Day(), 0, 0, 0, 0, time.Local)
				for !cur.After(end) {
					addSlot(cur.Format("2006-01-02"), cur.Format("01-02"))
					cur = cur.AddDate(0, 0, 1)
				}
			default:
				cur := time.Date(minTS.Year(), minTS.Month(), 1, 0, 0, 0, 0, time.Local)
				end := time.Date(maxTS.Year(), maxTS.Month(), 1, 0, 0, 0, 0, time.Local)
				for !cur.After(end) {
					addSlot(cur.Format("2006-01"), cur.Format("2006-01"))
					cur = cur.AddDate(0, 1, 0)
				}
			}
		}
	}

	for _, ev := range events {
		ts := ev.Timestamp.In(time.Local)
		var key, label string
		switch granularity {
		case "hour":
			key = ts.Format("2006-01-02 15")
			if r == RangeToday {
				label = fmt.Sprintf("%02d:00", ts.Hour())
			} else {
				label = ts.Format("01-02 15h")
			}
		case "month":
			key = ts.Format("2006-01")
			label = key
		default:
			key = ts.Format("2006-01-02")
			label = ts.Format("01-02")
		}
		idx, ok := idxByKey[key]
		if !ok {
			addSlot(key, label)
			idx = idxByKey[key]
		}
		b := &buckets[idx]
		textOut, reasoning := splitOutputTokens(ev.OutputTokens, ev.ReasoningTokens)
		outTotal := textOut + reasoning
		b.Requests++
		if ev.Success {
			b.SuccessRequests++
		} else {
			b.FailedRequests++
		}
		b.InputTokens += ev.InputTokens
		b.OutputTokens += outTotal
		b.TextOutputTokens += textOut
		b.ReasoningTokens += reasoning
		b.CacheReadTokens += ev.CacheReadTokens
		b.CacheWriteTokens += ev.CacheWriteTokens
		b.TotalTokens += ev.InputTokens + ev.CacheWriteTokens + outTotal
	}
	for i := range buckets {
		buckets[i].CacheHitRate = calcCacheHitRate(buckets[i].InputTokens, buckets[i].CacheWriteTokens, buckets[i].CacheReadTokens)
	}
	return buckets
}

func buildModelStats(m map[string]*ModelStat, durSum map[string]int64, totalTokens, totalReqs int64) []ModelStat {
	out := make([]ModelStat, 0, len(m))
	for k, v := range m {
		if v.Requests > 0 {
			v.AvgDurationMs = float64(durSum[k]) / float64(v.Requests)
			v.AvgContextTokens = float64(v.TotalContextTokens) / float64(v.Requests)
			v.AvgOutputTokens = float64(v.OutputTokens) / float64(v.Requests)
		}
		v.CacheHitRate = calcCacheHitRate(v.InputTokens, v.CacheWriteTokens, v.CacheReadTokens)
		if totalTokens > 0 {
			v.Share = float64(v.TotalTokens) / float64(totalTokens)
		} else if totalReqs > 0 {
			v.Share = float64(v.Requests) / float64(totalReqs)
		}
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Model < out[j].Model
	})
	return out
}

func buildProjectStats(m map[string]*ProjectStat, durSum map[string]int64, totalTokens, totalReqs int64, sortBy ProjectSort) []ProjectStat {
	out := make([]ProjectStat, 0, len(m))
	for k, v := range m {
		if v.Requests > 0 {
			v.SuccessRate = float64(v.SuccessRequests) / float64(v.Requests)
			v.AvgDurationMs = float64(durSum[k]) / float64(v.Requests)
			v.AvgContextTokens = float64(v.TotalContextTokens) / float64(v.Requests)
		}
		v.CacheHitRate = calcCacheHitRate(v.InputTokens, v.CacheWriteTokens, v.CacheReadTokens)
		if totalTokens > 0 {
			v.Share = float64(v.TotalTokens) / float64(totalTokens)
		} else if totalReqs > 0 {
			v.Share = float64(v.Requests) / float64(totalReqs)
		}
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		switch sortBy {
		case SortByRequests:
			if out[i].Requests != out[j].Requests {
				return out[i].Requests > out[j].Requests
			}
		case SortByAvgDuration:
			if out[i].AvgDurationMs != out[j].AvgDurationMs {
				return out[i].AvgDurationMs > out[j].AvgDurationMs
			}
		default:
			if out[i].TotalTokens != out[j].TotalTokens {
				return out[i].TotalTokens > out[j].TotalTokens
			}
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].WorkingDir < out[j].WorkingDir
	})
	return out
}

func buildProjectOptions(m map[string]*ProjectOption) []ProjectOption {
	out := make([]ProjectOption, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Label < out[j].Label
	})
	return out
}

func buildErrorStats(m map[string]int64) []ErrorStat {
	out := make([]ErrorStat, 0, len(m))
	for k, v := range m {
		out = append(out, ErrorStat{Label: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Label < out[j].Label
	})
	return out
}

func classifyError(ev Event) string {
	switch ev.Status {
	case 400:
		if strings.Contains(ev.Error, "未在网关放行列表") {
			return "400 模型未放行"
		}
		return "400 请求参数错误"
	case 401, 403:
		return fmt.Sprintf("%d 认证/权限失败", ev.Status)
	case 429:
		return "429 触发限流"
	case 502, 503, 504:
		return fmt.Sprintf("%d 上游通信异常", ev.Status)
	default:
		if ev.Status >= 400 {
			return fmt.Sprintf("HTTP %d 错误", ev.Status)
		}
		if ev.Error != "" {
			return "流式/解析异常"
		}
		return "未知错误"
	}
}

func percentile(vals []int64, p float64) int64 {
	if len(vals) == 0 {
		return 0
	}
	sorted := make([]int64, len(vals))
	copy(sorted, vals)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	idx := int(float64(len(sorted)-1)*p + 0.5)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func splitOutputTokens(outputTokens, reasoningTokens int64) (textTokens, reasoning int64) {
	if reasoningTokens <= 0 {
		return outputTokens, 0
	}
	if reasoningTokens <= outputTokens {
		return outputTokens - reasoningTokens, reasoningTokens
	}
	return outputTokens, reasoningTokens
}

func calcCacheHitRate(inputTokens, cacheWriteTokens, cacheReadTokens int64) float64 {
	denom := inputTokens + cacheWriteTokens + cacheReadTokens
	if denom <= 0 || cacheReadTokens <= 0 {
		return 0
	}
	return float64(cacheReadTokens) / float64(denom)
}

func buildTopRequests(events []Event, sortBy TopSort, limit int) []TopRequestStat {
	if len(events) == 0 || limit <= 0 {
		return nil
	}
	out := make([]TopRequestStat, 0, len(events))
	for _, ev := range events {
		textOut, reasoning := splitOutputTokens(ev.OutputTokens, ev.ReasoningTokens)
		outTotal := textOut + reasoning
		net := ev.InputTokens + ev.CacheWriteTokens + outTotal
		totalCtx := net + ev.CacheReadTokens
		out = append(out, TopRequestStat{
			Timestamp:          ev.Timestamp.In(time.Local),
			Model:              ev.Model,
			WorkingDir:         ev.WorkingDir,
			Project:            ev.Project,
			DurationMs:         ev.DurationMs,
			ToolCalls:          ev.ToolCalls,
			Success:            ev.Success,
			InputTokens:        ev.InputTokens,
			CacheWriteTokens:   ev.CacheWriteTokens,
			CacheReadTokens:    ev.CacheReadTokens,
			OutputTokens:       outTotal,
			TextOutputTokens:   textOut,
			ReasoningTokens:    reasoning,
			NetTokens:          net,
			TotalContextTokens: totalCtx,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if sortBy == TopSortTotalContext {
			if out[i].TotalContextTokens != out[j].TotalContextTokens {
				return out[i].TotalContextTokens > out[j].TotalContextTokens
			}
			if out[i].NetTokens != out[j].NetTokens {
				return out[i].NetTokens > out[j].NetTokens
			}
		} else {
			if out[i].NetTokens != out[j].NetTokens {
				return out[i].NetTokens > out[j].NetTokens
			}
			if out[i].TotalContextTokens != out[j].TotalContextTokens {
				return out[i].TotalContextTokens > out[j].TotalContextTokens
			}
		}
		return out[i].Timestamp.After(out[j].Timestamp)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func projectKey(dir string) string {
	d := strings.TrimSpace(dir)
	if d == "" {
		return ""
	}
	d = strings.ReplaceAll(d, "\\", "/")
	if d != "/" {
		d = strings.TrimRight(d, "/")
	}
	return strings.ToLower(d)
}
