// Package logging 提供统一的 JSONL 结构化日志模型与持久化存储，支持按天分片、过期清理与内存窗口快照。
package logging

import (
	"strings"
	"time"
	"unicode/utf8"
)

// Kind 表示日志条目的业务类别。
type Kind string

const (
	KindRequest Kind = "request"
	KindAction  Kind = "action"
	KindSystem  Kind = "system"
)

// Level 表示日志条目的严重程度。
type Level string

const (
	LevelInfo  Level = "info"
	LevelWarn  Level = "warn"
	LevelError Level = "error"
)

const (
	maxStoredErrorBytes   = 4096
	maxStoredMessageBytes = 1024
	maxStoredTargetBytes  = 256
	maxStoredFieldBytes   = 256
	truncatedSuffix       = "...(truncated)"
)

// RequestInfo 记录单次本地代理请求的协议、模型、账号与 Token 消耗摘要。
type RequestInfo struct {
	Method          string `json:"method"`
	Path            string `json:"path"`
	Model           string `json:"model,omitempty"`
	Account         string `json:"account,omitempty"`
	Stream          bool   `json:"stream,omitempty"`
	Status          int    `json:"status"`
	DurationMs      int64  `json:"duration_ms"`
	Stage           string `json:"stage,omitempty"`
	RequestBytes    int64  `json:"request_bytes,omitempty"`
	InputTokens     int64  `json:"input_tokens,omitempty"`
	OutputTokens    int64  `json:"output_tokens,omitempty"`
	CacheReadTokens int64  `json:"cache_read_tokens,omitempty"`
	ReasoningTokens int64  `json:"reasoning_tokens,omitempty"`
}

// Entry 表示统一时间线中的一条日志记录（覆盖代理请求、用户操作与系统事件）。
type Entry struct {
	Timestamp time.Time         `json:"timestamp"`
	Kind      Kind              `json:"kind"`
	Level     Level             `json:"level"`
	Action    string            `json:"action,omitempty"`
	Message   string            `json:"message,omitempty"`
	Target    string            `json:"target,omitempty"`
	Fields    map[string]string `json:"fields,omitempty"`
	Error     string            `json:"error,omitempty"`
	Request   *RequestInfo      `json:"request,omitempty"`
}

// IsValidKind 判断类别是否为受支持的日志类别。
func IsValidKind(k Kind) bool {
	return k == KindRequest || k == KindAction || k == KindSystem
}

func isValidLevel(lv Level) bool {
	return lv == LevelInfo || lv == LevelWarn || lv == LevelError
}

func normalizeEntry(e *Entry, now time.Time) {
	if e.Timestamp.IsZero() {
		e.Timestamp = now
	}
	if !IsValidKind(e.Kind) {
		if e.Request != nil {
			e.Kind = KindRequest
		} else {
			e.Kind = KindSystem
		}
	}

	e.Action = strings.TrimSpace(e.Action)
	e.Message = truncateUTF8(strings.TrimSpace(e.Message), maxStoredMessageBytes)
	e.Target = truncateUTF8(strings.TrimSpace(e.Target), maxStoredTargetBytes)
	e.Error = truncateUTF8(strings.TrimSpace(e.Error), maxStoredErrorBytes)

	if len(e.Fields) > 0 {
		copied := make(map[string]string, len(e.Fields))
		for k, v := range e.Fields {
			key := truncateUTF8(strings.TrimSpace(k), maxStoredFieldBytes)
			if key == "" {
				continue
			}
			copied[key] = truncateUTF8(strings.TrimSpace(v), maxStoredFieldBytes)
		}
		if len(copied) > 0 {
			e.Fields = copied
		} else {
			e.Fields = nil
		}
	} else {
		e.Fields = nil
	}

	if e.Request != nil {
		reqCopy := *e.Request
		reqCopy.Method = strings.TrimSpace(reqCopy.Method)
		reqCopy.Path = strings.TrimSpace(reqCopy.Path)
		reqCopy.Model = strings.TrimSpace(reqCopy.Model)
		reqCopy.Account = strings.TrimSpace(reqCopy.Account)
		reqCopy.Stage = strings.TrimSpace(reqCopy.Stage)
		e.Request = &reqCopy
	}

	if e.Level == "" {
		if e.Error != "" || (e.Kind == KindRequest && e.Request != nil && e.Request.Status >= 400) {
			e.Level = LevelError
		} else {
			e.Level = LevelInfo
		}
	} else if !isValidLevel(e.Level) {
		e.Level = LevelInfo
	}
}

func cloneEntry(e Entry) Entry {
	if e.Request != nil {
		reqCopy := *e.Request
		e.Request = &reqCopy
	}
	if len(e.Fields) > 0 {
		fieldsCopy := make(map[string]string, len(e.Fields))
		for k, v := range e.Fields {
			fieldsCopy[k] = v
		}
		e.Fields = fieldsCopy
	}
	return e
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncatedSuffix) {
		n := maxBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		return s[:n]
	}
	n := maxBytes - len(truncatedSuffix)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + truncatedSuffix
}
