package proxy

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileLoggerRotateLoadAndCleanup(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 27, 17, 0, 0, 0, time.Local)

	// 预先放入 1 个 20 天前的过期日志和 1 个 3 天前的保留日志。
	oldFile := filepath.Join(dir, "cmdc-proxy-2026-11-01.log")
	keepFile := filepath.Join(dir, "cmdc-proxy-2026-11-24.log")
	if err := os.WriteFile(oldFile, []byte(`{"method":"GET","path":"/v1/models","status":200}`+"\n"), 0o644); err != nil {
		t.Fatalf("seed old log: %v", err)
	}
	if err := os.WriteFile(keepFile, []byte(`{"method":"GET","path":"/v1/models","status":200,"model":"keep-day"}`+"\n"), 0o644); err != nil {
		t.Fatalf("seed keep log: %v", err)
	}

	// 单文件阈值设小（350B），触发多次分片。
	logger, err := newFileLoggerWith(dir, 350, 14, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newFileLoggerWith: %v", err)
	}
	defer logger.Close()

	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected expired log %s to be deleted", oldFile)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("expected non-expired log %s to stay: %v", keepFile, err)
	}

	// 写入 12 条跨分片记录（每条约 150B），并确认重启后按最新顺序读回。
	for i := 1; i <= 12; i++ {
		err := logger.Append(LogEntry{
			Timestamp:    now.Add(time.Duration(i) * time.Second),
			Method:       "POST",
			Path:         "/v1/chat/completions",
			Model:        fmt.Sprintf("model-%02d", i),
			Status:       200,
			DurationMs:   int64(i * 10),
			RequestBytes: int64(i * 1024),
		})
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}

	if _, err := os.Stat(filepath.Join(dir, "cmdc-proxy-2026-11-27.001.log")); err != nil {
		t.Fatalf("expected rotated chunk .001.log: %v", err)
	}

	// 模拟重启，用新的 FileLogger 加载最新 5 条与全部记录。
	reopened, err := NewFileLogger(dir)
	if err != nil {
		t.Fatalf("reopen NewFileLogger: %v", err)
	}
	defer reopened.Close()

	recent5, err := reopened.LoadRecent(5)
	if err != nil {
		t.Fatalf("LoadRecent(5): %v", err)
	}
	if len(recent5) != 5 {
		t.Fatalf("len(recent5)=%d, want 5", len(recent5))
	}
	if recent5[0].Model != "model-12" || recent5[4].Model != "model-08" {
		t.Fatalf("unexpected newest order: got %s .. %s", recent5[0].Model, recent5[4].Model)
	}

	recentAll, err := reopened.LoadRecent(100)
	if err != nil {
		t.Fatalf("LoadRecent(100): %v", err)
	}
	if len(recentAll) != 13 {
		t.Fatalf("len(recentAll)=%d, want 13 (12 today + 1 keep-day)", len(recentAll))
	}
	if recentAll[12].Model != "keep-day" {
		t.Fatalf("expected oldest loaded entry to be keep-day, got %+v", recentAll[12])
	}
}
