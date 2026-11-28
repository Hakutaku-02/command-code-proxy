package logging

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxMemoryEntries 为内存中保留供界面展示的最近日志上限。
	DefaultMaxMemoryEntries = 200

	logFilePrefix    = "cmdc-proxy-"
	logFileExt       = ".log"
	logFileMaxBytes  = 20 * 1024 * 1024 // 单文件超过 20 MiB 自动切分
	logRetentionDays = 14               // 默认清理 14 天前的旧日志
)

// Store 线程安全地管理统一时间线日志的内存快照与可选的 JSONL 磁盘持久化。
type Store struct {
	dir           string
	maxEntries    int
	maxFileBytes  int64
	retentionDays int
	nowFn         func() time.Time

	mu         sync.RWMutex
	entries    []Entry
	version    uint64
	onChange   func()
	closed     bool
	activeDay  string
	activeFile *os.File
	activeSize int64
}

// NewStore 初始化日志存储；dir 为空时仅在内存中保存，非空时启用按天切分的磁盘日志并回读历史。
func NewStore(dir string) (*Store, error) {
	return newStoreWith(dir, DefaultMaxMemoryEntries, logFileMaxBytes, logRetentionDays, time.Now)
}

func newStoreWith(dir string, maxEntries int, maxFileBytes int64, retentionDays int, nowFn func() time.Time) (*Store, error) {
	dir = strings.TrimSpace(dir)
	if maxEntries <= 0 {
		maxEntries = DefaultMaxMemoryEntries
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

	s := &Store{
		dir:           dir,
		maxEntries:    maxEntries,
		maxFileBytes:  maxFileBytes,
		retentionDays: retentionDays,
		nowFn:         nowFn,
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.cleanupExpiredLocked()
		recent, _ := s.loadRecentLocked(maxEntries)
		if len(recent) > 0 {
			s.entries = recent
			s.version++
		}
		s.mu.Unlock()
	}
	return s, nil
}

// SetOnChange 注册日志变更回调，用于通知界面刷新。
func (s *Store) SetOnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

// Dir 返回持久化日志目录；纯内存模式返回空字符串。
func (s *Store) Dir() string {
	return s.dir
}

// Close 关闭当前打开的持久化日志文件句柄，并阻止后续再写入或重开文件。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.closeActiveLocked()
}

// Record 写入一条统一日志到内存窗口，并在启用磁盘路径时同步追加写入 JSONL 文件。
func (s *Store) Record(entry Entry) error {
	normalizeEntry(&entry, s.nowFn())
	var line []byte
	if s.dir != "" {
		raw, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		line = append(raw, '\n')
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.entries = append([]Entry{entry}, s.entries...)
	if len(s.entries) > s.maxEntries {
		s.entries = s.entries[:s.maxEntries]
	}
	s.version++

	var writeErr error
	if s.dir != "" {
		writeErr = s.writeDiskLineLocked(entry.Timestamp, line)
	}
	cb := s.onChange
	s.mu.Unlock()

	if cb != nil {
		cb()
	}
	return writeErr
}

// RecordRequest 记录一次本地代理请求摘要。
func (s *Store) RecordRequest(ts time.Time, req RequestInfo, errMsg string) error {
	lv := LevelInfo
	if req.Status >= 400 || strings.TrimSpace(errMsg) != "" {
		lv = LevelError
	}
	return s.Record(Entry{
		Timestamp: ts,
		Kind:      KindRequest,
		Level:     lv,
		Error:     errMsg,
		Request:   &req,
	})
}

// RecordAction 记录一次状态变更类的用户操作日志。
func (s *Store) RecordAction(level Level, action, message, target string, fields map[string]string, errMsg string) error {
	return s.Record(Entry{
		Kind:    KindAction,
		Level:   level,
		Action:  action,
		Message: message,
		Target:  target,
		Fields:  fields,
		Error:   errMsg,
	})
}

// RecordSystem 记录系统生命周期或内部运行异常事件。
func (s *Store) RecordSystem(level Level, action, message, target, errMsg string) error {
	return s.Record(Entry{
		Kind:    KindSystem,
		Level:   level,
		Action:  action,
		Message: message,
		Target:  target,
		Error:   errMsg,
	})
}

// Snapshot 返回内存日志副本（索引 0 为最新）及递增版本号。
func (s *Store) Snapshot() ([]Entry, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Entry, len(s.entries))
	for i, e := range s.entries {
		out[i] = cloneEntry(e)
	}
	return out, s.version
}

// ClearMemory 仅清空界面展示用的内存日志窗口，不删除磁盘历史日志文件。
func (s *Store) ClearMemory() {
	s.mu.Lock()
	s.entries = nil
	s.version++
	cb := s.onChange
	s.mu.Unlock()

	if cb != nil {
		cb()
	}
}

// LoadRecent 按时间从新到旧读取最近 limit 条有效日志（索引 0 为最新）。
func (s *Store) LoadRecent(limit int) ([]Entry, error) {
	if limit <= 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dir == "" {
		n := limit
		if n > len(s.entries) {
			n = len(s.entries)
		}
		out := make([]Entry, n)
		for i := 0; i < n; i++ {
			out[i] = cloneEntry(s.entries[i])
		}
		return out, nil
	}
	return s.loadRecentLocked(limit)
}

func (s *Store) writeDiskLineLocked(ts time.Time, line []byte) error {
	day := ts.Local().Format("2006-01-02")
	if s.activeDay != "" && s.activeDay != day {
		_ = s.closeActiveLocked()
		s.cleanupExpiredLocked()
	}
	if err := s.ensureOpenLocked(day); err != nil {
		return err
	}
	if s.activeSize > 0 && s.activeSize+int64(len(line)) > s.maxFileBytes {
		if err := s.rotateActiveLocked(day); err != nil {
			return err
		}
	}
	n, err := s.activeFile.Write(line)
	s.activeSize += int64(n)
	return err
}

func (s *Store) loadRecentLocked(limit int) ([]Entry, error) {
	files, err := s.listLogFilesLocked()
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, limit)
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

func (s *Store) activePath(day string) string {
	return filepath.Join(s.dir, logFilePrefix+day+logFileExt)
}

func (s *Store) ensureOpenLocked(day string) error {
	if s.activeFile != nil && s.activeDay == day {
		return nil
	}
	_ = s.closeActiveLocked()
	path := s.activePath(day)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	var size int64
	if info, err := f.Stat(); err == nil {
		size = info.Size()
	}
	s.activeDay = day
	s.activeFile = f
	s.activeSize = size
	return nil
}

func (s *Store) closeActiveLocked() error {
	var err error
	if s.activeFile != nil {
		err = s.activeFile.Close()
		s.activeFile = nil
	}
	s.activeDay = ""
	s.activeSize = 0
	return err
}

func (s *Store) rotateActiveLocked(day string) error {
	activePath := s.activePath(day)
	if err := s.closeActiveLocked(); err != nil {
		return err
	}
	nextSeq := s.nextSeqForDayLocked(day)
	rotatedPath := filepath.Join(s.dir, fmt.Sprintf("%s%s.%03d%s", logFilePrefix, day, nextSeq, logFileExt))
	if err := os.Rename(activePath, rotatedPath); err != nil {
		return err
	}
	return s.ensureOpenLocked(day)
}

func (s *Store) nextSeqForDayLocked(day string) int {
	entries, err := os.ReadDir(s.dir)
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

func (s *Store) cleanupExpiredLocked() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	now := s.nowFn().Local()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	cutoff := today.AddDate(0, 0, -s.retentionDays)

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
			_ = os.Remove(filepath.Join(s.dir, de.Name()))
		}
	}
}

type logFileMeta struct {
	path string
	day  string
	seq  int
}

func (s *Store) listLogFilesLocked() ([]logFileMeta, error) {
	entries, err := os.ReadDir(s.dir)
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
			path: filepath.Join(s.dir, de.Name()),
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

func readEntriesNewestFirst(path string, limit int) ([]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var all []Entry
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		rawLine, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("读取日志文件失败: %w", err)
		}
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) > 0 {
			var e Entry
			if jsonErr := json.Unmarshal(trimmed, &e); jsonErr == nil && IsValidKind(e.Kind) {
				normalizeEntry(&e, e.Timestamp)
				all = append(all, e)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	n := len(all)
	if limit > n {
		limit = n
	}
	out := make([]Entry, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, all[i])
	}
	return out, nil
}
