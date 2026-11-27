package cc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OAuthResult 保存浏览器回调直接交回的账号凭证（0.8.5 验证无二次换 token）。
type OAuthResult struct {
	UserID     string
	UserName   string
	Email      string
	APIKey     string
	BoundToken string
}

// OAuthSession 表示一次进行中的本地回环 OAuth 登录流程。
type OAuthSession struct {
	AuthURL string
	State   string

	mu           sync.Mutex
	ln           net.Listener
	srv          *http.Server
	doneCh       chan outcome
	completeCh   chan struct{}
	completeOnce sync.Once
	closed       bool
}

type outcome struct {
	res OAuthResult
	err error
}

// StartOAuth 启动本地 127.0.0.1 随机端口回调服务器并生成授权链接。
func StartOAuth(webBaseURL string) (*OAuthSession, error) {
	if strings.TrimSpace(webBaseURL) == "" {
		webBaseURL = DefaultWebURL
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("启动本地回调端口失败: %w", err)
	}
	state := randomHex(16)
	cbURL := fmt.Sprintf("http://%s/callback", ln.Addr().String())
	authURL := fmt.Sprintf(
		"%s/studio/auth/cli?callback=%s&state=%s&client=cmdc&mode=redirect",
		strings.TrimRight(webBaseURL, "/"),
		url.QueryEscape(cbURL),
		url.QueryEscape(state),
	)

	sess := &OAuthSession{
		AuthURL:    authURL,
		State:      state,
		ln:         ln,
		doneCh:     make(chan outcome, 1),
		completeCh: make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", sess.handleCallback)
	mux.HandleFunc("/callback/complete", sess.handleComplete)
	mux.HandleFunc("/cancel", sess.handleCancel)
	sess.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		err := sess.srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			sess.finish(outcome{err: err})
		}
	}()
	return sess, nil
}

// Wait 阻塞等待回调结果、取消信号或 ctx 超时；成功时保留端口等待浏览器完成 303 重定向页后再延迟关闭。
func (s *OAuthSession) Wait(ctx context.Context) (OAuthResult, error) {
	select {
	case out := <-s.doneCh:
		if out.err != nil {
			s.Close()
			return out.res, out.err
		}
		go func() {
			select {
			case <-s.completeCh:
				// 给浏览器保留短暂时间读取响应及请求 favicon。
				time.Sleep(500 * time.Millisecond)
			case <-time.After(10 * time.Second):
			}
			s.Close()
		}()
		return out.res, nil
	case <-ctx.Done():
		s.Close()
		return OAuthResult{}, ctx.Err()
	}
}

// Close 主动取消本次 OAuth 登录并关闭本地监听端口。
func (s *OAuthSession) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	s.finish(outcome{err: errors.New("登录已取消")})
	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.srv.Shutdown(shutCtx)
}

func (s *OAuthSession) finish(out outcome) {
	select {
	case s.doneCh <- out:
	default:
	}
}

func writeCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
}

func (s *OAuthSession) handleCallback(w http.ResponseWriter, r *http.Request) {
	writeCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	var payload struct {
		State      string `json:"state"`
		APIKey     string `json:"apiKey"`
		UserID     string `json:"userId"`
		UserName   string `json:"userName"`
		KeyName    string `json:"keyName"`
		Email      string `json:"email"`
		BoundToken string `json:"boundToken"`
	}
	if r.Method == http.MethodPost {
		rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024))
		if err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		trimmed := strings.TrimSpace(string(rawBody))
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		if strings.Contains(ct, "application/json") || strings.HasPrefix(trimmed, "{") {
			if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
				http.Error(w, "invalid json", http.StatusBadRequest)
				return
			}
		} else {
			form, err := url.ParseQuery(string(rawBody))
			if err != nil {
				http.Error(w, "invalid form body", http.StatusBadRequest)
				return
			}
			payload.State = form.Get("state")
			payload.APIKey = form.Get("apiKey")
			payload.UserID = form.Get("userId")
			payload.UserName = form.Get("userName")
			payload.KeyName = form.Get("keyName")
			payload.Email = form.Get("email")
			payload.BoundToken = form.Get("boundToken")
		}
	}

	// Query 参数统一作为兜底（兼容 GET 回调与混合跳转）。
	q := r.URL.Query()
	if payload.State == "" {
		payload.State = q.Get("state")
	}
	if payload.APIKey == "" {
		payload.APIKey = q.Get("apiKey")
	}
	if payload.UserID == "" {
		payload.UserID = q.Get("userId")
	}
	if payload.UserName == "" {
		payload.UserName = q.Get("userName")
	}
	if payload.KeyName == "" {
		payload.KeyName = q.Get("keyName")
	}
	if payload.UserName == "" && payload.KeyName != "" {
		payload.UserName = payload.KeyName
	}
	if payload.Email == "" {
		payload.Email = q.Get("email")
	}
	if payload.BoundToken == "" {
		payload.BoundToken = q.Get("boundToken")
	}

	if payload.State != s.State {
		http.Error(w, "state mismatch", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(payload.APIKey) == "" {
		http.Error(w, "missing apiKey", http.StatusBadRequest)
		return
	}

	s.finish(outcome{
		res: OAuthResult{
			UserID:     strings.TrimSpace(payload.UserID),
			UserName:   strings.TrimSpace(payload.UserName),
			Email:      strings.TrimSpace(payload.Email),
			APIKey:     strings.TrimSpace(payload.APIKey),
			BoundToken: strings.TrimSpace(payload.BoundToken),
		},
	})

	if r.Method == http.MethodPost {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", "/callback/complete?state="+url.QueryEscape(payload.State))
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	renderSuccessHTML(w, payload.UserName, payload.Email)
	s.completeOnce.Do(func() { close(s.completeCh) })
}

func (s *OAuthSession) handleComplete(w http.ResponseWriter, r *http.Request) {
	writeCORSHeaders(w)
	renderSuccessHTML(w, "", "")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	s.completeOnce.Do(func() { close(s.completeCh) })
}

func (s *OAuthSession) handleCancel(w http.ResponseWriter, r *http.Request) {
	writeCORSHeaders(w)
	s.finish(outcome{err: errors.New("用户在浏览器端取消了登录")})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte("<!doctype html><html><meta charset='utf-8'><body style='font-family:sans-serif;padding:40px'><h2>登录已取消</h2><p>可以关闭此页面并返回桌面网关。</p></body></html>"))
}

func renderSuccessHTML(w http.ResponseWriter, userName, email string) {
	who := userName
	if who == "" {
		who = email
	}
	if who == "" {
		who = "Command Code 账号"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w,
		"<!doctype html><html><meta charset='utf-8'><body style='font-family:system-ui,sans-serif;padding:48px;background:#0f172a;color:#e2e8f0'>"+
			"<h2>登录成功</h2><p>已导入 %s，现在可以关闭此浏览器标签页并回到桌面网关。</p></body></html>",
		html.EscapeString(who),
	)
}
