package stats

import (
	"os"
	"path/filepath"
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
	if today.Buckets[14].InputTokens != 200 || today.Buckets[15].FailedRequests != 1 {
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
	if week.Projects[0].Project != "alpha" || week.Projects[0].Requests != 2 || week.Projects[0].TotalTokens != 650 {
		t.Fatalf("unexpected top project: %+v", week.Projects[0])
	}
	// alpha: cache=300, input=500 -> hit rate = 300/800 = 0.375
	if week.CacheHitRate < 0.31 || week.CacheHitRate > 0.36 {
		// total across week: input = 200+40+300 = 540, cache = 300 -> 300/840 = 0.3571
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
