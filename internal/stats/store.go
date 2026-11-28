// Package stats 负责本地 AI 网关请求事件的 JSONL 持久化存储与多维度聚合统计。
package stats

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const EventsFileName = "usage_events.jsonl"

// Event 记录单次经过网关的 AI 请求指标（不区分、不存储账号维度）。
type Event struct {
	Timestamp        time.Time `json:"timestamp"`
	Model            string    `json:"model"`
	WorkingDir       string    `json:"working_dir"`
	Project          string    `json:"project"`
	Stream           bool      `json:"stream"`
	Status           int       `json:"status"`
	Success          bool      `json:"success"`
	DurationMs       int64     `json:"duration_ms"`
	InputTokens     int64     `json:"input_tokens"`
	OutputTokens    int64     `json:"output_tokens"`
	CacheReadTokens int64     `json:"cache_read_tokens"`
	ReasoningTokens int64     `json:"reasoning_tokens,omitempty"`
	ToolCalls       int       `json:"tool_calls"`
	Error           string    `json:"error,omitempty"`
}

// Store 线程安全地管理历史与实时请求事件，并以追加方式落盘到 JSONL 文件。
type Store struct {
	mu       sync.RWMutex
	path     string
	events   []Event
	version  uint64
	onChange func()
}

// NewStore 创建并加载指定配置目录下的统计存储；configDir 为空时仅在内存中保存。
func NewStore(configDir string) (*Store, error) {
	s := &Store{}
	if strings.TrimSpace(configDir) != "" {
		s.path = filepath.Join(configDir, EventsFileName)
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// SetOnChange 注册数据变更回调（用于通知桌面界面刷新）。
func (s *Store) SetOnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

func (s *Store) load() error {
	f, err := os.Open(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	var loaded []Event
	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		line := strings.TrimSpace(string(bytes.TrimRight(lineBytes, "\r\n")))
		if line != "" {
			var ev Event
			if err := json.Unmarshal([]byte(line), &ev); err == nil {
				normalizeEvent(&ev)
				loaded = append(loaded, ev)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return readErr
		}
	}

	s.mu.Lock()
	s.events = loaded
	s.version++
	s.mu.Unlock()
	return nil
}

// Record 记录一条新请求事件，并同步追加写入磁盘（若配置了存储路径）。
func (s *Store) Record(ev Event) error {
	normalizeEvent(&ev)
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.events = append(s.events, ev)
	s.version++
	path := s.path
	cb := s.onChange
	var writeErr error
	if path != "" {
		writeErr = appendLine(path, line)
	}
	s.mu.Unlock()

	if cb != nil {
		cb()
	}
	return writeErr
}

func appendLine(path string, line []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(append(line, '\n'))
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// Clear 清空内存与磁盘上的全部历史统计数据。
func (s *Store) Clear() error {
	s.mu.Lock()
	s.events = nil
	s.version++
	path := s.path
	cb := s.onChange
	var rmErr error
	if path != "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			rmErr = err
		}
	}
	s.mu.Unlock()

	if cb != nil {
		cb()
	}
	return rmErr
}

// Snapshot 返回当前所有事件的副本及递增版本号（供 UI 判断缓存是否失效）。
func (s *Store) Snapshot() ([]Event, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Event, len(s.events))
	copy(out, s.events)
	return out, s.version
}

func normalizeEvent(ev *Event) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	ev.Model = strings.TrimSpace(ev.Model)
	if ev.Model == "" {
		ev.Model = "unknown"
	}
	ev.WorkingDir, ev.Project = NormalizeProject(ev.WorkingDir)
	if ev.DurationMs < 0 {
		ev.DurationMs = 0
	}
	if ev.InputTokens < 0 {
		ev.InputTokens = 0
	}
	if ev.OutputTokens < 0 {
		ev.OutputTokens = 0
	}
	if ev.CacheReadTokens < 0 {
		ev.CacheReadTokens = 0
	}
	if ev.ReasoningTokens < 0 {
		ev.ReasoningTokens = 0
	}
	if len(ev.Error) > 160 {
		ev.Error = strings.TrimSpace(ev.Error[:160])
	}
}

// NormalizeProject 将工作目录规范化为统一的目录键与易读项目名。
func NormalizeProject(raw string) (workingDir, project string) {
	dir := strings.TrimSpace(raw)
	if dir == "" || dir == "." {
		return ".", "未指定目录 (.)"
	}
	cleaned := strings.ReplaceAll(dir, "\\", "/")
	cleaned = strings.TrimRight(cleaned, "/")
	if cleaned == "" {
		return dir, dir
	}
	if idx := strings.LastIndexByte(cleaned, '/'); idx >= 0 && idx+1 < len(cleaned) {
		return dir, cleaned[idx+1:]
	}
	return dir, cleaned
}

// splitInputTokens 按 OpenAI Chat Completions 语义拆分总输入（已包含缓存读取）与未命中新输入。
func splitInputTokens(inputTokens, cacheReadTokens int64) (uncachedInput, totalInput int64) {
	if inputTokens < 0 {
		inputTokens = 0
	}
	if cacheReadTokens < 0 {
		cacheReadTokens = 0
	}
	if cacheReadTokens > inputTokens {
		return 0, cacheReadTokens
	}
	return inputTokens - cacheReadTokens, inputTokens
}

func calcCacheHitRate(totalInputTokens, cacheReadTokens int64) float64 {
	if totalInputTokens <= 0 || cacheReadTokens <= 0 {
		return 0
	}
	return float64(cacheReadTokens) / float64(totalInputTokens)
}
