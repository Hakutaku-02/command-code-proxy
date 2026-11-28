package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreRotateLoadCleanupAndSkipLegacyLines(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 27, 17, 0, 0, 0, time.Local)

	// 预先放入 1 个 20 天前的过期日志和 1 个 3 天前的保留日志（含旧格式无 kind 行与损坏行）。
	oldFile := filepath.Join(dir, "cmdc-proxy-2026-11-01.log")
	keepFile := filepath.Join(dir, "cmdc-proxy-2026-11-24.log")
	if err := os.WriteFile(oldFile, []byte(`{"kind":"request","level":"info","request":{"method":"GET","path":"/v1/models","status":200}}`+"\n"), 0o644); err != nil {
		t.Fatalf("seed old log: %v", err)
	}
	keepLines := strings.Join([]string{
		`{"method":"GET","path":"/v1/models","status":200}`, // 改造前不含 kind 的旧格式行，应被跳过
		`{not-valid-json`, // 损坏行，应被跳过
		`{"timestamp":"2026-11-24T10:00:00Z","kind":"request","level":"info","request":{"method":"POST","path":"/v1/chat/completions","model":"keep-day","status":200,"duration_ms":12}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(keepFile, []byte(keepLines), 0o644); err != nil {
		t.Fatalf("seed keep log: %v", err)
	}

	// 单文件阈值设小（350B），触发多次分片。
	nowFn := func() time.Time { return now }
	store, err := newStoreWith(dir, DefaultMaxMemoryEntries, 350, 14, nowFn)
	if err != nil {
		t.Fatalf("newStoreWith: %v", err)
	}
	defer store.Close()

	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected expired log %s to be deleted", oldFile)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("expected non-expired log %s to stay: %v", keepFile, err)
	}

	// 写入 12 条跨分片记录，并确认重启后按最新顺序读回。
	for i := 1; i <= 12; i++ {
		err := store.RecordRequest(now.Add(time.Duration(i)*time.Second), RequestInfo{
			Method:       "POST",
			Path:         "/v1/chat/completions",
			Model:        fmt.Sprintf("model-%02d", i),
			Stream:       i%2 == 0,
			Status:       200,
			DurationMs:   int64(i * 10),
			RequestBytes: int64(i * 1024),
		}, "")
		if err != nil {
			t.Fatalf("RecordRequest %d: %v", i, err)
		}
	}

	if _, err := os.Stat(filepath.Join(dir, "cmdc-proxy-2026-11-27.001.log")); err != nil {
		t.Fatalf("expected rotated chunk .001.log: %v", err)
	}

	// 模拟重启，用同一假时钟加载最新 5 条与全部有效记录，避免系统时间跨越 14 天清理窗口。
	reopened, err := newStoreWith(dir, DefaultMaxMemoryEntries, logFileMaxBytes, 14, nowFn)
	if err != nil {
		t.Fatalf("reopen newStoreWith: %v", err)
	}
	defer reopened.Close()

	recent5, err := reopened.LoadRecent(5)
	if err != nil {
		t.Fatalf("LoadRecent(5): %v", err)
	}
	if len(recent5) != 5 {
		t.Fatalf("len(recent5)=%d, want 5", len(recent5))
	}
	if recent5[0].Request == nil || recent5[0].Request.Model != "model-12" || recent5[4].Request.Model != "model-08" {
		t.Fatalf("unexpected newest order: got %+v .. %+v", recent5[0], recent5[4])
	}

	recentAll, err := reopened.LoadRecent(100)
	if err != nil {
		t.Fatalf("LoadRecent(100): %v", err)
	}
	if len(recentAll) != 13 {
		t.Fatalf("len(recentAll)=%d, want 13 (12 today + 1 valid keep-day)", len(recentAll))
	}
	if recentAll[12].Request == nil || recentAll[12].Request.Model != "keep-day" {
		t.Fatalf("expected oldest loaded entry to be keep-day, got %+v", recentAll[12])
	}
}

func TestRecordHelpersLevelDefaultsAndTruncation(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	fields := map[string]string{"count": "3", "empty": "  "}
	if err := store.RecordAction(LevelInfo, "model.batch_toggle", "批量放行模型", "3 款", fields, ""); err != nil {
		t.Fatalf("RecordAction: %v", err)
	}
	// 外部修改原 map 不应污染已入库条目。
	fields["count"] = "999"

	longErr := strings.Repeat("错", 2000) // > 4096 bytes
	if err := store.RecordRequest(time.Now(), RequestInfo{
		Method:     "POST",
		Path:       "/v1/chat/completions",
		Model:      "deepseek/deepseek-v4.1-flash",
		Account:    "Tester",
		Stream:     true,
		Status:     502,
		DurationMs: 320,
		Stage:      "upstream",
	}, longErr); err != nil {
		t.Fatalf("RecordRequest: %v", err)
	}

	if err := store.RecordSystem(LevelWarn, "app.startup", "加载统计失败", "", "corrupt file"); err != nil {
		t.Fatalf("RecordSystem: %v", err)
	}

	snap, ver := store.Snapshot()
	if ver != 3 || len(snap) != 3 {
		t.Fatalf("unexpected snapshot: ver=%d len=%d", ver, len(snap))
	}

	// 索引 0 为最新：system warn
	if snap[0].Kind != KindSystem || snap[0].Level != LevelWarn || snap[0].Request != nil {
		t.Fatalf("unexpected system entry: %+v", snap[0])
	}
	// 索引 1 为 request error
	if snap[1].Kind != KindRequest || snap[1].Level != LevelError || snap[1].Request == nil {
		t.Fatalf("unexpected request entry: %+v", snap[1])
	}
	if !snap[1].Request.Stream || snap[1].Request.Stage != "upstream" || snap[1].Request.Account != "Tester" {
		t.Fatalf("expected stream/stage/account preserved, got %+v", snap[1].Request)
	}
	if !strings.HasSuffix(snap[1].Error, truncatedSuffix) || len(snap[1].Error) > maxStoredErrorBytes {
		t.Fatalf("expected UTF-8 truncated error within %d bytes, got len=%d", maxStoredErrorBytes, len(snap[1].Error))
	}
	// 索引 2 为 action info
	if snap[2].Kind != KindAction || snap[2].Level != LevelInfo || snap[2].Fields["count"] != "3" {
		t.Fatalf("unexpected action entry or fields mutated: %+v", snap[2])
	}

	// 重启回读确认持久化字段完整保留且截断结果幂等（不会二次拼接截断后缀）。
	reopened, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reopen NewStore: %v", err)
	}
	defer reopened.Close()
	reSnap, _ := reopened.Snapshot()
	if len(reSnap) != 3 || reSnap[1].Request == nil || reSnap[1].Request.Stage != "upstream" || !reSnap[1].Request.Stream {
		t.Fatalf("expected persisted stage/stream after reopen, got %+v", reSnap)
	}
	if reSnap[1].Error != snap[1].Error {
		t.Fatalf("expected idempotent truncated error across reload, got len=%d vs %d", len(reSnap[1].Error), len(snap[1].Error))
	}
}

func TestMemoryCapClearAndPureMemoryMode(t *testing.T) {
	// 1. 纯内存模式
	memStore, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore empty: %v", err)
	}
	changes := 0
	memStore.SetOnChange(func() { changes++ })

	for i := 1; i <= 5; i++ {
		if err := memStore.RecordAction(LevelInfo, "test.act", fmt.Sprintf("msg-%d", i), "", nil, ""); err != nil {
			t.Fatalf("RecordAction: %v", err)
		}
	}
	recent, err := memStore.LoadRecent(3)
	if err != nil || len(recent) != 3 || recent[0].Message != "msg-5" {
		t.Fatalf("unexpected pure memory LoadRecent: err=%v entries=%+v", err, recent)
	}
	if changes != 5 {
		t.Fatalf("expected 5 onChange callbacks, got %d", changes)
	}

	// 2. 带磁盘的窗口上限 + ClearMemory 不删磁盘
	dir := t.TempDir()
	diskStore, err := newStoreWith(dir, 3, logFileMaxBytes, 14, time.Now)
	if err != nil {
		t.Fatalf("newStoreWith: %v", err)
	}
	defer diskStore.Close()

	for i := 1; i <= 5; i++ {
		if err := diskStore.RecordSystem(LevelInfo, "sys.tick", fmt.Sprintf("tick-%d", i), "", ""); err != nil {
			t.Fatalf("RecordSystem: %v", err)
		}
	}
	snap, _ := diskStore.Snapshot()
	if len(snap) != 3 || snap[0].Message != "tick-5" || snap[2].Message != "tick-3" {
		t.Fatalf("expected memory cap=3 keeping newest 3, got %+v", snap)
	}

	diskStore.ClearMemory()
	afterClear, _ := diskStore.Snapshot()
	if len(afterClear) != 0 {
		t.Fatalf("expected 0 memory entries after ClearMemory, got %d", len(afterClear))
	}
	persisted, err := diskStore.LoadRecent(10)
	if err != nil || len(persisted) != 5 {
		t.Fatalf("expected disk entries preserved after ClearMemory, err=%v len=%d", err, len(persisted))
	}

	// 3. Close 后再写入应被忽略，不再重新打开句柄或追加日志。
	diskChanges := 0
	diskStore.SetOnChange(func() { diskChanges++ })
	if err := diskStore.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := diskStore.RecordSystem(LevelWarn, "sys.late", "after close", "", "late err"); err != nil {
		t.Fatalf("RecordSystem after Close: %v", err)
	}
	if diskChanges != 0 {
		t.Fatalf("expected no onChange after Close, got %d", diskChanges)
	}
	if diskStore.activeFile != nil {
		t.Fatal("expected activeFile to stay nil after Close")
	}
	afterClose, err := diskStore.LoadRecent(10)
	if err != nil || len(afterClose) != 5 {
		t.Fatalf("expected no new disk entries after Close, err=%v len=%d", err, len(afterClose))
	}
}

func TestReadEntriesHandlesOversizedLineAbove1MiB(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	logPath := filepath.Join(dir, fmt.Sprintf("%s%s%s", logFilePrefix, now.Format("2006-01-02"), logFileExt))
	hugeMsg := strings.Repeat("x", 1500*1024) // > 1 MiB 原 bufio.Scanner 默认上线
	content := strings.Join([]string{
		fmt.Sprintf(`{"timestamp":"2026-11-28T01:00:00Z","kind":"system","level":"info","message":%q}`, hugeMsg),
		`{"timestamp":"2026-11-28T02:00:00Z","kind":"action","level":"info","action":"tail.ok","message":"after oversized line"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write oversized log: %v", err)
	}

	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore failed on >1MiB line: %v", err)
	}
	defer store.Close()

	entries, err := store.LoadRecent(10)
	if err != nil {
		t.Fatalf("LoadRecent failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries across >1MiB line, got %d", len(entries))
	}
	if entries[0].Message != "after oversized line" || len(entries[1].Message) != maxStoredMessageBytes || !strings.HasSuffix(entries[1].Message, truncatedSuffix) {
		t.Fatalf("unexpected entries loaded: newest=%q hugeLen=%d", entries[0].Message, len(entries[1].Message))
	}
}
