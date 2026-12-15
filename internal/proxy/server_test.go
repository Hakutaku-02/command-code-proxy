package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cmdc-proxy/internal/accounts"
	"cmdc-proxy/internal/cc"
	"cmdc-proxy/internal/config"
	"cmdc-proxy/internal/logging"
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

	cli := cc.NewClient("1.96.2")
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
	var lastSessionHeader string
	srv, mgr, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/generate" {
			http.NotFound(w, r)
			return
		}
		lastSessionHeader = r.Header.Get("x-session-id")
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

	ls, err := logging.NewStore("")
	if err != nil {
		t.Fatalf("logging.NewStore: %v", err)
	}
	srv.SetLogStore(ls)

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

	// 校验 /v1/generate 必需的顶层与 config/params 字段
	if mem, exists := lastPayload["memory"]; !exists || mem != nil {
		t.Fatalf("expected nil memory, got %#v (exists=%v)", lastPayload["memory"], exists)
	}
	if tid, _ := lastPayload["threadId"].(string); !cc.IsUUID(tid) || tid != lastSessionHeader {
		t.Fatalf("expected valid UUID threadId matching x-session-id=%q, got %#v", lastSessionHeader, lastPayload["threadId"])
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
	snapLogs, _ := ls.Snapshot()
	if len(snapLogs) == 0 || snapLogs[0].Request == nil || snapLogs[0].Request.CacheReadTokens != 3 || !snapLogs[0].Request.Stream {
		t.Fatalf("expected CacheReadTokens=3 and Stream=true in logged entry, got %+v", snapLogs)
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
	snapLogsAfterBad, _ := ls.Snapshot()
	if len(snapLogsAfterBad) == 0 || snapLogsAfterBad[0].Level != logging.LevelError || snapLogsAfterBad[0].Request == nil || snapLogsAfterBad[0].Request.Stage != "validate" {
		t.Fatalf("expected validate stage on rejected model log, got %+v", snapLogsAfterBad)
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

	stats := srv.Snapshot()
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
		if r.URL.Path != "/v1/generate" {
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
		if r.URL.Path != "/v1/generate" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w,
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
	if !ev0.Success || !ev0.Stream || ev0.Project != "my-agent" || ev0.ToolCalls != 1 || ev0.InputTokens != 30 || ev0.OutputTokens != 15 || ev0.CacheReadTokens != 10 || ev0.ReasoningTokens != 6 {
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
	ls, err := logging.NewStore(logDir)
	if err != nil {
		t.Fatalf("logging.NewStore: %v", err)
	}
	defer ls.Close()
	srv.SetLogStore(ls)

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

	logs, _ := ls.Snapshot()
	if len(logs) < 2 || logs[0].Kind != logging.KindRequest || logs[0].Level != logging.LevelError || logs[0].Request == nil || logs[0].Request.Status != http.StatusRequestEntityTooLarge || logs[0].Request.Stage != "read_body" {
		t.Fatalf("expected logged 413 entry at read_body stage, got %+v", logs)
	}
	if logs[1].Request == nil || logs[1].Request.RequestBytes <= 20*1024*1024 {
		t.Fatalf("expected 20MiB request_bytes recorded, got %+v", logs[1])
	}
}

func TestServerReloadsLatestLogsOnRestartAndSystemLogDoesNotCountRequests(t *testing.T) {
	logDir := t.TempDir()
	seedStore, err := logging.NewStore(logDir)
	if err != nil {
		t.Fatalf("logging.NewStore: %v", err)
	}
	baseTime := time.Now().Add(-time.Hour)
	for i := 1; i <= 225; i++ {
		if err := seedStore.RecordRequest(baseTime.Add(time.Duration(i)*time.Second), logging.RequestInfo{
			Method:      "POST",
			Path:        "/v1/chat/completions",
			Model:       "m" + string(rune('a'+(i%26))),
			Status:      200,
			InputTokens: int64(i),
		}, ""); err != nil {
			t.Fatalf("seed log %d: %v", i, err)
		}
	}
	_ = seedStore.Close()

	srv, _, _, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	defer cleanup()

	ls, err := logging.NewStore(logDir)
	if err != nil {
		t.Fatalf("reopen logging.NewStore: %v", err)
	}
	defer ls.Close()
	srv.SetLogStore(ls)

	logs, _ := ls.Snapshot()
	if len(logs) != logging.DefaultMaxMemoryEntries {
		t.Fatalf("expected %d reloaded logs, got %d", logging.DefaultMaxMemoryEntries, len(logs))
	}
	if logs[0].Request == nil || logs[0].Request.InputTokens != 225 || logs[199].Request == nil || logs[199].Request.InputTokens != 26 {
		t.Fatalf("unexpected log window: first=%+v last=%+v", logs[0], logs[199])
	}

	// 写入系统日志不应污染代理请求统计。
	if err := ls.RecordSystem(logging.LevelError, "proxy.serve", "监听异常", "127.0.0.1:11459", "port busy"); err != nil {
		t.Fatalf("RecordSystem: %v", err)
	}
	stats := srv.Snapshot()
	if stats.TotalRequests != 0 {
		t.Fatalf("reloading history and system logs must not inflate current session stats, got %+v", stats)
	}

	// 清空界面内存日志不应删除磁盘文件。
	ls.ClearMemory()
	afterClear, _ := ls.Snapshot()
	if len(afterClear) != 0 {
		t.Fatalf("expected 0 in-memory logs after ClearMemory, got %d", len(afterClear))
	}
	reopened, err := logging.NewStore(logDir)
	if err != nil {
		t.Fatalf("reopen logger: %v", err)
	}
	defer reopened.Close()
	persisted, _ := reopened.LoadRecent(200)
	if len(persisted) != 200 {
		t.Fatalf("expected disk logs preserved after ClearMemory, got %d", len(persisted))
	}
}

func TestRequestFailureStagesRecordedInLogStore(t *testing.T) {
	mode := "ok"
	srv, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "upstream_502":
			http.Error(w, "upstream overloaded", http.StatusBadGateway)
		case "stream_err":
			_, _ = io.WriteString(w, "{\"type\":\"text-delta\",\"text\":\"partial\"}\n{\"type\":\"error\",\"error\":\"stream interrupted\"}\n")
		default:
			_, _ = io.WriteString(w, "{\"type\":\"text-delta\",\"text\":\"ok\"}\n{\"type\":\"finish\",\"finishReason\":\"stop\"}\n")
		}
	})
	defer cleanup()

	ls, err := logging.NewStore("")
	if err != nil {
		t.Fatalf("logging.NewStore: %v", err)
	}
	srv.SetLogStore(ls)

	// 1. upstream 阶段失败（上游 HTTP 502）
	mode = "upstream_502"
	r1, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST upstream_502: %v", err)
	}
	r1.Body.Close()

	// 2. stream 阶段失败（SSE 流内错误事件）
	mode = "stream_err"
	r2, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST stream_err: %v", err)
	}
	_, _ = io.ReadAll(r2.Body)
	r2.Body.Close()

	// 3. auth 阶段失败（无可用账号）
	if err := srv.store.Remove("u1"); err != nil {
		t.Fatalf("remove account u1: %v", err)
	}
	r3, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST auth_err: %v", err)
	}
	r3.Body.Close()

	logs, _ := ls.Snapshot()
	if len(logs) != 3 {
		t.Fatalf("expected 3 logged failures, got %d", len(logs))
	}
	// 索引 0 为最新：auth -> stream -> upstream
	if logs[0].Request == nil || logs[0].Request.Stage != "auth" || logs[0].Request.Status != http.StatusUnauthorized {
		t.Fatalf("expected auth stage 401, got %+v", logs[0])
	}
	if logs[1].Request == nil || logs[1].Request.Stage != "stream" || !logs[1].Request.Stream || logs[1].Level != logging.LevelError {
		t.Fatalf("expected stream stage error, got %+v", logs[1])
	}
	if logs[2].Request == nil || logs[2].Request.Stage != "upstream" || logs[2].Request.Status != http.StatusBadGateway {
		t.Fatalf("expected upstream stage 502, got %+v", logs[2])
	}
}

func TestBuildFromChatCompletionsClampsSmallMaxTokens(t *testing.T) {
	resolve := func(id string) (string, bool) { return id, true }
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "default_omitted",
			body: `{"model":"Qwen/Qwen4-Max","messages":[{"role":"user","content":"hi"}]}`,
			want: 64000,
		},
		{
			name: "clamp_small_max_tokens",
			body: `{"model":"Qwen/Qwen4-Max","max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`,
			want: 2048,
		},
		{
			name: "clamp_small_max_completion_tokens",
			body: `{"model":"Qwen/Qwen4-Max","max_completion_tokens":512,"messages":[{"role":"user","content":"hi"}]}`,
			want: 2048,
		},
		{
			name: "preserve_sufficient_max_tokens",
			body: `{"model":"Qwen/Qwen4-Max","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`,
			want: 4096,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := BuildFromChatCompletions([]byte(tc.body), "", resolve)
			if err != nil {
				t.Fatalf("BuildFromChatCompletions: %v", err)
			}
			params, _ := req.Payload["params"].(map[string]any)
			got, _ := params["max_tokens"].(int)
			if got != tc.want {
				t.Fatalf("params.max_tokens=%d, want %d", got, tc.want)
			}
		})
	}
}

func TestBufferedResponseWithPartialTextAndUpstreamErrorReturns502(t *testing.T) {
	srv, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "{\"type\":\"text-delta\",\"text\":\"half reply\"}\n{\"type\":\"error\",\"error\":\"upstream aborted mid-way\"}\n")
	})
	defer cleanup()

	ls, err := logging.NewStore("")
	if err != nil {
		t.Fatalf("logging.NewStore: %v", err)
	}
	srv.SetLogStore(ls)

	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST buffered partial error: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected HTTP 502 on upstream error after partial text, got %d body=%s", resp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), "upstream aborted mid-way") {
		t.Fatalf("expected error body to propagate upstream message, got %s", string(body))
	}

	logs, _ := ls.Snapshot()
	if len(logs) != 1 || logs[0].Request == nil || logs[0].Request.Status != http.StatusBadGateway || logs[0].Request.Stage != "upstream" {
		t.Fatalf("expected matching 502 upstream log, got %+v", logs)
	}
}

func TestUpdateConfigConcurrentWithRequestsNoRace(t *testing.T) {
	srv, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "{\"type\":\"text-delta\",\"text\":\"ok\"}\n{\"type\":\"finish\",\"finishReason\":\"stop\"}\n")
	})
	defer cleanup()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cfg := config.Config{CommandCodeVersion: "1.96.2"}
			if idx%2 == 0 {
				cfg.CommandCodeVersion = "1.97.0"
			}
			srv.UpdateConfig(cfg)
		}(i)

		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"ping"}]}`))
			if err != nil {
				t.Errorf("POST failed: %v", err)
				return
			}
			resp.Body.Close()
		}()
	}
	wg.Wait()
}

func TestServerSetOnChatCompleteReportsStatus(t *testing.T) {
	var upstreamStatus int
	srv, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if upstreamStatus == http.StatusTooManyRequests {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate limit"}`)
			return
		}
		_, _ = io.WriteString(w, "{\"type\":\"text-delta\",\"text\":\"ok\"}\n{\"type\":\"finish\",\"finishReason\":\"stop\"}\n")
	})
	defer cleanup()

	var mu sync.Mutex
	var statuses []int
	srv.SetOnChatComplete(func(status int) {
		mu.Lock()
		statuses = append(statuses, status)
		mu.Unlock()
	})

	// 1. 正常请求应触发回调 status=200
	upstreamStatus = http.StatusOK
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST 200: %v", err)
	}
	resp.Body.Close()

	// 2. 上游返回 429 时也应触发回调 status=429
	upstreamStatus = http.StatusTooManyRequests
	resp2, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST 429: %v", err)
	}
	resp2.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(statuses) != 2 || statuses[0] != http.StatusOK || statuses[1] != http.StatusTooManyRequests {
		t.Fatalf("unexpected onChatComplete statuses: %v", statuses)
	}
}

func TestUpstream403UpgradeRequiredFormatting(t *testing.T) {
	_, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"success":false,"error":{"code":"upgrade_required","status":403,"minVersion":"1.96.0","message":"This version of Command Code is no longer supported."}}`)
	})
	defer cleanup()

	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST 403: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", resp.StatusCode)
	}
	var out struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode error json: %v", err)
	}
	if out.Error.Type != "upgrade_required" || !strings.Contains(out.Error.Message, "1.96.0") {
		t.Fatalf("unexpected formatted 403 error: %+v", out.Error)
	}
}

func TestUpgradeRequiredAutoBumpAndRetry(t *testing.T) {
	var seenVersions []string
	var mu sync.Mutex
	srv, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		ver := r.Header.Get("x-command-code-version")
		mu.Lock()
		seenVersions = append(seenVersions, ver)
		mu.Unlock()
		if config.CompareSemver(ver, "1.98.0") < 0 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"success":false,"error":{"code":"upgrade_required","status":403,"message":"Upgrade required","minVersion":"1.98.0"}}`)
			return
		}
		_, _ = io.WriteString(w, "{\"type\":\"text-delta\",\"text\":\"upgraded-ok\"}\n{\"type\":\"finish\",\"finishReason\":\"stop\"}\n")
	})
	defer cleanup()

	srv.UpdateConfig(config.Config{CommandCodeVersion: "1.96.2"})
	var upgradedTo []string
	srv.SetOnVersionUpgrade(func(v string) {
		upgradedTo = append(upgradedTo, v)
	})

	// 1. 首次请求发送 1.96.2 触发 403 upgrade_required(minVersion=1.98.0)，应自动升级并重放成功。
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST 1 failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "upgraded-ok") {
		t.Fatalf("expected 200 upgraded-ok after auto retry, got status=%d body=%s", resp.StatusCode, string(body))
	}
	if len(upgradedTo) != 1 || upgradedTo[0] != "1.98.0" {
		t.Fatalf("expected SetOnVersionUpgrade(['1.98.0']), got %v", upgradedTo)
	}

	// 2. 后续请求直接携带 1.98.0，不再触发 403。
	resp2, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi2"}]}`))
	if err != nil {
		t.Fatalf("POST 2 failed: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on follow-up request, got %d", resp2.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenVersions) != 3 || seenVersions[0] != "1.96.2" || seenVersions[1] != "1.98.0" || seenVersions[2] != "1.98.0" {
		t.Fatalf("unexpected upstream version sequence: %v", seenVersions)
	}
}

func TestUpgradeRequiredNoInfiniteRetryWhenAlreadySatisfied(t *testing.T) {
	var hits int
	srv, _, gw, cleanup := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"success":false,"error":{"code":"upgrade_required","status":403,"minVersion":"1.96.0"}}`)
	})
	defer cleanup()

	srv.UpdateConfig(config.Config{CommandCodeVersion: "1.96.2"})
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 passthrough when minVersion already satisfied, got %d", resp.StatusCode)
	}
	if hits != 1 {
		t.Fatalf("expected exactly 1 upstream attempt without retry loop, got %d", hits)
	}
}
