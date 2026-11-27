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

	// 1. 短名 alias 自动对齐到 Command Code 官方全名并放行，且校验发往上游的封包 Schema
	for _, tc := range []struct {
		reqModel string
		wantSent string
	}{
		{"deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash"},
		{"mimo-v2.6", "xiaomi/mimo-v2.6-pro"},
		{"muse-spark-1.3-contributor", "meta/muse-spark-1.3-contributor"},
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
	}
	if len(seenModels) != 3 || seenModels[0] != "deepseek/deepseek-v4.1-flash" || seenModels[1] != "xiaomi/mimo-v2.6-pro" || seenModels[2] != "meta/muse-spark-1.3-contributor" {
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

	// 3. 未知模型与禁用模型直接拒绝
	badResp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-4o-unknown","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST bad model: %v", err)
	}
	var badOut map[string]any
	_ = json.NewDecoder(badResp.Body).Decode(&badOut)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown model expected 400, got %d", badResp.StatusCode)
	}

	if err := mgr.SetEnabled("meta/muse-spark-1.3-contributor", false); err != nil {
		t.Fatalf("SetEnabled false: %v", err)
	}
	disResp, _ := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"muse-spark-1.3-contributor","messages":[{"role":"user","content":"hi"}]}`))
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
