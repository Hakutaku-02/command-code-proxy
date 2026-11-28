package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cmdc-proxy/internal/accounts"
	"cmdc-proxy/internal/cc"
	"cmdc-proxy/internal/config"
	"cmdc-proxy/internal/models"
	"cmdc-proxy/internal/stats"
)

func setupTestServer(t *testing.T, upstream http.HandlerFunc) (*Server, *models.Manager, *httptest.Server, func()) {
	t.Helper()
	up := httptest.NewServer(upstream)

	dir := t.TempDir()
	store := accounts.NewStoreWithKey(dir, accounts.DeriveKey("test-machine-id"))
	if err := store.Upsert(accounts.Account{
		UserID:   "u1",
		UserName: "dev",
		APIKey:   "cc_test_token",
	}, true); err != nil {
		t.Fatalf("seed account: %v", err)
	}

	mgr, err := models.NewManager(dir, nil, up.URL)
	if err != nil {
		t.Fatalf("models.NewManager: %v", err)
	}

	cli := cc.NewClient("1.62.1")
	cli.BaseURL = up.URL
	srv := NewServer(store, cli, mgr, config.Default(), nil)
	gw := httptest.NewServer(srv.Handler())

	return srv, mgr, gw, func() {
		gw.Close()
		up.Close()
	}
}

func TestChatCompletionsAllowedAndModelMapping(t *testing.T) {
	var seenModels []string
	var lastPayload map[string]any
	srv, mgr, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/alpha/generate" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastPayload = body
		params, _ := body["params"].(map[string]any)
		m, _ := params["model"].(string)
		seenModels = append(seenModels, m)

		_, _ = io.WriteString(w,
			"{\"type\":\"reasoning-delta\",\"text\":\"think\"}\n"+
				"{\"type\":\"text-delta\",\"text\":\"hello \"}\n"+
				"{\"type\":\"text-delta\",\"text\":\"world\"}\n"+
				"{\"type\":\"finish\",\"finishReason\":\"stop\",\"totalUsage\":{\"inputTokens\":12,\"outputTokens\":5,\"inputTokenDetails\":{\"cacheReadTokens\":3}}}\n")
	})
	defer cleanup()

	// 1. 严格匹配三款内置核心模型官方全名并放行，且校验发往上游的封包 Schema
	for _, tc := range []struct {
		reqModel string
		wantSent string
	}{
		{"deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash"},
		{"xiaomi/mimo-v2.6-flash", "xiaomi/mimo-v2.6-flash"},
		{"meta/muse-spark-1.3-contributor", "meta/muse-spark-1.3-contributor"},
	} {
		reqBody := `{"model":"` + tc.reqModel + `","messages":[{"role":"user","content":"hi"}]}`
		resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(reqBody))
		if err != nil {
			t.Fatalf("POST %s: %v", tc.reqModel, err)
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("model %s expected 200, got %d: %+v", tc.reqModel, resp.StatusCode, out)
		}
		if out["model"] != tc.wantSent {
			t.Fatalf("response model=%v, want %s", out["model"], tc.wantSent)
		}
		uMap, _ := out["usage"].(map[string]any)
		ptDet, _ := uMap["prompt_tokens_details"].(map[string]any)
		if cached, _ := ptDet["cached_tokens"].(float64); cached != 3 {
			t.Fatalf("buffered usage.prompt_tokens_details.cached_tokens=%v, want 3 (usage=%+v)", ptDet["cached_tokens"], uMap)
		}
	}
	if len(seenModels) != 3 || seenModels[0] != "deepseek/deepseek-v4.1-flash" || seenModels[1] != "xiaomi/mimo-v2.6-flash" || seenModels[2] != "meta/muse-spark-1.3-contributor" {
		t.Fatalf("unexpected upstream models: %v", seenModels)
	}

	// 校验 /alpha/generate 必需的顶层与 config/params 字段
	if mem, ok := lastPayload["memory"].(string); !ok || mem != "" {
		t.Fatalf("expected empty string memory, got %#v", lastPayload["memory"])
	}
	if pm, _ := lastPayload["permissionMode"].(string); pm != "standard" {
		t.Fatalf("expected permissionMode=standard, got %#v", lastPayload["permissionMode"])
	}
	cfgMap, _ := lastPayload["config"].(map[string]any)
	if wd, _ := cfgMap["workingDir"].(string); wd == "" {
		t.Fatalf("expected non-empty config.workingDir, got %#v", cfgMap["workingDir"])
	}
	if env, _ := cfgMap["environment"].(string); env == "" {
		t.Fatalf("expected non-empty config.environment, got %#v", cfgMap["environment"])
	}
	if _, ok := cfgMap["mainBranch"].(string); !ok {
		t.Fatalf("expected string config.mainBranch, got %#v", cfgMap["mainBranch"])
	}
	if _, ok := cfgMap["structure"].([]any); !ok {
		t.Fatalf("expected array config.structure, got %#v", cfgMap["structure"])
	}
	if _, ok := cfgMap["recentCommits"].([]any); !ok {
		t.Fatalf("expected array config.recentCommits, got %#v", cfgMap["recentCommits"])
	}
	pMap, _ := lastPayload["params"].(map[string]any)
	if streamFlag, _ := pMap["stream"].(bool); !streamFlag {
		t.Fatalf("expected params.stream=true, got %#v", pMap["stream"])
	}
	if _, ok := pMap["tools"].([]any); !ok {
		t.Fatalf("expected array params.tools, got %#v", pMap["tools"])
	}
	pMsgs, _ := pMap["messages"].([]any)
	if len(pMsgs) != 1 {
		t.Fatalf("expected 1 message in params.messages, got %d", len(pMsgs))
	}
	msg0, _ := pMsgs[0].(map[string]any)
	if _, ok := msg0["content"].([]any); !ok {
		t.Fatalf("expected array content parts in params.messages[0], got %#v", msg0["content"])
	}

	// 2. 流式 SSE 验证
	sBody := `{"model":"deepseek/deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	sResp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(sBody))
	if err != nil {
		t.Fatalf("POST chat stream: %v", err)
	}
	rawSSE, _ := io.ReadAll(sResp.Body)
	sResp.Body.Close()
	if !strings.Contains(string(rawSSE), `"content":"hello "`) || !strings.Contains(string(rawSSE), "data: [DONE]") {
		t.Fatalf("unexpected SSE:\n%s", rawSSE)
	}
	if !strings.Contains(string(rawSSE), `"prompt_tokens_details":{"cached_tokens":3}`) {
		t.Fatalf("expected prompt_tokens_details.cached_tokens in SSE usage, got:\n%s", rawSSE)
	}
	_, snapLogs := srv.Snapshot()
	if len(snapLogs) == 0 || snapLogs[0].CacheReadTokens != 3 {
		t.Fatalf("expected CacheReadTokens=3 in logged entry, got %+v", snapLogs)
	}

	// 3. 未知模型、短名（无别名回退）与禁用模型直接拒绝
	for _, rejected := range []string{"gpt-4o-unknown", "deepseek-v4.1-flash"} {
		badResp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"`+rejected+`","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("POST bad model %s: %v", rejected, err)
		}
		var badOut map[string]any
		_ = json.NewDecoder(badResp.Body).Decode(&badOut)
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("rejected model %s expected 400, got %d", rejected, badResp.StatusCode)
		}
	}

	if err := mgr.SetEnabled("meta/muse-spark-1.3-contributor", false); err != nil {
		t.Fatalf("SetEnabled false: %v", err)
	}
	disResp, _ := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"meta/muse-spark-1.3-contributor","messages":[{"role":"user","content":"hi"}]}`))
	disResp.Body.Close()
	if disResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("disabled model expected 400, got %d", disResp.StatusCode)
	}

	// 4. 只保留 /v1/chat/completions 与 /v1/models，其余端点返回 404
	mResp, err := http.Get(gw.URL + "/v1/models")
	if err != nil || mResp.StatusCode != 200 {
		t.Fatalf("/v1/models failed: %v", err)
	}
	var mOut struct {
		Data []models.V1Model `json:"data"`
	}
	_ = json.NewDecoder(mResp.Body).Decode(&mOut)
	mResp.Body.Close()
	if len(mOut.Data) == 0 {
		t.Fatal("expected non-empty /v1/models list")
	}
	for _, removedPath := range []string{"/v1/responses", "/v1/messages", "/v1/messages/count_tokens", "/health"} {
		r, err := http.Post(gw.URL+removedPath, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("req %s: %v", removedPath, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("removed endpoint %s expected 404, got %d", removedPath, r.StatusCode)
		}
	}

	stats, _ := srv.Snapshot()
	if stats.TotalRequests < 4 || stats.InputTokens != 48 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestWorkingDirExtractionAndToolCallFinishReason(t *testing.T) {
	var lastPayload map[string]any
	var lastSlug string
	var lastCliEnv string
	streamToolUpstream := false

	_, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/alpha/generate" {
			http.NotFound(w, r)
			return
		}
		lastSlug = r.Header.Get("x-project-slug")
		lastCliEnv = r.Header.Get("x-cli-environment")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastPayload = body

		if streamToolUpstream {
			_, _ = io.WriteString(w,
				"{\"type\":\"reasoning-start\",\"id\":\"r1\"}\n"+
					"{\"type\":\"reasoning-delta\",\"text\":\"thinking\"}\n"+
					"{\"type\":\"reasoning-end\",\"id\":\"r1\"}\n"+
					"{\"type\":\"tool-input-start\",\"id\":\"call_1\",\"toolName\":\"run_code\"}\n"+
					"{\"type\":\"tool-input-delta\",\"id\":\"call_1\",\"delta\":\"{\\\"code\\\":\"}\n"+
					"{\"type\":\"tool-input-delta\",\"id\":\"call_1\",\"delta\":\"\\\"1\\\"}\"}\n"+
					"{\"type\":\"tool-input-end\",\"id\":\"call_1\"}\n"+
					"{\"type\":\"tool-call\",\"toolCallId\":\"call_1\",\"toolName\":\"run_code\",\"input\":{\"code\":\"1\"}}\n"+
					"{\"type\":\"provider-metadata\",\"providerMetadata\":{}}\n"+
					"{\"type\":\"finish\",\"finishReason\":\"tool-calls\",\"totalUsage\":{\"inputTokens\":20,\"outputTokens\":10}}\n")
			return
		}
		_, _ = io.WriteString(w,
			"{\"type\":\"text-delta\",\"text\":\"ok\"}\n"+
				"{\"type\":\"finish\",\"finishReason\":\"stop\",\"totalUsage\":{\"inputTokens\":10,\"outputTokens\":2}}\n")
	})
	defer cleanup()

	// 1. 未传 x-cwd 且消息无目录信息时，固定回退为 "."（不暴露网关目录），slug 回退 workspace
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST default cwd: %v", err)
	}
	resp.Body.Close()
	cfgMap, _ := lastPayload["config"].(map[string]any)
	if cfgMap["workingDir"] != "." {
		t.Fatalf("expected workingDir='.', got %#v", cfgMap["workingDir"])
	}
	if lastSlug != "workspace" {
		t.Fatalf("expected x-project-slug='workspace', got %q", lastSlug)
	}
	if lastCliEnv != "production" {
		t.Fatalf("expected x-cli-environment='production', got %q", lastCliEnv)
	}

	// 2. MiniMax Code 风格 system 消息携带 "- Primary working directory: D:\Minimax Code"
	mmReq := `{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"system","content":"# Environment\n- Primary working directory: D:\\Minimax Code\n- Platform: win32"},{"role":"user","content":"cwd?"}]}`
	resp, err = http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(mmReq))
	if err != nil {
		t.Fatalf("POST minimax style: %v", err)
	}
	resp.Body.Close()
	cfgMap, _ = lastPayload["config"].(map[string]any)
	if cfgMap["workingDir"] != `D:\Minimax Code` {
		t.Fatalf("expected workingDir='D:\\Minimax Code', got %#v", cfgMap["workingDir"])
	}
	if lastSlug != "Minimax Code" {
		t.Fatalf("expected x-project-slug='Minimax Code', got %q", lastSlug)
	}

	// 3. DeepseekHarness 风格 user 上下文携带 `Current working directory: "D:\\CodeProject\\demo-app".`
	dshReq := `{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"Current runtime context.\n\nCurrent working directory: \"D:\\\\CodeProject\\\\demo-app\".\n\n问目录"}]}`
	resp, err = http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(dshReq))
	if err != nil {
		t.Fatalf("POST dsh style: %v", err)
	}
	resp.Body.Close()
	cfgMap, _ = lastPayload["config"].(map[string]any)
	if cfgMap["workingDir"] != `D:\CodeProject\demo-app` {
		t.Fatalf("expected workingDir='D:\\CodeProject\\demo-app', got %#v", cfgMap["workingDir"])
	}
	if lastSlug != "demo-app" {
		t.Fatalf("expected x-project-slug='demo-app', got %q", lastSlug)
	}

	// 4. 流式与非流式 tool-calls 规范化为 OpenAI 标准下划线 "tool_calls"
	streamToolUpstream = true
	sResp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"run tool"}]}`))
	if err != nil {
		t.Fatalf("POST stream tool-calls: %v", err)
	}
	rawSSE, _ := io.ReadAll(sResp.Body)
	sResp.Body.Close()
	if !strings.Contains(string(rawSSE), `"finish_reason":"tool_calls"`) {
		t.Fatalf("expected normalized stream finish_reason tool_calls, got:\n%s", rawSSE)
	}
	if strings.Contains(string(rawSSE), `"finish_reason":"tool-calls"`) {
		t.Fatalf("unexpected hyphen finish_reason tool-calls in SSE:\n%s", rawSSE)
	}
	if strings.Contains(string(rawSSE), `"content":"{\"code\":"`) || strings.Contains(string(rawSSE), `"content":"\"1\"}"`) {
		t.Fatalf("tool-input-delta leaked into SSE content:\n%s", rawSSE)
	}
	if !strings.Contains(string(rawSSE), `"tool_calls":[`) {
		t.Fatalf("expected tool_calls delta in SSE:\n%s", rawSSE)
	}

	bResp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"run tool"}]}`))
	if err != nil {
		t.Fatalf("POST buffered tool-calls: %v", err)
	}
	var bOut map[string]any
	_ = json.NewDecoder(bResp.Body).Decode(&bOut)
	bResp.Body.Close()
	choices, _ := bOut["choices"].([]any)
	if len(choices) == 0 {
		t.Fatalf("expected choices in buffered response: %+v", bOut)
	}
	ch0, _ := choices[0].(map[string]any)
	if ch0["finish_reason"] != "tool_calls" {
		t.Fatalf("expected buffered finish_reason='tool_calls', got %#v", ch0["finish_reason"])
	}
	msg0, _ := ch0["message"].(map[string]any)
	if content, _ := msg0["content"].(string); content != "" {
		t.Fatalf("expected empty buffered message.content on pure tool-call turn, got %q", content)
	}
}

func TestStatsStoreRecordsGatewayRequests(t *testing.T) {
	srv, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/alpha/generate" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w,
			"{\"type\":\"cache-write-tokens\",\"tokens\":12}\n"+
				"{\"type\":\"tool-call\",\"toolCallId\":\"c1\",\"toolName\":\"bash\",\"input\":{\"cmd\":\"ls\"}}\n"+
				"{\"type\":\"finish\",\"finishReason\":\"tool-calls\",\"totalUsage\":{\"inputTokens\":30,\"outputTokens\":15,\"inputTokenDetails\":{\"cacheReadTokens\":10},\"outputTokenDetails\":{\"reasoningTokens\":6}}}\n")
	})
	defer cleanup()

	st, err := stats.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("stats.NewStore: %v", err)
	}
	srv.SetStatsStore(st)

	req, err := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("x-cwd", `D:\Projects\my-agent`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do stream req: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	// 未放行模型应记为失败事件
	badResp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"unknown-model","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST unknown model: %v", err)
	}
	badResp.Body.Close()

	events, _ := st.Snapshot()
	if len(events) != 2 {
		t.Fatalf("expected 2 recorded events, got %d", len(events))
	}
	ev0 := events[0]
	if !ev0.Success || !ev0.Stream || ev0.Project != "my-agent" || ev0.ToolCalls != 1 || ev0.InputTokens != 30 || ev0.OutputTokens != 15 || ev0.CacheReadTokens != 10 || ev0.CacheWriteTokens != 12 || ev0.ReasoningTokens != 6 {
		t.Fatalf("unexpected first stats event: %+v", ev0)
	}
	ev1 := events[1]
	if ev1.Success || ev1.Status != http.StatusBadRequest || ev1.Model != "unknown-model" {
		t.Fatalf("unexpected failed stats event: %+v", ev1)
	}
}

func TestLargeRequestOver16MiBAndMaxBytesRejection(t *testing.T) {
	var seenUserBytes int
	srv, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		pMap, _ := body["params"].(map[string]any)
		msgs, _ := pMap["messages"].([]any)
		if len(msgs) > 0 {
			m0, _ := msgs[0].(map[string]any)
			parts, _ := m0["content"].([]any)
			if len(parts) > 0 {
				p0, _ := parts[0].(map[string]any)
				txt, _ := p0["text"].(string)
				seenUserBytes = len(txt)
			}
		}
		_, _ = io.WriteString(w, "{\"type\":\"text-delta\",\"text\":\"ok\"}\n{\"type\":\"finish\",\"finishReason\":\"stop\"}\n")
	})
	defer cleanup()

	logDir := t.TempDir()
	if err := srv.EnableFileLogging(logDir); err != nil {
		t.Fatalf("EnableFileLogging: %v", err)
	}
	defer srv.CloseLogger()

	// 1. 超过旧 16 MiB 上限的 20 MiB 请求应完整通过，不再被静默截断。
	bigContent := strings.Repeat("a", 20*1024*1024)
	reqBody := `{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"` + bigContent + `"}]}`
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST 20MiB request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("20MiB request expected 200, got %d", resp.StatusCode)
	}
	if seenUserBytes != len(bigContent) {
		t.Fatalf("upstream received %d bytes, want %d", seenUserBytes, len(bigContent))
	}

	// 2. 超出 MaxBytesReader 上限应显式返回 413 并记录到磁盘日志。
	srv.maxBodyBytes = 1024
	overResp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"`+strings.Repeat("b", 4096)+`"}]}`))
	if err != nil {
		t.Fatalf("POST over-limit request: %v", err)
	}
	var errOut map[string]any
	_ = json.NewDecoder(overResp.Body).Decode(&errOut)
	overResp.Body.Close()
	if overResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized request, got %d (%+v)", overResp.StatusCode, errOut)
	}

	_, logs := srv.Snapshot()
	if len(logs) < 2 || logs[0].Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected logged 413 entry, got %+v", logs)
	}
	if logs[1].RequestBytes <= 20*1024*1024 {
		t.Fatalf("expected 20MiB request_bytes recorded, got %d", logs[1].RequestBytes)
	}
}

func TestServerReloadsLatest100LogsOnRestart(t *testing.T) {
	logDir := t.TempDir()
	fl, err := NewFileLogger(logDir)
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	for i := 1; i <= 125; i++ {
		if err := fl.Append(LogEntry{
			Method: "POST",
			Path:   "/v1/chat/completions",
			Model:  strings.Repeat("m", 1) + string(rune('a'+(i%26))),
			Status: 200,
			InputTokens: int64(i),
		}); err != nil {
			t.Fatalf("seed log %d: %v", i, err)
		}
	}
	_ = fl.Close()

	srv, _, _, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	defer cleanup()
	if err := srv.EnableFileLogging(logDir); err != nil {
		t.Fatalf("EnableFileLogging: %v", err)
	}
	defer srv.CloseLogger()

	stats, logs := srv.Snapshot()
	if len(logs) != 100 {
		t.Fatalf("expected 100 reloaded logs, got %d", len(logs))
	}
	if logs[0].InputTokens != 125 || logs[99].InputTokens != 26 {
		t.Fatalf("unexpected log window: first=%d last=%d", logs[0].InputTokens, logs[99].InputTokens)
	}
	if stats.TotalRequests != 0 {
		t.Fatalf("reloading history must not inflate current session stats, got %+v", stats)
	}

	// 清空界面内存日志不应删除磁盘文件。
	srv.ClearLogs()
	_, afterClear := srv.Snapshot()
	if len(afterClear) != 0 {
		t.Fatalf("expected 0 in-memory logs after ClearLogs, got %d", len(afterClear))
	}
	fl2, err := NewFileLogger(logDir)
	if err != nil {
		t.Fatalf("reopen logger: %v", err)
	}
	defer fl2.Close()
	persisted, _ := fl2.LoadRecent(100)
	if len(persisted) != 100 {
		t.Fatalf("expected disk logs preserved after ClearLogs, got %d", len(persisted))
	}
}
