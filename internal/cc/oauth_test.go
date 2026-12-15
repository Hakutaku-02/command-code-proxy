package cc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOAuthCallbackPOSTAndGET(t *testing.T) {
	sess, err := StartOAuth("https://commandcode.ai")
	if err != nil {
		t.Fatalf("StartOAuth failed: %v", err)
	}
	defer sess.Close()

	u, err := url.Parse(sess.AuthURL)
	if err != nil {
		t.Fatalf("parse AuthURL failed: %v", err)
	}
	cb := u.Query().Get("callback")
	if !strings.HasPrefix(cb, "http://127.0.0.1:") {
		t.Fatalf("unexpected callback url: %q", cb)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 验证 POST /callback 校验 state 并直接交付 APIKey。
	body, _ := json.Marshal(map[string]string{
		"state":    sess.State,
		"apiKey":   "cc_live_demo_key",
		"userId":   "uid-9",
		"userName": "tester",
		"email":    "tester@example.com",
	})
	resp, err := http.Post(cb, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST callback failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	res, err := sess.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if res.APIKey != "cc_live_demo_key" || res.UserID != "uid-9" || res.UserName != "tester" {
		t.Fatalf("unexpected OAuthResult: %+v", res)
	}
}

func TestOAuthCallbackFormPOSTAnd303Redirect(t *testing.T) {
	sess, err := StartOAuth("https://commandcode.ai")
	if err != nil {
		t.Fatalf("StartOAuth failed: %v", err)
	}
	defer sess.Close()

	u, _ := url.Parse(sess.AuthURL)
	cb := u.Query().Get("callback")

	// 模拟真实 GUI 行为：先在后台 goroutine 启动 Wait(ctx)，再由浏览器发送 POST /callback。
	type waitRes struct {
		res OAuthResult
		err error
	}
	waitCh := make(chan waitRes, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		res, err := sess.Wait(ctx)
		waitCh <- waitRes{res: res, err: err}
	}()

	form := url.Values{}
	form.Set("state", sess.State)
	form.Set("apiKey", "cc_form_token")
	form.Set("userId", "uid-form")
	form.Set("keyName", "cli-key-1")
	form.Set("email", "form@example.com")

	// 禁止自动跟随重定向以断言准确的 303 See Other。
	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noRedirect.PostForm(cb, form)
	if err != nil {
		t.Fatalf("PostForm callback failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 See Other, got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/callback/complete?state=") {
		t.Fatalf("unexpected redirect Location: %q", loc)
	}

	// Wait 返回结果后，浏览器跟随 303 访问 /callback/complete 仍应成功渲染。
	wr := <-waitCh
	if wr.err != nil {
		t.Fatalf("Wait failed: %v", wr.err)
	}
	if wr.res.APIKey != "cc_form_token" || wr.res.UserID != "uid-form" || wr.res.UserName != "cli-key-1" {
		t.Fatalf("unexpected form OAuthResult: %+v", wr.res)
	}

	cbURL, _ := url.Parse(cb)
	doneResp, err := http.Get(cbURL.Scheme + "://" + cbURL.Host + loc)
	if err != nil {
		t.Fatalf("GET complete page failed: %v", err)
	}
	htmlBytes, _ := io.ReadAll(doneResp.Body)
	doneResp.Body.Close()
	if doneResp.StatusCode != http.StatusOK || !strings.Contains(string(htmlBytes), "登录成功") {
		t.Fatalf("unexpected complete page status=%d body=%s", doneResp.StatusCode, string(htmlBytes))
	}
}

func TestFetchQuotaAndGenerateHeaders(t *testing.T) {
	var seenHeaders http.Header
	var seenPath string
	var seenCreditsOrgID string
	var seenSubsOrgID string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/generate":
			seenPath = r.URL.Path
			seenHeaders = r.Header.Clone()
			_, _ = io.WriteString(w, "{\"type\":\"text-delta\",\"text\":\"ok\"}\n{\"type\":\"finish\",\"finishReason\":\"stop\"}\n")
		case "/v1/whoami":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user_id": "u1",
				"email":   "u1@example.com",
				"org":     map[string]any{"id": "org_123"},
			})
		case "/v1/billing/credits":
			seenCreditsOrgID = r.URL.Query().Get("orgId")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"credits": map[string]any{
					"planId":         "individual-go-v1",
					"monthlyCredits": 0.66,
				},
				"windowLimits": map[string]any{
					"limited": true,
					"fiveHour": map[string]any{
						"used":     0.035,
						"cap":      3.0,
						"resetAt":  1796200000000,
						"exceeded": false,
					},
					"weekly": map[string]any{
						"used":     0.346,
						"cap":      6.0,
						"resetAt":  1796270801527,
						"exceeded": false,
					},
				},
			})
		case "/v1/billing/subscriptions":
			seenSubsOrgID = r.URL.Query().Get("orgId")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"planId":           "individual-go-v1",
					"status":           "active",
					"currentPeriodEnd": "2026-12-15T00:00:00Z",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cli := NewClient("1.96.2")
	cli.BaseURL = ts.URL

	resp, err := cli.Generate(context.Background(), "cc_secret", map[string]any{"model": "deepseek/deepseek-v4.1-flash"}, RequestMeta{
		Cwd:       `D:\Work\my-proj`,
		SessionID: "sess-abc",
	})
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	resp.Body.Close()

	if seenPath != "/v1/generate" {
		t.Fatalf("unexpected path: %s", seenPath)
	}
	if got := seenHeaders.Get("Authorization"); got != "Bearer cc_secret" {
		t.Fatalf("unexpected auth header: %q", got)
	}
	if got := seenHeaders.Get("x-command-code-version"); got != "1.96.2" {
		t.Fatalf("unexpected x-command-code-version: %q", got)
	}
	if got := seenHeaders.Get("x-cli-surface"); got != "cli" {
		t.Fatalf("unexpected x-cli-surface: %q", got)
	}
	if got := seenHeaders.Get("x-project-slug"); got != "my-proj" {
		t.Fatalf("unexpected project slug: %q", got)
	}
	if got := seenHeaders.Get("x-taste-learning"); got != "false" {
		t.Fatalf("unexpected x-taste-learning: %q", got)
	}
	if got := seenHeaders.Get("x-co-flag"); got != "" {
		t.Fatalf("did not expect obsolete x-co-flag header, got %q", got)
	}
	if got := seenHeaders.Get("traceparent"); !strings.HasPrefix(got, "00-") {
		t.Fatalf("missing traceparent: %q", got)
	}

	q := cli.FetchQuota(context.Background(), "cc_secret")
	if seenCreditsOrgID != "org_123" || seenSubsOrgID != "org_123" {
		t.Fatalf("expected orgId=org_123 on billing endpoints, got credits=%q subs=%q", seenCreditsOrgID, seenSubsOrgID)
	}
	if q.Error != "" || q.PlanID != "individual-go-v1" || q.Plan != "Go-v1 订阅" || q.MonthlyCap != 10 {
		t.Fatalf("unexpected plan/cap in quota result: %+v", q)
	}
	wantMonthlyReset := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).UnixMilli()
	if !q.HasMonthly || !q.HasFiveHour || !q.HasWeekly || q.MonthlyResetAt != wantMonthlyReset || q.FiveHourResetAt != 1796200000000 || q.WeeklyResetAt != 1796270801527 {
		t.Fatalf("missing nested quota windows: %+v", q)
	}
	if q.MonthlyRatio < 0.06 || q.MonthlyRatio > 0.07 || q.FiveHourRatio < 0.98 || q.WeeklyRatio < 0.94 {
		t.Fatalf("unexpected quota ratios: %+v", q)
	}
}

func TestDetectCLIVersionAndUpgradeRequiredError(t *testing.T) {
	prefix := t.TempDir()
	pkgDir := filepath.Join(prefix, "node_modules", "command-code")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir pkgDir: %v", err)
	}
	t.Setenv("NPM_CONFIG_PREFIX", prefix)
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("PATH", "")

	// 本机安装版本低于 1.96.0 时应自动回落到 DefaultCLIVer，不被降级。
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"version":"1.93.4"}`), 0o600); err != nil {
		t.Fatalf("write old pkg: %v", err)
	}
	if got := DetectCLIVersion("1.62.1"); got != DefaultCLIVer {
		t.Fatalf("expected %s when local CLI < 1.96.0, got %q", DefaultCLIVer, got)
	}

	// 若本地 CLI 已升级至 >= 1.96.0，则优先采用本机版本。
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"version":"1.96.5"}`), 0o600); err != nil {
		t.Fatalf("write new pkg: %v", err)
	}
	if got := DetectCLIVersion("1.96.2"); got != "1.96.5" {
		t.Fatalf("expected 1.96.5 from NPM_CONFIG_PREFIX, got %q", got)
	}

	code, minVer, msg := ParseUpstreamError(http.StatusForbidden, []byte(`{"success":false,"error":{"code":"upgrade_required","status":403,"minVersion":"1.96.0","message":"This version of Command Code is no longer supported."}}`))
	if code != "upgrade_required" || minVer != "1.96.0" || !strings.Contains(msg, "1.96.0") {
		t.Fatalf("unexpected parsed upgrade_required error: code=%q min=%q msg=%q", code, minVer, msg)
	}
}
