package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"cmdc-proxy/internal/accounts"
	"cmdc-proxy/internal/cc"
	"cmdc-proxy/internal/config"
	"cmdc-proxy/internal/models"
	"cmdc-proxy/internal/stats"
)

const (
	maxLogEntries       = 100
	maxRequestBodyBytes = 128 * 1024 * 1024 // 允许单次长任务请求体最大 128 MiB
)

// LogEntry 记录单次本地代理请求的摘要信息。
type LogEntry struct {
	Timestamp        time.Time `json:"timestamp"`
	Method           string    `json:"method"`
	Path             string    `json:"path"`
	Model            string    `json:"model"`
	Account          string    `json:"account"`
	Status           int       `json:"status"`
	DurationMs       int64     `json:"duration_ms"`
	RequestBytes     int64     `json:"request_bytes,omitempty"`
	InputTokens      int64     `json:"input_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	CacheReadTokens  int64     `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64     `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int64     `json:"reasoning_tokens,omitempty"`
	Error            string    `json:"error,omitempty"`
}

// Stats 汇总代理运行期间的全局累计指标。
type Stats struct {
	Running         bool   `json:"running"`
	ListenAddr      string `json:"listen_addr"`
	TotalRequests   int64  `json:"total_requests"`
	SuccessRequests int64  `json:"success_requests"`
	FailedRequests  int64  `json:"failed_requests"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
}

// Server 托管本地 HTTP 网关生命周期、模型白名单放行、账号路由与日志。
type Server struct {
	mu           sync.RWMutex
	store        *accounts.Store
	client       *cc.Client
	catalog      *models.Manager
	statsStore   *stats.Store
	cfg          config.Config
	srv          *http.Server
	ln           net.Listener
	running      bool
	stats        Stats
	logs         []LogEntry
	logger       *FileLogger
	maxBodyBytes int64
	onUpdate     func()
}

// SetStatsStore 绑定持久化统计存储，用于记录经过网关的每次 AI 请求。
func (s *Server) SetStatsStore(st *stats.Store) {
	s.mu.Lock()
	s.statsStore = st
	s.mu.Unlock()
}

// NewServer 创建网关服务实例；onUpdate 在状态、统计或日志变化时触发（供 GUI 刷新）。
func NewServer(store *accounts.Store, client *cc.Client, catalog *models.Manager, cfg config.Config, onUpdate func()) *Server {
	cfg.Normalize()
	return &Server{
		store:        store,
		client:       client,
		catalog:      catalog,
		cfg:          cfg,
		maxBodyBytes: maxRequestBodyBytes,
		onUpdate:     onUpdate,
	}
}

// EnableFileLogging 启用磁盘 JSONL 持久化，并回读最近 100 条历史日志到界面展示。
func (s *Server) EnableFileLogging(logDir string) error {
	fl, err := NewFileLogger(logDir)
	if err != nil {
		return err
	}
	recent, _ := fl.LoadRecent(maxLogEntries)

	s.mu.Lock()
	old := s.logger
	s.logger = fl
	if len(recent) > 0 {
		combined := make([]LogEntry, 0, len(s.logs)+len(recent))
		combined = append(combined, s.logs...)
		combined = append(combined, recent...)
		if len(combined) > maxLogEntries {
			combined = combined[:maxLogEntries]
		}
		s.logs = combined
	}
	s.mu.Unlock()

	if old != nil && old != fl {
		_ = old.Close()
	}
	s.notify()
	return nil
}

// CloseLogger 关闭持久化日志文件句柄，供程序退出时调用。
func (s *Server) CloseLogger() error {
	s.mu.Lock()
	fl := s.logger
	s.logger = nil
	s.mu.Unlock()
	if fl != nil {
		return fl.Close()
	}
	return nil
}

// RecordSystemLog 记录系统或生命周期事件到内存列表与磁盘日志，不影响请求成败统计。
func (s *Server) RecordSystemLog(path string, status int, msg string) {
	s.appendLog(LogEntry{
		Timestamp: time.Now(),
		Method:    "SYS",
		Path:      path,
		Status:    status,
		Error:     msg,
	})
}

// Handler 返回完整的 HTTP 路由处理器（仅保留 /v1/models 与 /v1/chat/completions）。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", s.handleModels)
	mux.HandleFunc("/v1/chat/completions", s.handleChatCompletions)
	return withCORS(mux)
}

// Start 在配置的 host:port 上启动本地 HTTP 监听。
func (s *Server) Start() error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	addr := fmt.Sprintf("%s:%d", s.cfg.ListenHost, s.cfg.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("监听 %s 失败: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	s.ln = ln
	s.srv = srv
	s.running = true
	s.stats.Running = true
	s.stats.ListenAddr = ln.Addr().String()
	s.mu.Unlock()

	s.notify()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.appendLog(LogEntry{
				Timestamp: time.Now(),
				Method:    "SYS",
				Path:      "serve",
				Status:    500,
				Error:     err.Error(),
			})
		}
		s.mu.Lock()
		if s.srv == srv {
			s.running = false
			s.stats.Running = false
		}
		s.mu.Unlock()
		s.notify()
	}()
	return nil
}

// Stop 平滑关闭本地 HTTP 服务。
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	srv := s.srv
	if !s.running || srv == nil {
		s.running = false
		s.stats.Running = false
		s.mu.Unlock()
		s.notify()
		return nil
	}
	s.srv = nil
	s.ln = nil
	s.running = false
	s.stats.Running = false
	s.mu.Unlock()

	err := srv.Shutdown(ctx)
	s.notify()
	return err
}

// UpdateConfig 更新运行时配置。
func (s *Server) UpdateConfig(cfg config.Config) {
	cfg.Normalize()
	s.mu.Lock()
	s.cfg = cfg
	if s.client != nil && cfg.CommandCodeVersion != "" {
		s.client.CLIVersion = cfg.CommandCodeVersion
	}
	s.mu.Unlock()
	s.notify()
}

// Snapshot 返回当前统计信息与最近请求日志的只读副本。
func (s *Server) Snapshot() (Stats, []LogEntry) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	logs := make([]LogEntry, len(s.logs))
	copy(logs, s.logs)
	return s.stats, logs
}

// ClearLogs 清空内存中的请求日志。
func (s *Server) ClearLogs() {
	s.mu.Lock()
	s.logs = nil
	s.mu.Unlock()
	s.notify()
}

func (s *Server) notify() {
	if s.onUpdate != nil {
		s.onUpdate()
	}
}

func (s *Server) appendLog(entry LogEntry) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now()
	}
	entry.Error = truncateUTF8(entry.Error, maxStoredErrorBytes)

	s.mu.Lock()
	if entry.Method != "SYS" {
		s.stats.TotalRequests++
		if entry.Status >= 200 && entry.Status < 400 && entry.Error == "" {
			s.stats.SuccessRequests++
		} else {
			s.stats.FailedRequests++
		}
	}
	s.stats.InputTokens += entry.InputTokens
	s.stats.OutputTokens += entry.OutputTokens

	s.logs = append([]LogEntry{entry}, s.logs...)
	if len(s.logs) > maxLogEntries {
		s.logs = s.logs[:maxLogEntries]
	}
	logger := s.logger
	s.mu.Unlock()

	if logger != nil {
		_ = logger.Append(entry)
	}
	s.notify()
}

func (s *Server) addCacheTokens(n int64) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	s.stats.CacheReadTokens += n
	s.mu.Unlock()
}

func (s *Server) recordChatResult(entry LogEntry, workingDir string, stream bool, toolCalls int) {
	s.appendLog(entry)
	s.mu.RLock()
	st := s.statsStore
	s.mu.RUnlock()
	if st == nil {
		return
	}
	_ = st.Record(stats.Event{
		Timestamp:        entry.Timestamp,
		Model:            entry.Model,
		WorkingDir:       workingDir,
		Stream:           stream,
		Status:           entry.Status,
		Success:          entry.Status >= 200 && entry.Status < 400 && entry.Error == "",
		DurationMs:       entry.DurationMs,
		InputTokens:      entry.InputTokens,
		OutputTokens:     entry.OutputTokens,
		CacheReadTokens:  entry.CacheReadTokens,
		CacheWriteTokens: entry.CacheWriteTokens,
		ReasoningTokens:  entry.ReasoningTokens,
		ToolCalls:        toolCalls,
		Error:            entry.Error,
	})
}

func peekRequestModelAndStream(body []byte) (model string, stream bool) {
	var raw struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if json.Unmarshal(body, &raw) == nil {
		return strings.TrimSpace(raw.Model), raw.Stream
	}
	return "", false
}

func (s *Server) currentConfig() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErrorJSON(w http.ResponseWriter, status int, errType, msg string) {
	if errType == "" {
		errType = "gateway_error"
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
		},
	})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErrorJSON(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	var list []models.V1Model
	if s.catalog != nil {
		list = s.catalog.AllowedV1Models()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   list,
	})
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErrorJSON(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	start := time.Now()
	cwd := firstHeaderOrQuery(r, "x-cwd", "cwd")
	limit := s.maxBodyBytes
	if limit <= 0 {
		limit = maxRequestBodyBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		status := http.StatusBadRequest
		errType := "invalid_request_error"
		msg := fmt.Sprintf("读取请求体失败: %v", err)
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			status = http.StatusRequestEntityTooLarge
			errType = "request_too_large"
			msg = fmt.Sprintf("请求体超过 %d 字节上限", limit)
		}
		reqModel, reqStream := peekRequestModelAndStream(body)
		s.recordChatResult(LogEntry{
			Timestamp:    start,
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        reqModel,
			Status:       status,
			DurationMs:   time.Since(start).Milliseconds(),
			RequestBytes: int64(len(body)),
			Error:        msg,
		}, cwd, reqStream, 0)
		writeErrorJSON(w, status, errType, msg)
		return
	}
	reqBytes := int64(len(body))

	var resolve func(string) (string, bool)
	if s.catalog != nil {
		resolve = s.catalog.ResolveAllowed
	}
	nreq, err := BuildFromChatCompletions(body, cwd, resolve)
	if err != nil {
		errType := "invalid_request_error"
		if errors.Is(err, ErrModelNotAllowed) {
			errType = "model_not_allowed"
		}
		reqModel, reqStream := peekRequestModelAndStream(body)
		s.recordChatResult(LogEntry{
			Timestamp:    start,
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        reqModel,
			Status:       http.StatusBadRequest,
			DurationMs:   time.Since(start).Milliseconds(),
			RequestBytes: reqBytes,
			Error:        err.Error(),
		}, cwd, reqStream, 0)
		writeErrorJSON(w, http.StatusBadRequest, errType, err.Error())
		return
	}

	acc, err := s.store.Active()
	if err != nil {
		s.recordChatResult(LogEntry{
			Timestamp:    start,
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        nreq.Model,
			Status:       http.StatusUnauthorized,
			DurationMs:   time.Since(start).Milliseconds(),
			RequestBytes: reqBytes,
			Error:        err.Error(),
		}, nreq.WorkingDir, nreq.Stream, 0)
		writeErrorJSON(w, http.StatusUnauthorized, "authentication_error", err.Error())
		return
	}
	accLabel := acc.UserName
	if accLabel == "" {
		accLabel = acc.Email
	}
	if accLabel == "" {
		accLabel = acc.UserID
	}

	cfg := s.currentConfig()
	meta := cc.RequestMeta{
		Cwd:        nreq.WorkingDir,
		SessionID:  firstHeaderOrQuery(r, "x-session-id", "session_id"),
		CLIVersion: cfg.CommandCodeVersion,
	}
	resp, err := s.client.Generate(r.Context(), acc.APIKey, nreq.Payload, meta)
	if err != nil {
		s.recordChatResult(LogEntry{
			Timestamp:    start,
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        nreq.Model,
			Account:      accLabel,
			Status:       http.StatusBadGateway,
			DurationMs:   time.Since(start).Milliseconds(),
			RequestBytes: reqBytes,
			Error:        err.Error(),
		}, nreq.WorkingDir, nreq.Stream, 0)
		writeErrorJSON(w, http.StatusBadGateway, "upstream_error", "上游请求失败: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		msg := strings.TrimSpace(string(errBody))
		if msg == "" {
			msg = resp.Status
		}
		s.recordChatResult(LogEntry{
			Timestamp:    start,
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        nreq.Model,
			Account:      accLabel,
			Status:       resp.StatusCode,
			DurationMs:   time.Since(start).Milliseconds(),
			RequestBytes: reqBytes,
			Error:        msg,
		}, nreq.WorkingDir, nreq.Stream, 0)
		writeErrorJSON(w, resp.StatusCode, "upstream_error", msg)
		return
	}

	var usage UpstreamUsage
	var toolCalls int
	var streamErr string
	if nreq.Stream {
		usage, toolCalls, streamErr = s.relayChatStream(w, resp.Body, nreq.Model)
	} else {
		usage, toolCalls, streamErr = s.relayChatBuffered(w, resp.Body, nreq.Model)
	}

	s.addCacheTokens(usage.CacheReadTokens)
	if streamErr == "" {
		s.store.TouchLastUsed(acc.UserID)
	}
	status := http.StatusOK
	if streamErr != "" && !nreq.Stream {
		status = http.StatusBadGateway
	}
	s.recordChatResult(LogEntry{
		Timestamp:       start,
		Method:          r.Method,
		Path:            r.URL.Path,
		Model:           nreq.Model,
		Account:         accLabel,
		Status:          status,
		DurationMs:      time.Since(start).Milliseconds(),
		RequestBytes:     reqBytes,
		InputTokens:      usage.InputTokens,
		OutputTokens:     usage.OutputTokens,
		CacheReadTokens:  usage.CacheReadTokens,
		CacheWriteTokens: usage.CacheWriteTokens,
		ReasoningTokens:  usage.ReasoningTokens,
		Error:            streamErr,
	}, nreq.WorkingDir, nreq.Stream, toolCalls)
}

func firstHeaderOrQuery(r *http.Request, headerKey, queryKey string) string {
	if v := strings.TrimSpace(r.Header.Get(headerKey)); v != "" {
		return v
	}
	return strings.TrimSpace(r.URL.Query().Get(queryKey))
}

func (s *Server) relayChatBuffered(w http.ResponseWriter, body io.Reader, model string) (UpstreamUsage, int, string) {
	var textBuf, reasonBuf strings.Builder
	var toolCalls []UpstreamToolCall
	var usage UpstreamUsage
	var seenCacheWrite int64
	finishReason := "stop"
	var upstreamErr string

	err := ParseNDJSONStream(body, func(ev UpstreamEvent) error {
		switch ev.Type {
		case "text-delta":
			textBuf.WriteString(ev.Text)
		case "reasoning-delta":
			reasonBuf.WriteString(ev.Text)
		case "cache-write-tokens":
			seenCacheWrite += ev.Usage.CacheWriteTokens
			usage.CacheWriteTokens = seenCacheWrite
		case "tool-call":
			if ev.ToolCall != nil {
				toolCalls = append(toolCalls, *ev.ToolCall)
			}
		case "finish", "abort":
			if ev.FinishReason != "" {
				finishReason = ev.FinishReason
			}
			usage = mergeFinishUsage(ev.Usage, seenCacheWrite)
		case "error":
			upstreamErr = ev.Error
		}
		return nil
	})
	if err != nil {
		writeErrorJSON(w, http.StatusBadGateway, "upstream_error", err.Error())
		return usage, len(toolCalls), err.Error()
	}
	if upstreamErr != "" && textBuf.Len() == 0 && len(toolCalls) == 0 {
		writeErrorJSON(w, http.StatusBadGateway, "upstream_error", upstreamErr)
		return usage, len(toolCalls), upstreamErr
	}

	msg := map[string]any{
		"role":    "assistant",
		"content": textBuf.String(),
	}
	if reasonBuf.Len() > 0 {
		msg["reasoning_content"] = reasonBuf.String()
	}
	if len(toolCalls) > 0 {
		tcs := make([]map[string]any, 0, len(toolCalls))
		for _, tc := range toolCalls {
			tcs = append(tcs, map[string]any{
				"id":   tc.ID,
				"type": "function",
				"function": map[string]any{
					"name":      tc.Name,
					"arguments": tc.Args,
				},
			})
		}
		msg["tool_calls"] = tcs
	}
	finishReason = NormalizeFinishReason(finishReason, len(toolCalls) > 0)

	id := fmt.Sprintf("%d", time.Now().UnixNano())
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-" + id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{
			{
				"index":         0,
				"message":       msg,
				"finish_reason": finishReason,
			},
		},
		"usage": buildOpenAIUsage(usage),
	})
	return usage, len(toolCalls), upstreamErr
}

func mergeFinishUsage(evUsage UpstreamUsage, seenCacheWrite int64) UpstreamUsage {
	if evUsage.CacheWriteTokens == 0 && seenCacheWrite > 0 {
		evUsage.CacheWriteTokens = seenCacheWrite
	}
	return evUsage
}

func buildOpenAIUsage(u UpstreamUsage) map[string]any {
	out := map[string]any{
		"prompt_tokens":     u.InputTokens,
		"completion_tokens": u.OutputTokens,
		"total_tokens":      u.InputTokens + u.OutputTokens,
	}
	if u.CacheReadTokens > 0 {
		out["prompt_tokens_details"] = map[string]any{
			"cached_tokens": u.CacheReadTokens,
		}
	}
	if u.ReasoningTokens > 0 {
		out["completion_tokens_details"] = map[string]any{
			"reasoning_tokens": u.ReasoningTokens,
		}
	}
	return out
}

func (s *Server) relayChatStream(w http.ResponseWriter, body io.Reader, model string) (UpstreamUsage, int, string) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	emit := func(payload any) {
		raw, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}

	id := fmt.Sprintf("%d", time.Now().UnixNano())
	created := time.Now().Unix()
	var usage UpstreamUsage
	var seenCacheWrite int64
	var streamErr string
	toolIdx := 0
	sentRole := false

	sendDelta := func(delta map[string]any, finish string) {
		if !sentRole {
			delta["role"] = "assistant"
			sentRole = true
		}
		var fin any
		if finish != "" {
			fin = finish
		}
		emit(map[string]any{
			"id":      "chatcmpl-" + id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]any{
				{"index": 0, "delta": delta, "finish_reason": fin},
			},
		})
	}

	err := ParseNDJSONStream(body, func(ev UpstreamEvent) error {
		switch ev.Type {
		case "text-delta":
			sendDelta(map[string]any{"content": ev.Text}, "")
		case "reasoning-delta":
			sendDelta(map[string]any{"reasoning_content": ev.Text}, "")
		case "cache-write-tokens":
			seenCacheWrite += ev.Usage.CacheWriteTokens
			usage.CacheWriteTokens = seenCacheWrite
		case "tool-call":
			if ev.ToolCall != nil {
				sendDelta(map[string]any{
					"tool_calls": []map[string]any{
						{
							"index": toolIdx,
							"id":    ev.ToolCall.ID,
							"type":  "function",
							"function": map[string]any{
								"name":      ev.ToolCall.Name,
								"arguments": ev.ToolCall.Args,
							},
						},
					},
				}, "")
				toolIdx++
			}
		case "finish", "abort":
			usage = mergeFinishUsage(ev.Usage, seenCacheWrite)
			fin := NormalizeFinishReason(ev.FinishReason, toolIdx > 0)
			emit(map[string]any{
				"id":      "chatcmpl-" + id,
				"object":  "chat.completion.chunk",
				"created": created,
				"model":   model,
				"choices": []map[string]any{
					{"index": 0, "delta": map[string]any{}, "finish_reason": fin},
				},
				"usage": buildOpenAIUsage(usage),
			})
		case "error":
			streamErr = ev.Error
			emit(map[string]any{"error": map[string]any{"message": ev.Error}})
		}
		return nil
	})
	if err != nil && streamErr == "" {
		streamErr = err.Error()
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return usage, toolIdx, streamErr
}
