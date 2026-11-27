package proxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	logFilePrefix       = "cmdc-proxy-"
	logFileExt          = ".log"
	logFileMaxBytes     = 20 * 1024 * 1024 // 单文件超过 20 MiB 自动切分
	logRetentionDays    = 14               // 默认清理 14 天前的旧日志
	maxStoredErrorBytes = 4096             // 单条错误摘要持久化上限
)

// FileLogger 将 LogEntry 按行追加写入按天切分的 JSONL 日志文件，并支持分片轮转与启动回读。
type FileLogger struct {
	dir           string
	maxFileBytes  int64
	retentionDays int
	nowFn         func() time.Time

	mu         sync.Mutex
	activeDay  string
	activeFile *os.File
	activeSize int64
}

// NewFileLogger 初始化日志目录、清理过期日志并返回可用的文件日志器。
func NewFileLogger(dir string) (*FileLogger, error) {
	return newFileLoggerWith(dir, logFileMaxBytes, logRetentionDays, time.Now)
}

func newFileLoggerWith(dir string, maxFileBytes int64, retentionDays int, nowFn func() time.Time) (*FileLogger, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("日志目录不能为空")
	}
	if maxFileBytes <= 0 {
		maxFileBytes = logFileMaxBytes
	}
	if retentionDays <= 0 {
		retentionDays = logRetentionDays
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	l := &FileLogger{
		dir:           dir,
		maxFileBytes:  maxFileBytes,
		retentionDays: retentionDays,
		nowFn:         nowFn,
	}
	l.mu.Lock()
	l.cleanupExpiredLocked()
	l.mu.Unlock()
	return l, nil
}

// Dir 返回当前持久化日志所在目录。
func (l *FileLogger) Dir() string {
	return l.dir
}

// Append 将单条日志以 JSONL 形式立即写入磁盘；超过单文件上限时自动分片。
func (l *FileLogger) Append(entry LogEntry) error {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = l.nowFn()
	}
	entry.Error = truncateUTF8(entry.Error, maxStoredErrorBytes)

	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	line := append(raw, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()

	day := entry.Timestamp.Local().Format("2006-01-02")
	if l.activeDay != "" && l.activeDay != day {
		l.closeActiveLocked()
		l.cleanupExpiredLocked()
	}
	if err := l.ensureOpenLocked(day); err != nil {
		return err
	}
	if l.activeSize > 0 && l.activeSize+int64(len(line)) > l.maxFileBytes {
		if err := l.rotateActiveLocked(day); err != nil {
			return err
		}
	}
	n, err := l.activeFile.Write(line)
	l.activeSize += int64(n)
	return err
}

// LoadRecent 按时间从新到旧读取最近 limit 条日志（返回切片索引 0 为最新）。
func (l *FileLogger) LoadRecent(limit int) ([]LogEntry, error) {
	if limit <= 0 {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	files, err := l.listLogFilesLocked()
	if err != nil {
		return nil, err
	}
	out := make([]LogEntry, 0, limit)
	for _, f := range files {
		if len(out) >= limit {
			break
		}
		entries, err := readEntriesNewestFirst(f.path, limit-len(out))
		if err != nil {
			continue
		}
		out = append(out, entries...)
	}
	return out, nil
}

// Close 关闭当前打开的日志文件句柄。
func (l *FileLogger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closeActiveLocked()
}

func (l *FileLogger) activePath(day string) string {
	return filepath.Join(l.dir, logFilePrefix+day+logFileExt)
}

func (l *FileLogger) ensureOpenLocked(day string) error {
	if l.activeFile != nil && l.activeDay == day {
		return nil
	}
	l.closeActiveLocked()
	path := l.activePath(day)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	var size int64
	if info, err := f.Stat(); err == nil {
		size = info.Size()
	}
	l.activeDay = day
	l.activeFile = f
	l.activeSize = size
	return nil
}

func (l *FileLogger) closeActiveLocked() error {
	var err error
	if l.activeFile != nil {
		err = l.activeFile.Close()
		l.activeFile = nil
	}
	l.activeDay = ""
	l.activeSize = 0
	return err
}

func (l *FileLogger) rotateActiveLocked(day string) error {
	activePath := l.activePath(day)
	if err := l.closeActiveLocked(); err != nil {
		return err
	}
	nextSeq := l.nextSeqForDayLocked(day)
	rotatedPath := filepath.Join(l.dir, fmt.Sprintf("%s%s.%03d%s", logFilePrefix, day, nextSeq, logFileExt))
	if err := os.Rename(activePath, rotatedPath); err != nil {
		return err
	}
	return l.ensureOpenLocked(day)
}

func (l *FileLogger) nextSeqForDayLocked(day string) int {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return 1
	}
	maxSeq := 0
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		fDay, seq, ok := parseLogFileName(de.Name())
		if ok && fDay == day && seq < math.MaxInt && seq > maxSeq {
			maxSeq = seq
		}
	}
	return maxSeq + 1
}

func (l *FileLogger) cleanupExpiredLocked() {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return
	}
	now := l.nowFn().Local()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	cutoff := today.AddDate(0, 0, -l.retentionDays)

	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		dayStr, _, ok := parseLogFileName(de.Name())
		if !ok {
			continue
		}
		dayTime, err := time.ParseInLocation("2006-01-02", dayStr, now.Location())
		if err != nil {
			continue
		}
		if dayTime.Before(cutoff) {
			_ = os.Remove(filepath.Join(l.dir, de.Name()))
		}
	}
}

type logFileMeta struct {
	path string
	day  string
	seq  int
}

func (l *FileLogger) listLogFilesLocked() ([]logFileMeta, error) {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return nil, err
	}
	var out []logFileMeta
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		day, seq, ok := parseLogFileName(de.Name())
		if !ok {
			continue
		}
		out = append(out, logFileMeta{
			path: filepath.Join(l.dir, de.Name()),
			day:  day,
			seq:  seq,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].day != out[j].day {
			return out[i].day > out[j].day
		}
		return out[i].seq > out[j].seq
	})
	return out, nil
}

// parseLogFileName 解析 cmdc-proxy-YYYY-MM-DD.log 或 cmdc-proxy-YYYY-MM-DD.NNN.log。
// 当前活跃文件返回 seq=math.MaxInt，确保排序时排在同日分片最前面（最新）。
func parseLogFileName(name string) (day string, seq int, ok bool) {
	if !strings.HasPrefix(name, logFilePrefix) || !strings.HasSuffix(name, logFileExt) {
		return "", 0, false
	}
	core := strings.TrimSuffix(strings.TrimPrefix(name, logFilePrefix), logFileExt)
	if len(core) == 10 {
		if _, err := time.Parse("2006-01-02", core); err != nil {
			return "", 0, false
		}
		return core, math.MaxInt, true
	}
	if len(core) > 11 && core[10] == '.' {
		dayPart := core[:10]
		if _, err := time.Parse("2006-01-02", dayPart); err != nil {
			return "", 0, false
		}
		n, err := strconv.Atoi(core[11:])
		if err != nil || n <= 0 {
			return "", 0, false
		}
		return dayPart, n, true
	}
	return "", 0, false
}

func readEntriesNewestFirst(path string, limit int) ([]LogEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var all []LogEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e LogEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		all = append(all, e)
	}
	if len(all) == 0 {
		return nil, nil
	}
	n := len(all)
	if limit > n {
		limit = n
	}
	out := make([]LogEntry, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, all[i])
	}
	return out, nil
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "...(truncated)"
}
