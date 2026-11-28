package stats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStorePersistReloadAndClear(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	var notified int
	s.SetOnChange(func() { notified++ })

	now := time.Date(2026, 11, 27, 14, 30, 0, 0, time.Local)
	if err := s.Record(Event{
		Timestamp:       now,
		Model:           "deepseek/deepseek-v4.1-flash",
		WorkingDir:      `D:\CodeProject\demo-app`,
		Stream:          true,
		Status:          200,
		Success:         true,
		DurationMs:      320,
		InputTokens:     120,
		OutputTokens:    45,
		CacheReadTokens: 60,
		ToolCalls:       2,
	}); err != nil {
		t.Fatalf("Record 1: %v", err)
	}
	if notified != 1 {
		t.Fatalf("expected onChange count 1, got %d", notified)
	}

	// 模拟一行损坏的 JSONL，验证重载能跳过损坏行并恢复有效记录。
	f, err := os.OpenFile(filepath.Join(dir, EventsFileName), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open jsonl: %v", err)
	}
	_, _ = f.WriteString("{broken-json\n")
	_ = f.Close()

	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reload NewStore: %v", err)
	}
	events, ver := reloaded.Snapshot()
	if ver == 0 || len(events) != 1 {
		t.Fatalf("expected 1 reloaded event, got len=%d ver=%d", len(events), ver)
	}
	if events[0].Project != "demo-app" || events[0].CacheReadTokens != 60 || events[0].ToolCalls != 2 {
		t.Fatalf("unexpected reloaded event: %+v", events[0])
	}

	if err := reloaded.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	eventsAfter, _ := reloaded.Snapshot()
	if len(eventsAfter) != 0 {
		t.Fatalf("expected 0 events after Clear, got %d", len(eventsAfter))
	}
}

func TestAggregateRangesModelsProjectsAndHealth(t *testing.T) {
	now := time.Date(2026, 11, 27, 16, 0, 0, 0, time.Local)
	events := []Event{
		{
			Timestamp:       now.Add(-2 * time.Hour),
			Model:           "deepseek/deepseek-v4.1-flash",
			WorkingDir:      `D:\Work\alpha`,
			Project:         "alpha",
			Stream:          true,
			Status:          200,
			Success:         true,
			DurationMs:      100,
			InputTokens:     200,
			OutputTokens:    50,
			CacheReadTokens: 100,
			ToolCalls:       1,
		},
		{
			Timestamp:       now.Add(-1 * time.Hour),
			Model:           "xiaomi/mimo-v2.6-pro",
			WorkingDir:      `D:\Work\beta`,
			Project:         "beta",
			Stream:          false,
			Status:          502,
			Success:         false,
			DurationMs:      500,
			InputTokens:     40,
			OutputTokens:    0,
			CacheReadTokens: 0,
			Error:           "upstream timeout",
		},
		{
			Timestamp:       now.AddDate(0, 0, -3),
			Model:           "deepseek/deepseek-v4.1-flash",
			WorkingDir:      `D:\Work\alpha\`,
			Project:         "alpha",
			Stream:          true,
			Status:          200,
			Success:         true,
			DurationMs:      200,
			InputTokens:     300,
			OutputTokens:    100,
			CacheReadTokens: 200,
			ToolCalls:       2,
		},
		{
			Timestamp:    now.AddDate(0, 0, -15),
			Model:        "meta/muse-spark-1.3-contributor",
			WorkingDir:   ".",
			Project:      "未指定目录 (.)",
			Stream:       false,
			Status:       200,
			Success:      true,
			DurationMs:   300,
			InputTokens:  100,
			OutputTokens: 20,
		},
	}

	// 1. 今天范围（24 小时桶）
	today := Aggregate(events, Filter{Range: RangeToday, Now: now})
	if today.TotalRequests != 2 || today.SuccessRequests != 1 || today.FailedRequests != 1 {
		t.Fatalf("unexpected today counts: %+v", today)
	}
	if len(today.Buckets) != 24 {
		t.Fatalf("expected 24 hourly buckets, got %d", len(today.Buckets))
	}
	if today.Buckets[14].InputTokens != 100 || today.Buckets[14].CacheReadTokens != 100 || today.Buckets[14].CacheHitRate != 0.5 || today.Buckets[15].FailedRequests != 1 {
		t.Fatalf("unexpected hourly bucket values: h14=%+v h15=%+v", today.Buckets[14], today.Buckets[15])
	}
	if len(today.Errors) != 1 || today.Errors[0].Label != "502 上游通信异常" {
		t.Fatalf("unexpected error stats: %+v", today.Errors)
	}

	// 2. 近 7 天范围 + 项目合并（D:\Work\alpha 与 D:\Work\alpha\ 应归一为同一项目）
	week := Aggregate(events, Filter{Range: Range7Days, Now: now})
	if week.TotalRequests != 3 || len(week.Buckets) != 7 {
		t.Fatalf("unexpected 7d summary: total=%d buckets=%d", week.TotalRequests, len(week.Buckets))
	}
	if len(week.Projects) != 2 {
		t.Fatalf("expected 2 normalized projects in 7d, got %d: %+v", len(week.Projects), week.Projects)
	}
	// alpha: uncached=(100+100)=200, output=150 -> net TotalTokens = 350
	if week.Projects[0].Project != "alpha" || week.Projects[0].Requests != 2 || week.Projects[0].TotalTokens != 350 {
		t.Fatalf("unexpected top project: %+v", week.Projects[0])
	}
	// total across week: totalInput = 200+40+300 = 540, cache = 300 -> 300/540 = 0.5556
	if week.CacheHitRate < 0.55 || week.CacheHitRate > 0.56 {
		t.Fatalf("unexpected 7d cache hit rate: %v", week.CacheHitRate)
	}

	// 3. 项目过滤：仅看 alpha
	alphaOnly := Aggregate(events, Filter{Range: RangeAll, ProjectDir: `d:\work\alpha`, Now: now})
	if alphaOnly.TotalRequests != 2 || alphaOnly.TotalToolCalls != 3 || alphaOnly.P95DurationMs != 200 {
		t.Fatalf("unexpected alpha filtered summary: %+v", alphaOnly)
	}
	if len(alphaOnly.ProjectOptions) != 3 {
		t.Fatalf("expected all 3 project options preserved during filter, got %d", len(alphaOnly.ProjectOptions))
	}
}

func TestAggregateOverview24h7dAndHeatmap(t *testing.T) {
	now := time.Date(2026, 11, 28, 9, 30, 0, 0, time.Local)
	events := []Event{
		{
			Timestamp:       now.Add(-2 * time.Hour), // 07:30 today
			Model:           "deepseek/deepseek-v4.1-flash",
			Success:         true,
			InputTokens:     1000, // 总输入（含 600 缓存读取）
			OutputTokens:    100,
			CacheReadTokens: 600,
		},
		{
			Timestamp:       now.Add(-20 * time.Hour), // 13:30 yesterday (within 24h!)
			Model:           "xiaomi/mimo-v2.6-flash",
			Success:         false,
			InputTokens:     100,
			OutputTokens:    0,
			CacheReadTokens: 0,
		},
		{
			Timestamp:       now.AddDate(0, 0, -4), // 4 days ago (within 7d, outside 24h)
			Model:           "deepseek/deepseek-v4.1-flash",
			Success:         true,
			InputTokens:     1000, // 总输入（含 500 缓存读取）
			OutputTokens:    200,
			CacheReadTokens: 500,
		},
		{
			Timestamp:       now.AddDate(0, 0, -20), // 20 days ago (within 30d heatmap, outside 7d)
			Model:           "deepseek/deepseek-v4.1-flash",
			Success:         true,
			InputTokens:     1000, // 总输入（含 200 缓存读取）
			OutputTokens:    300,
			CacheReadTokens: 200,
		},
		{
			Timestamp:    now.AddDate(0, 0, -35), // outside 30d
			Model:        "deepseek/deepseek-v4.1-flash",
			Success:      true,
			InputTokens:  9999,
			OutputTokens: 9999,
		},
	}

	ov24 := AggregateOverview(events, Overview24Hours, now)
	if ov24.Requests != 2 || ov24.SuccessRequests != 1 || ov24.FailedRequests != 1 {
		t.Fatalf("unexpected 24h requests: %+v", ov24)
	}
	// 24h 净未命中输入 = (1000-600) + 100 = 500；净消耗 = 500 + 100 = 600；总上下文 = 1100
	if ov24.InputTokens != 500 || ov24.OutputTokens != 100 || ov24.TotalTokens != 600 || ov24.TotalContextTokens != 1100 || ov24.CacheReadTokens != 600 {
		t.Fatalf("unexpected 24h tokens: %+v", ov24)
	}
	// cache hit rate: 600 / 1100 = 0.5454...
	if ov24.CacheHitRate < 0.54 || ov24.CacheHitRate > 0.55 {
		t.Fatalf("unexpected 24h cache hit rate: %v", ov24.CacheHitRate)
	}
	if len(ov24.Trend) != 24 || ov24.Trend[23].Label != "09:00" || ov24.Trend[21].TotalTokens != 500 {
		t.Fatalf("unexpected 24h trend buckets: len=%d last=%+v h07=%+v", len(ov24.Trend), ov24.Trend[23], ov24.Trend[21])
	}
	if len(ov24.Heatmap) != 30 {
		t.Fatalf("expected 30 heatmap days, got %d", len(ov24.Heatmap))
	}
	// 30d net total = (400+100) + 100 + (500+200) + (800+300) = 2400, max = 1100 (from -20d)
	if ov24.HeatmapTotalTokens != 2400 || ov24.HeatmapMaxTokens != 1100 {
		t.Fatalf("unexpected 30d heatmap totals: total=%d max=%d", ov24.HeatmapTotalTokens, ov24.HeatmapMaxTokens)
	}

	ov7 := AggregateOverview(events, Overview7Days, now)
	if ov7.Requests != 3 || ov7.InputTokens != 1000 || ov7.OutputTokens != 300 || ov7.TotalTokens != 1300 || ov7.TotalContextTokens != 2100 || ov7.CacheReadTokens != 1100 {
		t.Fatalf("unexpected 7d summary: %+v", ov7)
	}
	if len(ov7.Trend) != 7 || ov7.Trend[6].Label != "11-28" || ov7.Trend[6].TotalTokens != 500 {
		t.Fatalf("unexpected 7d trend buckets: len=%d today=%+v", len(ov7.Trend), ov7.Trend[6])
	}
	// 验证 24h / 7d 首页口径与统计页 Aggregate 严格对齐。
	agg7 := Aggregate(events, Filter{Range: Range7Days, Now: now})
	if ov7.InputTokens != agg7.InputTokens || ov7.TotalTokens != agg7.TotalTokens || ov7.TotalContextTokens != agg7.TotalContextTokens {
		t.Fatalf("overview and aggregate mismatch: ov=%+v agg=%+v", ov7, agg7)
	}
}

func TestAggregateTokenBreakdownTopRequestsAndLegacyCompat(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.Local)
	events := []Event{
		{
			// 高缓存读取、低净消耗（总上下文更大）
			Timestamp:       now.Add(-2 * time.Hour),
			Model:           "deepseek/deepseek-v4.1-flash",
			WorkingDir:      `D:\Work\alpha`,
			Project:         "alpha",
			Success:         true,
			DurationMs:      300,
			InputTokens:     8500, // 总输入（未命中 500 + 缓存读取 8000）
			OutputTokens:    200,
			CacheReadTokens: 8000,
			ToolCalls:       1,
		},
		{
			// 含思考输出、低缓存命中（净消耗更大）
			Timestamp:       now.Add(-1 * time.Hour),
			Model:           "xiaomi/mimo-v2.6-pro",
			WorkingDir:      `D:\Work\beta`,
			Project:         "beta",
			Success:         true,
			DurationMs:      900,
			InputTokens:     1500, // 总输入（未命中 1200 + 缓存读取 300）
			CacheReadTokens: 300,
			OutputTokens:    1000,
			ReasoningTokens: 600,
			ToolCalls:       4,
		},
	}

	netSum := Aggregate(events, Filter{Range: RangeToday, TopSort: TopSortNetTokens, Now: now})
	if netSum.TextOutputTokens != 600 || netSum.ReasoningTokens != 600 || netSum.InputTokens != 1700 {
		t.Fatalf("unexpected token breakdown: uncached=%d text=%d reason=%d",
			netSum.InputTokens, netSum.TextOutputTokens, netSum.ReasoningTokens)
	}
	// total context = 8500 + 1500 = 10000; net = (500+1200) + 1200 = 2900; output = 1200 -> ratio = 10000/1200
	if netSum.TotalContextTokens != 10000 || netSum.TotalTokens != 2900 || netSum.TotalProcessedTokens != 11200 {
		t.Fatalf("unexpected totals: ctx=%d net=%d proc=%d", netSum.TotalContextTokens, netSum.TotalTokens, netSum.TotalProcessedTokens)
	}
	if netSum.CacheHitRate < 0.829 || netSum.CacheHitRate > 0.831 {
		t.Fatalf("unexpected cache hit rate: %v", netSum.CacheHitRate)
	}
	if netSum.InputOutputRatio < 8.3 || netSum.InputOutputRatio > 8.4 {
		t.Fatalf("unexpected input/output ratio: %v", netSum.InputOutputRatio)
	}
	if len(netSum.TopRequests) != 2 || netSum.TopRequests[0].Model != "xiaomi/mimo-v2.6-pro" {
		t.Fatalf("expected mimo first in TopSortNetTokens, got %+v", netSum.TopRequests)
	}

	ctxSum := Aggregate(events, Filter{Range: RangeToday, TopSort: TopSortTotalContext, Now: now})
	if len(ctxSum.TopRequests) != 2 || ctxSum.TopRequests[0].Model != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("expected deepseek first in TopSortTotalContext, got %+v", ctxSum.TopRequests)
	}
	// 模型排行按总吞吐降序：deepseek (8700) 排在 mimo (2500) 之前
	if len(netSum.Models) != 2 || netSum.Models[0].Model != "deepseek/deepseek-v4.1-flash" || netSum.Models[0].TotalProcessedTokens != 8700 {
		t.Fatalf("expected deepseek first by TotalProcessedTokens, got %+v", netSum.Models)
	}
	if netSum.Models[0].CacheHitRate < 0.94 || netSum.Models[0].CacheHitRate > 0.942 || netSum.Models[0].Share < 0.77 || netSum.Models[0].Share > 0.78 {
		t.Fatalf("unexpected deepseek model stats: %+v", netSum.Models[0])
	}
	if netSum.Models[1].CacheHitRate < 0.19 || netSum.Models[1].CacheHitRate > 0.21 {
		t.Fatalf("expected mimo cache hit rate 0.20, got %+v", netSum.Models[1])
	}

	// 异常/脏数据兜底：若 CacheReadTokens > InputTokens 或 ReasoningTokens > OutputTokens，应钳制避免翻倍。
	dirtySum := Aggregate([]Event{{
		Timestamp:       now,
		Model:           "deepseek/deepseek-v4.1-flash",
		Success:         true,
		InputTokens:     100,
		CacheReadTokens: 300,
		OutputTokens:    50,
		ReasoningTokens: 120,
	}}, Filter{Range: RangeToday, Now: now})
	if dirtySum.InputTokens != 0 || dirtySum.TotalContextTokens != 300 || dirtySum.CacheHitRate != 1.0 {
		t.Fatalf("unexpected dirty-data clamp: %+v", dirtySum)
	}
	if dirtySum.OutputTokens != 50 || dirtySum.TextOutputTokens != 0 || dirtySum.ReasoningTokens != 50 {
		t.Fatalf("unexpected reasoning clamp: out=%d text=%d reason=%d", dirtySum.OutputTokens, dirtySum.TextOutputTokens, dirtySum.ReasoningTokens)
	}
}

func TestStoreLoadHandlesOversizedLineAbove2MiB(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, EventsFileName)
	hugeErr := strings.Repeat("x", 2*1024*1024+1024)
	content := `{"timestamp":"2026-11-28T08:00:00Z","model":"deepseek/deepseek-v4.1-flash","success":false,"status":502,"input_tokens":10,"output_tokens":0,"error":"` + hugeErr + `"}` + "\n" +
		`{"timestamp":"2026-11-28T09:00:00Z","model":"deepseek/deepseek-v4.1-flash","success":true,"status":200,"input_tokens":50,"output_tokens":20}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write oversized events: %v", err)
	}
	s, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore with >2MiB line failed: %v", err)
	}
	events, _ := s.Snapshot()
	if len(events) != 2 || events[1].InputTokens != 50 {
		t.Fatalf("expected 2 loaded events, got %d (%+v)", len(events), events)
	}
}
