// Package cc 封装 Command Code 上游转发、OAuth 登录回调与配额查询。
package cc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultBaseURL               = "https://api.commandcode.ai"
	DefaultWebURL                = "https://commandcode.ai"
	DefaultCLIVer                = "1.96.2"
	FallbackCLIVer               = "1.96.2"
	MinSupportedCLIVer           = "1.96.0"
	cliSurface                   = "cli"
	generateEndpoint             = "/v1/generate"
	whoamiEndpoint               = "/v1/whoami"
	billingCreditsEndpoint       = "/v1/billing/credits"
	billingSubscriptionsEndpoint = "/v1/billing/subscriptions"
)

// RequestMeta 保存转发到 /v1/generate 所需的上下文请求头参数。
type RequestMeta struct {
	Cwd        string
	SessionID  string
	CLIVersion string
}

// Client 负责向 Command Code 上游服务发起请求。
type Client struct {
	mu         sync.RWMutex
	BaseURL    string
	WebURL     string
	CLIVersion string
	HTTP       *http.Client
}

// SetCLIVersion 并发安全地更新默认使用的 Command Code CLI 版本号。
func (c *Client) SetCLIVersion(v string) {
	if c == nil || v == "" {
		return
	}
	c.mu.Lock()
	c.CLIVersion = v
	c.mu.Unlock()
}

func (c *Client) cliVersion() string {
	c.mu.RLock()
	ver := c.CLIVersion
	c.mu.RUnlock()
	if ver == "" {
		return DefaultCLIVer
	}
	return ver
}

// NewClient 创建一个默认配置的 Command Code 上游客户端。
func NewClient(cliVersion string) *Client {
	if cliVersion == "" {
		cliVersion = DetectCLIVersion(FallbackCLIVer)
	}
	return &Client{
		BaseURL:    DefaultBaseURL,
		WebURL:     DefaultWebURL,
		CLIVersion: cliVersion,
		HTTP: &http.Client{
			// 流式响应可能持续较久，总超时交给调用方的 request ctx 控制，这里仅防无限挂死。
			Timeout: 10 * time.Minute,
		},
	}
}

// DetectCLIVersion 从本机已安装的 command-code npm 包读取版本号；若未找到或低于最低支持版本则返回有效兜底版本。
func DetectCLIVersion(fallback string) string {
	fallback = strings.TrimSpace(fallback)
	if fallback == "" || isVersionBelow(fallback, MinSupportedCLIVer) {
		fallback = DefaultCLIVer
	}
	for _, p := range cliPackageCandidates() {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var pkg struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(raw, &pkg) == nil {
			ver := strings.TrimSpace(pkg.Version)
			if ver != "" && !isVersionBelow(ver, MinSupportedCLIVer) {
				return ver
			}
		}
	}
	return fallback
}

func cliPackageCandidates() []string {
	home, _ := os.UserHomeDir()
	appData := os.Getenv("APPDATA")
	candidates := []string{
		filepath.Join(home, ".npm-global", "lib", "node_modules", "command-code", "package.json"),
		filepath.Join(home, ".local", "lib", "node_modules", "command-code", "package.json"),
	}
	if appData != "" {
		candidates = append(candidates, filepath.Join(appData, "npm", "node_modules", "command-code", "package.json"))
	}
	for _, envKey := range []string{"NPM_CONFIG_PREFIX", "npm_config_prefix"} {
		if prefix := strings.TrimSpace(os.Getenv(envKey)); prefix != "" {
			candidates = append(candidates,
				filepath.Join(prefix, "node_modules", "command-code", "package.json"),
				filepath.Join(prefix, "lib", "node_modules", "command-code", "package.json"),
			)
		}
	}
	for _, bin := range []string{"command-code", "cmdc"} {
		if exe, err := exec.LookPath(bin); err == nil && exe != "" {
			if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
				exe = resolved
			}
			dir := filepath.Dir(exe)
			candidates = append(candidates,
				filepath.Join(dir, "node_modules", "command-code", "package.json"),
				filepath.Join(dir, "..", "lib", "node_modules", "command-code", "package.json"),
				filepath.Join(dir, "..", "node_modules", "command-code", "package.json"),
			)
		}
	}
	seen := make(map[string]bool, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, p := range candidates {
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	return out
}

// Generate 向 /v1/generate 发送翻译后的请求，返回原始 *http.Response 供调用方流式/非流式读取。
func (c *Client) Generate(ctx context.Context, apiKey string, payload any, meta RequestMeta) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+generateEndpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	ver := strings.TrimSpace(meta.CLIVersion)
	if ver == "" || isVersionBelow(ver, MinSupportedCLIVer) {
		ver = c.cliVersion()
		if ver == "" || isVersionBelow(ver, MinSupportedCLIVer) {
			ver = DefaultCLIVer
		}
	}
	slug := "workspace"
	if meta.Cwd != "" {
		if b := filepath.Base(meta.Cwd); b != "" && b != "." && b != string(filepath.Separator) {
			slug = b
		}
	}
	sess := strings.TrimSpace(meta.SessionID)
	if sess == "" {
		sess = NewUUIDv4()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "cli")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("x-command-code-version", ver)
	req.Header.Set("x-cli-environment", "production")
	req.Header.Set("x-cli-surface", cliSurface)
	req.Header.Set("x-project-slug", slug)
	req.Header.Set("x-taste-learning", "false")
	req.Header.Set("x-session-id", sess)
	req.Header.Set("traceparent", fmt.Sprintf("00-%s-%s-01", randomHex(16), randomHex(8)))

	httpCli := c.HTTP
	if httpCli == nil {
		httpCli = http.DefaultClient
	}
	return httpCli.Do(req)
}

// QuotaInfo 汇总从 Command Code 账单与限额接口拉取到的账号用量、窗口配额与余额。
type QuotaInfo struct {
	UserID           string    `json:"user_id"`
	Email            string    `json:"email"`
	UserName         string    `json:"user_name"`
	PlanID           string    `json:"plan_id"`
	Plan             string    `json:"plan"`
	SubStatus        string    `json:"sub_status"`
	MonthlyCredits   float64   `json:"monthly_credits"`
	MonthlyCap       float64   `json:"monthly_cap"`
	MonthlyResetAt   int64     `json:"monthly_reset_at"`
	MonthlyRatio     float64   `json:"monthly_ratio"`
	HasMonthly       bool      `json:"has_monthly"`
	FiveHourUsed     float64   `json:"five_hour_used"`
	FiveHourCap      float64   `json:"five_hour_cap"`
	FiveHourResetAt  int64     `json:"five_hour_reset_at"`
	FiveHourExceeded bool      `json:"five_hour_exceeded"`
	FiveHourRatio    float64   `json:"five_hour_ratio"`
	HasFiveHour      bool      `json:"has_five_hour"`
	WeeklyUsed       float64   `json:"weekly_used"`
	WeeklyCap        float64   `json:"weekly_cap"`
	WeeklyResetAt    int64     `json:"weekly_reset_at"`
	WeeklyExceeded   bool      `json:"weekly_exceeded"`
	WeeklyRatio      float64   `json:"weekly_ratio"`
	HasWeekly        bool      `json:"has_weekly"`
	CreditsLeft      *float64  `json:"credits_left,omitempty"`
	CreditsTotal     *float64  `json:"credits_total,omitempty"`
	CreditsUsed      *float64  `json:"credits_used,omitempty"`
	LimitSummary     string    `json:"limit_summary"`
	Ratio            float64   `json:"ratio"` // 0..1 剩余比例，供进度条直接渲染
	HasRatio         bool      `json:"has_ratio"`
	UpdatedAt        time.Time `json:"updated_at"`
	Error            string    `json:"error,omitempty"`
}

var planSpecs = []struct {
	prefix     string
	name       string
	monthlyCap float64
}{
	{"individual-go-v1", "Go-v1 订阅", 10.0},
	{"individual-go", "Go 订阅", 10.0},
	{"individual-provider", "Provider 订阅", 15.0},
	{"individual-pro-v1", "Pro-v1 订阅", 80.0},
	{"individual-pro", "Pro 订阅", 30.0},
	{"individual-goat", "GOAT 订阅", 70.0},
	{"individual-max", "Max 订阅", 150.0},
	{"individual-ultra", "Ultra 订阅", 300.0},
	{"teams-pro", "Teams Pro 订阅", 40.0},
	{"goat", "GOAT 订阅", 70.0},
	{"ultra", "Ultra 订阅", 300.0},
	{"max", "Max 订阅", 150.0},
	{"pro", "Pro 订阅", 30.0},
	{"go", "Go 订阅", 10.0},
}

// ResolvePlan 按原版 0.8.5 / 0.86.1 查表将 plan_id 映射为套餐展示名和月度总额度上限。
func ResolvePlan(planID string) (string, float64) {
	trimmed := strings.TrimSpace(planID)
	if trimmed == "" {
		return "", 10.0
	}
	norm := strings.ReplaceAll(strings.ToLower(trimmed), "_", "-")
	for _, spec := range planSpecs {
		if norm == spec.prefix || strings.HasPrefix(norm, spec.prefix+"-") {
			return spec.name, spec.monthlyCap
		}
	}
	return trimmed, 10.0
}

// FetchQuota 查询 /v1/whoami?limits=1，并携带 orgId 并发查询 /v1/billing/credits 与 /v1/billing/subscriptions。
func (c *Client) FetchQuota(ctx context.Context, apiKey string) QuotaInfo {
	info := QuotaInfo{UpdatedAt: time.Now()}
	if apiKey == "" {
		info.Error = "缺少 API Key"
		return info
	}
	qCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	ver := c.cliVersion()
	if ver == "" || isVersionBelow(ver, MinSupportedCLIVer) {
		ver = DefaultCLIVer
	}

	type res struct {
		data map[string]any
		err  error
		code int
	}
	get := func(path string) res {
		base := strings.TrimRight(c.BaseURL, "/")
		if base == "" {
			base = DefaultBaseURL
		}
		req, err := http.NewRequestWithContext(qCtx, http.MethodGet, base+path, nil)
		if err != nil {
			return res{err: err}
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("User-Agent", "cli")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("x-command-code-version", ver)
		req.Header.Set("x-cli-environment", "production")
		req.Header.Set("x-cli-surface", cliSurface)
		httpCli := c.HTTP
		if httpCli == nil {
			httpCli = http.DefaultClient
		}
		resp, err := httpCli.Do(req)
		if err != nil {
			return res{err: err}
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		if resp.StatusCode >= 400 {
			_, _, msg := ParseUpstreamError(resp.StatusCode, body)
			return res{code: resp.StatusCode, err: fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)}
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		return res{data: m, code: resp.StatusCode}
	}

	who := get(whoamiEndpoint + "?limits=1")
	var orgID string
	if who.data != nil {
		orgID = pickString(who.data, "org.id", "orgId", "org_id")
	}
	orgQuery := ""
	if orgID != "" {
		orgQuery = "?orgId=" + url.QueryEscape(orgID)
	}

	credCh := make(chan res, 1)
	subCh := make(chan res, 1)
	go func() { credCh <- get(billingCreditsEndpoint + orgQuery) }()
	go func() { subCh <- get(billingSubscriptionsEndpoint + orgQuery) }()

	cred, sub := <-credCh, <-subCh
	if who.err != nil && cred.err != nil && sub.err != nil {
		info.Error = fmt.Sprintf("查询失败: %v", who.err)
		return info
	}
	if who.data != nil {
		info.UserID = pickString(who.data, "user_id", "userId", "id", "user.id")
		info.Email = pickString(who.data, "email", "user.email")
		info.UserName = pickString(who.data, "user_name", "userName", "name", "user.name")
		if p := pickString(who.data, "planId", "plan_id", "plan", "tier", "limits.plan"); p != "" {
			info.PlanID = p
		}
	}
	if cred.data != nil {
		if p := pickString(cred.data, "credits.planId", "credits.plan_id", "planId", "plan_id", "plan"); p != "" && info.PlanID == "" {
			info.PlanID = p
		}
	}
	if sub.data != nil {
		if p := pickSubPlanID(sub.data); p != "" {
			info.PlanID = p
		}
		if st := pickString(sub.data, "status", "subscription.status", "data.status"); st != "" {
			info.SubStatus = st
		}
		info.MonthlyResetAt = pickSubPeriodEndMs(sub.data)
	}

	var explicitTotal *float64
	if cred.data != nil {
		explicitTotal = pickFloat(cred.data, "monthlyCap", "monthly_cap", "credits.monthlyCap", "credits.monthly_cap", "total", "limit", "granted", "allowance", "data.total", "data.limit")
	}
	planName, mappedCap := ResolvePlan(info.PlanID)
	if explicitTotal != nil && *explicitTotal > 0 {
		info.MonthlyCap = *explicitTotal
	} else {
		info.MonthlyCap = mappedCap
	}
	if planName != "" {
		info.Plan = planName
	}

	if cred.data != nil {
		if info.MonthlyResetAt == 0 {
			info.MonthlyResetAt = pickTimestampMs(cred.data,
				"credits.resetAt", "credits.reset_at", "credits.currentPeriodEnd", "credits.current_period_end",
				"currentPeriodEnd", "current_period_end", "resetAt", "reset_at",
			)
		}
		if mc := pickFloat(cred.data,
			"credits.monthlyCredits", "credits.remainingCredits",
			"monthlyCredits", "monthly_credits",
			"remaining", "balance", "available", "data.remaining", "data.balance",
		); mc != nil {
			val := *mc
			if val < 0 {
				val = 0
			}
			info.MonthlyCredits = val
			info.HasMonthly = true
			leftCopy := val
			capCopy := info.MonthlyCap
			info.CreditsLeft = &leftCopy
			info.CreditsTotal = &capCopy
			if info.MonthlyCap > 0 {
				info.MonthlyRatio = clamp01(val / info.MonthlyCap)
				info.Ratio = info.MonthlyRatio
				info.HasRatio = true
				used := info.MonthlyCap - val
				if used < 0 {
					used = 0
				}
				info.CreditsUsed = &used
			}
		}

		if fh := pickMap(cred.data, "windowLimits.fiveHour", "window_limits.five_hour", "fiveHour", "five_hour"); fh != nil {
			used := pickFloat(fh, "used")
			capVal := pickFloat(fh, "cap", "limit")
			if used != nil || capVal != nil {
				info.HasFiveHour = true
				if used != nil {
					info.FiveHourUsed = *used
				}
				if capVal != nil {
					info.FiveHourCap = *capVal
				}
				info.FiveHourResetAt = pickTimestampMs(fh, "resetAt", "reset_at", "resetsAt", "resets_at")
				if ex, ok := pickBool(fh, "exceeded"); ok {
					info.FiveHourExceeded = ex
				} else if info.FiveHourCap > 0 && info.FiveHourUsed >= info.FiveHourCap {
					info.FiveHourExceeded = true
				}
				info.FiveHourRatio = calcRemainingRatio(info.FiveHourUsed, info.FiveHourCap, info.FiveHourExceeded)
			}
		}

		if wk := pickMap(cred.data, "windowLimits.weekly", "window_limits.weekly", "weekly"); wk != nil {
			used := pickFloat(wk, "used")
			capVal := pickFloat(wk, "cap", "limit")
			if used != nil || capVal != nil {
				info.HasWeekly = true
				if used != nil {
					info.WeeklyUsed = *used
				}
				if capVal != nil {
					info.WeeklyCap = *capVal
				}
				info.WeeklyResetAt = pickTimestampMs(wk, "resetAt", "reset_at", "resetsAt", "resets_at")
				if ex, ok := pickBool(wk, "exceeded"); ok {
					info.WeeklyExceeded = ex
				} else if info.WeeklyCap > 0 && info.WeeklyUsed >= info.WeeklyCap {
					info.WeeklyExceeded = true
				}
				info.WeeklyRatio = calcRemainingRatio(info.WeeklyUsed, info.WeeklyCap, info.WeeklyExceeded)
			}
		}
	}

	if info.Plan == "" && (info.HasMonthly || info.HasFiveHour || info.HasWeekly) {
		info.Plan = "Go 订阅"
	}

	switch {
	case info.HasMonthly && info.MonthlyCap > 0:
		info.LimitSummary = fmt.Sprintf("月度剩余 $%.2f / $%.2f (%.0f%%)", info.MonthlyCredits, info.MonthlyCap, info.MonthlyRatio*100)
	case info.HasFiveHour && info.FiveHourCap > 0:
		rem := info.FiveHourCap - info.FiveHourUsed
		if rem < 0 {
			rem = 0
		}
		info.LimitSummary = fmt.Sprintf("5h 剩余 %.1f / %.1f", rem, info.FiveHourCap)
		if !info.HasRatio {
			info.Ratio = info.FiveHourRatio
			info.HasRatio = true
		}
	case who.data != nil:
		if rem := pickFloat(who.data, "limits.remaining", "limits.left"); rem != nil {
			if tot := pickFloat(who.data, "limits.limit", "limits.total"); tot != nil && *tot > 0 {
				info.Ratio = clamp01(*rem / *tot)
				info.HasRatio = true
				info.LimitSummary = fmt.Sprintf("剩余 %.0f / %.0f", *rem, *tot)
			}
		}
	}
	if info.LimitSummary == "" {
		if info.Plan != "" {
			info.LimitSummary = "套餐: " + info.Plan
		} else {
			info.LimitSummary = "账号有效（接口未返回数值配额）"
		}
	}
	return info
}

func calcRemainingRatio(used, capVal float64, exceeded bool) float64 {
	if exceeded {
		return 0
	}
	if capVal <= 0 {
		return 1
	}
	rem := capVal - used
	if rem < 0 {
		rem = 0
	}
	return clamp01(rem / capVal)
}

func randomHex(numBytes int) string {
	b := make([]byte, numBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// NewUUIDv4 生成标准 RFC 4122 v4 UUID 字符串，用于 x-session-id 与顶层 threadId。
func NewUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// IsUUID 校验字符串是否符合标准 8-4-4-4-12 UUID 格式（大小写十六进制均接受）。
func IsUUID(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		ch := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if ch != '-' {
				return false
			}
			continue
		}
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

// ParseUpstreamError 从 Command Code 上游错误响应体中提取错误码、最低版本要求与可读提示。
func ParseUpstreamError(status int, body []byte) (code string, minVersion string, message string) {
	raw := strings.TrimSpace(string(body))
	if raw == "" {
		return "", "", fmt.Sprintf("HTTP %d", status)
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return "", "", raw
	}
	if errObj, ok := obj["error"].(map[string]any); ok {
		code = pickString(errObj, "code", "type")
		minVersion = pickString(errObj, "minVersion", "min_version")
		message = pickString(errObj, "message", "error")
	} else {
		code = pickString(obj, "code", "type")
		minVersion = pickString(obj, "minVersion", "min_version")
		message = pickString(obj, "message", "error")
	}
	if message == "" {
		message = raw
	}
	if minVersion != "" && !strings.Contains(message, minVersion) {
		message = fmt.Sprintf("%s (minVersion: %s)", message, minVersion)
	}
	return code, minVersion, message
}

func isVersionBelow(ver, minVer string) bool {
	a, okA := parseSemverTriplet(ver)
	b, okB := parseSemverTriplet(minVer)
	if !okA || !okB {
		return true
	}
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

func parseSemverTriplet(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" {
		return out, false
	}
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return out, false
	}
	for i := 0; i < len(parts); i++ {
		n := 0
		if parts[i] == "" {
			return out, false
		}
		for _, ch := range parts[i] {
			if ch < '0' || ch > '9' {
				return out, false
			}
			n = n*10 + int(ch-'0')
		}
		out[i] = n
	}
	return out, true
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func lookupNested(m map[string]any, dotted string) (any, bool) {
	parts := strings.Split(dotted, ".")
	var cur any = m
	for _, p := range parts {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		val, exists := obj[p]
		if !exists {
			return nil, false
		}
		cur = val
	}
	return cur, true
}

func pickString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := lookupNested(m, k); ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func pickFloat(m map[string]any, keys ...string) *float64 {
	for _, k := range keys {
		if v, ok := lookupNested(m, k); ok {
			switch n := v.(type) {
			case float64:
				val := n
				return &val
			case int64:
				val := float64(n)
				return &val
			}
		}
	}
	return nil
}

func pickMap(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		if v, ok := lookupNested(m, k); ok {
			if sub, ok := v.(map[string]any); ok {
				return sub
			}
		}
	}
	return nil
}

func pickBool(m map[string]any, keys ...string) (bool, bool) {
	for _, k := range keys {
		if v, ok := lookupNested(m, k); ok {
			if b, ok := v.(bool); ok {
				return b, true
			}
		}
	}
	return false, false
}

func pickSubPlanID(sub map[string]any) string {
	if p := pickString(sub, "planId", "plan_id", "data.planId", "data.plan_id", "subscription.planId", "subscription.plan_id"); p != "" {
		return p
	}
	if arr, ok := sub["data"].([]any); ok && len(arr) > 0 {
		if first, ok := arr[0].(map[string]any); ok {
			if p := pickString(first, "planId", "plan_id", "plan", "tier"); p != "" {
				return p
			}
		}
	}
	return pickString(sub, "plan", "tier", "product", "subscription.plan", "subscription.tier", "data.plan")
}

func pickSubPeriodEndMs(sub map[string]any) int64 {
	if ts := pickTimestampMs(sub,
		"data.currentPeriodEnd", "data.current_period_end", "data.resetAt", "data.reset_at",
		"currentPeriodEnd", "current_period_end", "resetAt", "reset_at",
		"subscription.currentPeriodEnd", "subscription.current_period_end",
	); ts > 0 {
		return ts
	}
	if arr, ok := sub["data"].([]any); ok && len(arr) > 0 {
		if first, ok := arr[0].(map[string]any); ok {
			return pickTimestampMs(first, "currentPeriodEnd", "current_period_end", "resetAt", "reset_at")
		}
	}
	return 0
}

func pickTimestampMs(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		v, ok := lookupNested(m, k)
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case float64:
			if t <= 0 {
				continue
			}
			if t < 1e11 {
				return int64(t * 1000)
			}
			return int64(t)
		case int64:
			if t <= 0 {
				continue
			}
			if t < 1e11 {
				return t * 1000
			}
			return t
		case string:
			s := strings.TrimSpace(t)
			if s == "" {
				continue
			}
			if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return parsed.UnixMilli()
			}
			if parsed, err := time.Parse(time.RFC3339, s); err == nil {
				return parsed.UnixMilli()
			}
			if n, err := strconv.ParseFloat(s, 64); err == nil && n > 0 {
				if n < 1e11 {
					return int64(n * 1000)
				}
				return int64(n)
			}
		}
	}
	return 0
}
