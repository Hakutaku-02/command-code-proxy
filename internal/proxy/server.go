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
	"cmdc-proxy/internal/logging"
	"cmdc-proxy/internal/models"
	"cmdc-proxy/internal/stats"
)

const (
	maxRequestBodyBytes = 128 * 1024 * 1024 // 允许单次长任务请求体最大 128 MiB
)

// Stats 汇总代理运行期间的全局累计指标。
type Stats struct {
	Running         bool   `json:"running"`
	ListenAddr      string `json:"listen_addr"`
	LastError       string `json:"last_error,omitempty"`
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
	logStore     *logging.Store
	cfg          config.Config
	srv          *http.Server
	ln           net.Listener
	running      bool
	stats        Stats
	maxBodyBytes     int64
	onUpdate         func()
	onChatDone       func(status int)
	onVersionUpgrade func(newVersion string)
}

// SetStatsStore 绑定持久化统计存储，用于记录经过网关的每次 AI 请求。
func (s *Server) SetStatsStore(st *stats.Store) {
	s.mu.Lock()
	s.statsStore = st
	s.mu.Unlock()
}

// SetLogStore 绑定统一日志存储，用于记录请求明细与代理监听异常。
func (s *Server) SetLogStore(ls *logging.Store) {
	s.mu.Lock()
	s.logStore = ls
	s.mu.Unlock()
}

// SetOnChatComplete 绑定对话请求完成回调，用于通知上层按需同步账号配额。
func (s *Server) SetOnChatComplete(fn func(status int)) {
	s.mu.Lock()
	s.onChatDone = fn
	s.mu.Unlock()
}

// SetOnVersionUpgrade 绑定上游要求升级 CLI 版本并自动适配后的回调，供上层持久化配置与记日志。
func (s *Server) SetOnVersionUpgrade(fn func(newVersion string)) {
	s.mu.Lock()
	s.onVersionUpgrade = fn
	s.mu.Unlock()
}

func (s *Server) notifyChatComplete(status int) {
	s.mu.RLock()
	fn := s.onChatDone
	s.mu.RUnlock()
	if fn != nil {
		fn(status)
	}
}

// NewServer 创建网关服务实例；onUpdate 在状态或统计变化时触发（供 GUI 刷新）。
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
	listenAddr := ln.Addr().String()
	s.ln = ln
	s.srv = srv
	s.running = true
	s.stats.Running = true
	s.stats.ListenAddr = listenAddr
	s.stats.LastError = ""
	s.mu.Unlock()

	s.notify()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.mu.Lock()
			if s.srv == srv {
				s.stats.LastError = err.Error()
			}
			ls := s.logStore
			s.mu.Unlock()
			if ls != nil {
				_ = ls.RecordSystem(logging.LevelError, "proxy.serve", "本地代理监听异常退出", listenAddr, err.Error())
			}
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
		s.stats.LastError = ""
		s.mu.Unlock()
		s.notify()
		return nil
	}
	s.srv = nil
	s.ln = nil
	s.running = false
	s.stats.Running = false
	s.stats.LastError = ""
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
		s.client.SetCLIVersion(cfg.CommandCodeVersion)
	}
	s.mu.Unlock()
	s.notify()
}

// Snapshot 返回当前运行状态与会话累计统计的只读副本。
func (s *Server) Snapshot() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stats
}

func (s *Server) notify() {
	if s.onUpdate != nil {
		s.onUpdate()
	}
}

func (s *Server) addCacheTokens(n int64) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	s.stats.CacheReadTokens += n
	s.mu.Unlock()
}

func (s *Server) recordChatResult(ts time.Time, req logging.RequestInfo, errMsg string, workingDir string, stream bool, toolCalls int) {
	if ts.IsZero() {
		ts = time.Now()
	}
	s.mu.Lock()
	s.stats.TotalRequests++
	if req.Status >= 200 && req.Status < 400 && errMsg == "" {
		s.stats.SuccessRequests++
	} else {
		s.stats.FailedRequests++
	}
	s.stats.InputTokens += req.InputTokens
	s.stats.OutputTokens += req.OutputTokens
	ls := s.logStore
	st := s.statsStore
	s.mu.Unlock()

	if ls != nil {
		_ = ls.RecordRequest(ts, req, errMsg)
	}
	if st != nil {
		_ = st.Record(stats.Event{
			Timestamp:       ts,
			Model:           req.Model,
			WorkingDir:      workingDir,
			Stream:          stream,
			Status:          req.Status,
			Success:         req.Status >= 200 && req.Status < 400 && errMsg == "",
			DurationMs:      req.DurationMs,
			InputTokens:     req.InputTokens,
			OutputTokens:    req.OutputTokens,
			CacheReadTokens: req.CacheReadTokens,
			ReasoningTokens: req.ReasoningTokens,
			ToolCalls:       toolCalls,
			Error:           errMsg,
		})
	}
	s.notify()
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
		s.recordChatResult(start, logging.RequestInfo{
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        reqModel,
			Stream:       reqStream,
			Status:       status,
			DurationMs:   time.Since(start).Milliseconds(),
			Stage:        "read_body",
			RequestBytes: int64(len(body)),
		}, msg, cwd, reqStream, 0)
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
		s.recordChatResult(start, logging.RequestInfo{
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        reqModel,
			Stream:       reqStream,
			Status:       http.StatusBadRequest,
			DurationMs:   time.Since(start).Milliseconds(),
			Stage:        "validate",
			RequestBytes: reqBytes,
		}, err.Error(), cwd, reqStream, 0)
		writeErrorJSON(w, http.StatusBadRequest, errType, err.Error())
		return
	}

	acc, err := s.store.Active()
	if err != nil {
		s.recordChatResult(start, logging.RequestInfo{
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        nreq.Model,
			Stream:       nreq.Stream,
			Status:       http.StatusUnauthorized,
			DurationMs:   time.Since(start).Milliseconds(),
			Stage:        "auth",
			RequestBytes: reqBytes,
		}, err.Error(), nreq.WorkingDir, nreq.Stream, 0)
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
	sessionID := firstHeaderOrQuery(r, "x-session-id", "session_id")
	if sessionID == "" {
		sessionID = cc.NewUUIDv4()
	}
	if cc.IsUUID(sessionID) && nreq.Payload != nil {
		nreq.Payload["threadId"] = sessionID
	}
	meta := cc.RequestMeta{
		Cwd:        nreq.WorkingDir,
		SessionID:  sessionID,
		CLIVersion: cfg.CommandCodeVersion,
	}
	resp, errBody, err := s.callUpstreamWithUpgradeRetry(r.Context(), acc.APIKey, nreq.Payload, meta)
	if err != nil {
		s.recordChatResult(start, logging.RequestInfo{
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        nreq.Model,
			Account:      accLabel,
			Stream:       nreq.Stream,
			Status:       http.StatusBadGateway,
			DurationMs:   time.Since(start).Milliseconds(),
			Stage:        "upstream",
			RequestBytes: reqBytes,
		}, err.Error(), nreq.WorkingDir, nreq.Stream, 0)
		writeErrorJSON(w, http.StatusBadGateway, "upstream_error", "上游请求失败: "+err.Error())
		return
	}

	if resp.StatusCode >= 400 {
		errCode, _, msg := cc.ParseUpstreamError(resp.StatusCode, errBody)
		if msg == "" {
			msg = resp.Status
		}
		errType := "upstream_error"
		if errCode != "" {
			errType = errCode
		}
		s.recordChatResult(start, logging.RequestInfo{
			Method:       r.Method,
			Path:         r.URL.Path,
			Model:        nreq.Model,
			Account:      accLabel,
			Stream:       nreq.Stream,
			Status:       resp.StatusCode,
			DurationMs:   time.Since(start).Milliseconds(),
			Stage:        "upstream",
			RequestBytes: reqBytes,
		}, msg, nreq.WorkingDir, nreq.Stream, 0)
		writeErrorJSON(w, resp.StatusCode, errType, msg)
		s.notifyChatComplete(resp.StatusCode)
		return
	}
	defer resp.Body.Close()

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
	stage := ""
	if streamErr != "" {
		if nreq.Stream {
			stage = "stream"
		} else {
			status = http.StatusBadGateway
			stage = "upstream"
		}
	}
	s.recordChatResult(start, logging.RequestInfo{
		Method:          r.Method,
		Path:            r.URL.Path,
		Model:           nreq.Model,
		Account:         accLabel,
		Stream:          nreq.Stream,
		Status:          status,
		DurationMs:      time.Since(start).Milliseconds(),
		Stage:           stage,
		RequestBytes:    reqBytes,
		InputTokens:     usage.InputTokens,
		OutputTokens:    usage.OutputTokens,
		CacheReadTokens: usage.CacheReadTokens,
		ReasoningTokens: usage.ReasoningTokens,
	}, streamErr, nreq.WorkingDir, nreq.Stream, toolCalls)
	s.notifyChatComplete(status)
}

func firstHeaderOrQuery(r *http.Request, headerKey, queryKey string) string {
	if v := strings.TrimSpace(r.Header.Get(headerKey)); v != "" {
		return v
	}
	return strings.TrimSpace(r.URL.Query().Get(queryKey))
}

// callUpstreamWithUpgradeRetry 转发生成请求；若上游返回 403 upgrade_required 且给出更高的 minVersion，
// 则自动抬升客户端请求版本并重放一次，避免因上游提高最低版本要求而中断服务。
func (s *Server) callUpstreamWithUpgradeRetry(ctx context.Context, apiKey string, payload any, meta cc.RequestMeta) (*http.Response, []byte, error) {
	resp, err := s.client.Generate(ctx, apiKey, payload, meta)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode < 400 {
		return resp, nil, nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		return resp, errBody, nil
	}
	errCode, minVerRaw, _ := cc.ParseUpstreamError(resp.StatusCode, errBody)
	if !strings.EqualFold(strings.TrimSpace(errCode), "upgrade_required") {
		return resp, errBody, nil
	}
	minVer, ok := config.NormalizeSemver(minVerRaw)
	if !ok {
		return resp, errBody, nil
	}
	targetVer := s.bumpCLIVersion(minVer)
	if config.CompareSemver(targetVer, meta.CLIVersion) <= 0 {
		return resp, errBody, nil
	}
	meta.CLIVersion = targetVer
	retryResp, retryErr := s.client.Generate(ctx, apiKey, payload, meta)
	if retryErr != nil {
		return nil, nil, retryErr
	}
	if retryResp.StatusCode < 400 {
		return retryResp, nil, nil
	}
	retryBody, _ := io.ReadAll(io.LimitReader(retryResp.Body, 64*1024))
	retryResp.Body.Close()
	return retryResp, retryBody, nil
}

func (s *Server) bumpCLIVersion(minVer string) string {
	s.mu.Lock()
	updated := false
	if config.CompareSemver(minVer, s.cfg.CommandCodeVersion) > 0 {
		s.cfg.CommandCodeVersion = minVer
		updated = true
	}
	targetVer := s.cfg.CommandCodeVersion
	cli := s.client
	cb := s.onVersionUpgrade
	s.mu.Unlock()

	if updated {
		if cli != nil {
			cli.SetCLIVersion(targetVer)
		}
		if cb != nil {
			cb(targetVer)
		}
	}
	return targetVer
}

func (s *Server) relayChatBuffered(w http.ResponseWriter, body io.Reader, model string) (UpstreamUsage, int, string) {
	var textBuf, reasonBuf strings.Builder
	var toolCalls []UpstreamToolCall
	var usage UpstreamUsage
	finishReason := "stop"
	var upstreamErr string

	err := ParseNDJSONStream(body, func(ev UpstreamEvent) error {
		switch ev.Type {
		case "text-delta":
			textBuf.WriteString(ev.Text)
		case "reasoning-delta":
			reasonBuf.WriteString(ev.Text)
		case "tool-call":
			if ev.ToolCall != nil {
				toolCalls = append(toolCalls, *ev.ToolCall)
			}
		case "finish", "abort":
			if ev.FinishReason != "" {
				finishReason = ev.FinishReason
			}
			usage = ev.Usage
		case "error":
			upstreamErr = ev.Error
		}
		return nil
	})
	if err != nil {
		writeErrorJSON(w, http.StatusBadGateway, "upstream_error", err.Error())
		return usage, len(toolCalls), err.Error()
	}
	// 只要上游返回了错误事件，即便此前已有部分正文/工具调用也不得回 200，保证响应状态与请求日志一致。
	if upstreamErr != "" {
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
			usage = ev.Usage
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
