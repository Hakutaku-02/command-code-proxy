// Package proxy 实现面向 Command Code 的本地 OpenAI Chat Completions 兼容网关与流式翻译。
package proxy

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"time"
)

// ErrModelNotAllowed 表示客户端请求的模型未出现在网关放行配置中。
var ErrModelNotAllowed = errors.New("请求的模型未在网关放行列表中")

// UpstreamUsage 表示 Command Code /alpha/generate 返回的 token 计数。
type UpstreamUsage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	ReasoningTokens  int64
}

// UpstreamToolCall 表示上游返回的单个工具调用。
type UpstreamToolCall struct {
	ID   string
	Name string
	Args string
}

// UpstreamEvent 表示从 NDJSON 行解析出的统一流式事件。
type UpstreamEvent struct {
	Type         string
	Text         string
	ToolCall     *UpstreamToolCall
	FinishReason string
	Usage        UpstreamUsage
	Error        string
}

// NormalizedRequest 保存经模型白名单校验并转换后的上游请求负载。
type NormalizedRequest struct {
	Model      string
	Stream     bool
	WorkingDir string
	Payload    map[string]any
}

func baseCCConfig(workingDir string) map[string]any {
	return map[string]any{
		"workingDir":    workingDir,
		"date":          time.Now().Format("2006-01-02"),
		"environment":   runtime.GOOS,
		"structure":     []string{},
		"isGitRepo":     false,
		"currentBranch": "",
		"mainBranch":    "",
		"gitStatus":     "",
		"recentCommits": []string{},
	}
}

func resolveWorkingDir(cwd string, texts ...string) string {
	if s := strings.TrimSpace(cwd); s != "" {
		return s
	}
	for _, txt := range texts {
		if dir := extractWorkingDirFromText(txt); dir != "" {
			return dir
		}
	}
	return "."
}

var workingDirPrefixes = []string{
	"primary working directory:",
	"current working directory:",
	"working directory:",
}

func extractWorkingDirFromText(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(strings.TrimLeft(line, " \t\r-*"))
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		for _, prefix := range workingDirPrefixes {
			if !strings.HasPrefix(lower, prefix) {
				continue
			}
			val := strings.TrimSpace(trimmed[len(prefix):])
			if strings.HasPrefix(val, "\"") && strings.HasSuffix(val, "\".") {
				val = strings.TrimSuffix(val, ".")
			}
			if strings.HasPrefix(val, "\"") && strings.HasSuffix(val, "\"") {
				var unquoted string
				if json.Unmarshal([]byte(val), &unquoted) == nil {
					val = strings.TrimSpace(unquoted)
				} else {
					val = strings.TrimSpace(strings.Trim(val, "\""))
				}
			} else {
				val = strings.TrimSpace(strings.Trim(val, "`"))
			}
			if val != "" && !strings.Contains(val, "{{") {
				return val
			}
		}
	}
	return ""
}

// NormalizeFinishReason 将上游返回的结束原因（如 tool-calls / content-filter）规范为 OpenAI 标准值。
func NormalizeFinishReason(raw string, hasToolCalls bool) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "tool-calls", "tool_calls", "tool_use":
		return "tool_calls"
	case "content-filter", "content_filter":
		return "content_filter"
	case "length", "max_tokens", "max_output_tokens":
		return "length"
	}
	if hasToolCalls {
		return "tool_calls"
	}
	return "stop"
}

func toUserContentParts(raw any) []map[string]any {
	var parts []map[string]any
	switch v := raw.(type) {
	case string:
		parts = append(parts, map[string]any{"type": "text", "text": v})
	case []any:
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			t, _ := m["type"].(string)
			switch t {
			case "", "text", "input_text", "output_text":
				if txt, _ := m["text"].(string); txt != "" {
					parts = append(parts, map[string]any{"type": "text", "text": txt})
				}
			case "image_url":
				var imgURL string
				switch iv := m["image_url"].(type) {
				case string:
					imgURL = iv
				case map[string]any:
					imgURL, _ = iv["url"].(string)
				}
				if imgURL == "" {
					continue
				}
				if strings.HasPrefix(imgURL, "data:") {
					mime := "image/png"
					if semi := strings.IndexAny(imgURL[5:], ";,"); semi > 0 {
						if parsed := strings.TrimSpace(imgURL[5 : 5+semi]); parsed != "" {
							mime = parsed
						}
					}
					parts = append(parts, map[string]any{
						"type":     "image",
						"image":    imgURL,
						"mimeType": mime,
					})
				} else {
					parts = append(parts, map[string]any{"type": "text", "text": imgURL})
				}
			}
		}
	}
	if len(parts) == 0 {
		parts = []map[string]any{{"type": "text", "text": ""}}
	}
	return parts
}

func toWireTools(raw any) []map[string]any {
	out := make([]map[string]any, 0)
	list, ok := raw.([]any)
	if !ok {
		return out
	}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		var name, desc string
		var schema any
		if fn, ok := m["function"].(map[string]any); ok {
			name, _ = fn["name"].(string)
			desc, _ = fn["description"].(string)
			schema = fn["parameters"]
			if schema == nil {
				schema = fn["input_schema"]
			}
		} else {
			name, _ = m["name"].(string)
			desc, _ = m["description"].(string)
			schema = m["input_schema"]
			if schema == nil {
				schema = m["parameters"]
			}
		}
		if strings.TrimSpace(name) == "" {
			continue
		}
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"name":         name,
			"description":  desc,
			"input_schema": schema,
		})
	}
	return out
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func extractText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			t, _ := m["type"].(string)
			if t == "" || t == "text" || t == "input_text" || t == "output_text" {
				if txt, _ := m["text"].(string); txt != "" {
					if sb.Len() > 0 {
						sb.WriteByte('\n')
					}
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	default:
		return ""
	}
}

func appendSystemPrompt(cur, next string) string {
	next = strings.TrimSpace(next)
	if next == "" {
		return cur
	}
	if cur == "" {
		return next
	}
	return cur + "\n\n" + next
}

// BuildFromChatCompletions 校验客户端请求的模型是否放行，并将其转为 CC /alpha/generate 期望的封包格式。
func BuildFromChatCompletions(body []byte, cwd string, resolveModel func(string) (string, bool)) (NormalizedRequest, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return NormalizedRequest{}, fmt.Errorf("解析请求 JSON 失败: %w", err)
	}
	reqModel, _ := raw["model"].(string)
	reqModel = strings.TrimSpace(reqModel)
	if reqModel == "" {
		return NormalizedRequest{}, fmt.Errorf("%w: model 不能为空", ErrModelNotAllowed)
	}
	if resolveModel == nil {
		return NormalizedRequest{}, ErrModelNotAllowed
	}
	canonicalID, ok := resolveModel(reqModel)
	if !ok || strings.TrimSpace(canonicalID) == "" {
		return NormalizedRequest{}, fmt.Errorf("%w: %s", ErrModelNotAllowed, reqModel)
	}

	stream, _ := raw["stream"].(bool)
	sysPrompt := appendSystemPrompt("", extractText(raw["system"]))
	ccMsgs := make([]map[string]any, 0)
	userTexts := make([]string, 0)
	toolNamesByID := make(map[string]string)

	if msgs, ok := raw["messages"].([]any); ok {
		for _, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			switch role {
			case "system", "developer":
				sysPrompt = appendSystemPrompt(sysPrompt, extractText(m["content"]))
			case "tool":
				callID, _ := m["tool_call_id"].(string)
				name := toolNamesByID[callID]
				if name == "" {
					name, _ = m["name"].(string)
				}
				if name == "" {
					name = "unknown"
				}
				ccMsgs = append(ccMsgs, map[string]any{
					"role": "tool",
					"content": []map[string]any{
						{
							"type":       "tool-result",
							"toolCallId": callID,
							"toolName":   name,
							"output": map[string]any{
								"type":  "text",
								"value": extractText(m["content"]),
							},
						},
					},
				})
			case "assistant":
				parts := make([]map[string]any, 0, 2)
				if rc, _ := m["reasoning_content"].(string); rc != "" {
					parts = append(parts, map[string]any{"type": "reasoning", "text": rc})
				}
				if txt := extractText(m["content"]); txt != "" {
					parts = append(parts, map[string]any{"type": "text", "text": txt})
				}
				if tcs, ok := m["tool_calls"].([]any); ok {
					for _, tcItem := range tcs {
						tc, ok := tcItem.(map[string]any)
						if !ok {
							continue
						}
						id, _ := tc["id"].(string)
						fn, _ := tc["function"].(map[string]any)
						name, _ := fn["name"].(string)
						argStr, _ := fn["arguments"].(string)
						inputObj := map[string]any{}
						if strings.TrimSpace(argStr) != "" {
							var parsed map[string]any
							if json.Unmarshal([]byte(argStr), &parsed) == nil && parsed != nil {
								inputObj = parsed
							} else {
								inputObj["raw"] = argStr
							}
						}
						if id != "" && name != "" {
							toolNamesByID[id] = name
						}
						parts = append(parts, map[string]any{
							"type":       "tool-call",
							"toolCallId": id,
							"toolName":   name,
							"input":      inputObj,
						})
					}
				}
				if len(parts) == 0 {
					parts = append(parts, map[string]any{"type": "text", "text": ""})
				}
				ccMsgs = append(ccMsgs, map[string]any{
					"role":    "assistant",
					"content": parts,
				})
			default:
				if txt := extractText(m["content"]); txt != "" {
					userTexts = append(userTexts, txt)
				}
				ccMsgs = append(ccMsgs, map[string]any{
					"role":    "user",
					"content": toUserContentParts(m["content"]),
				})
			}
		}
	}

	maxTokens := 64000
	if mt, ok := toInt(raw["max_tokens"]); ok && mt > 0 {
		maxTokens = mt
	} else if mt, ok := toInt(raw["max_completion_tokens"]); ok && mt > 0 {
		maxTokens = mt
	}

	params := map[string]any{
		"model":      canonicalID,
		"messages":   ccMsgs,
		"tools":      toWireTools(raw["tools"]),
		"max_tokens": maxTokens,
		"stream":     true,
	}
	if sysPrompt != "" {
		params["system"] = sysPrompt
	}
	if temp, exists := raw["temperature"]; exists && temp != nil {
		params["temperature"] = temp
	}
	if effort, _ := raw["reasoning_effort"].(string); strings.TrimSpace(effort) != "" {
		params["reasoning_effort"] = strings.TrimSpace(effort)
	}

	workingDir := resolveWorkingDir(cwd, append([]string{sysPrompt}, userTexts...)...)
	payload := map[string]any{
		"config":         baseCCConfig(workingDir),
		"memory":         "",
		"taste":          nil,
		"skills":         nil,
		"permissionMode": "standard",
		"params":         params,
	}
	return NormalizedRequest{Model: canonicalID, Stream: stream, WorkingDir: workingDir, Payload: payload}, nil
}

// ParseNDJSONStream 逐行解析 CC /alpha/generate 返回的 NDJSON（也兼容带 data: 前缀的 SSE 行）。
func ParseNDJSONStream(r io.Reader, onEvent func(UpstreamEvent) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if line == "" || line == "[DONE]" {
				continue
			}
		}
		ev, ok := parseSingleLine(line)
		if !ok {
			continue
		}
		if err := onEvent(ev); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func parseSingleLine(line string) (UpstreamEvent, bool) {
	var obj map[string]any
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return UpstreamEvent{Type: "text-delta", Text: line}, true
	}
	evType, _ := obj["type"].(string)
	switch evType {
	case "text-delta", "reasoning-delta":
		txt := firstStr(obj, "text", "delta", "textDelta", "reasoning")
		return UpstreamEvent{Type: evType, Text: txt}, true
	case "tool-call":
		id := firstStr(obj, "toolCallId", "id")
		if id == "" {
			id = fmt.Sprintf("call_%d", time.Now().UnixNano())
		}
		name := firstStr(obj, "toolName", "name")
		argsRaw := obj["args"]
		if argsRaw == nil {
			argsRaw = obj["input"]
		}
		argsJSON := "{}"
		switch v := argsRaw.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				argsJSON = v
			}
		default:
			if v != nil {
				if b, err := json.Marshal(v); err == nil {
					argsJSON = string(b)
				}
			}
		}
		return UpstreamEvent{
			Type:     "tool-call",
			ToolCall: &UpstreamToolCall{ID: id, Name: name, Args: argsJSON},
		}, true
	case "cache-write-tokens":
		if w := numField(obj, "tokens", "cacheWriteTokens", "cache_write_tokens", "count"); w > 0 {
			return UpstreamEvent{
				Type:  "cache-write-tokens",
				Usage: UpstreamUsage{CacheWriteTokens: w},
			}, true
		}
		return UpstreamEvent{}, false
	case "tool-input-start", "tool-input-delta", "tool-input-end",
		"text-start", "text-end",
		"reasoning-start", "reasoning-end",
		"tool-result", "provider-metadata",
		"start", "start-step", "finish-step", "file", "source":
		return UpstreamEvent{}, false
	case "finish":
		reason := firstStr(obj, "finishReason", "reason")
		if reason == "" {
			reason = "stop"
		}
		return UpstreamEvent{
			Type:         "finish",
			FinishReason: reason,
			Usage:        extractUsage(obj),
		}, true
	case "abort":
		return UpstreamEvent{Type: "abort", FinishReason: "stop", Usage: extractUsage(obj)}, true
	case "error":
		msg := firstStr(obj, "error", "message")
		if msg == "" {
			if rawErr, ok := obj["error"].(map[string]any); ok {
				msg = firstStr(rawErr, "message", "error")
			}
		}
		if msg == "" {
			msg = "upstream stream error"
		}
		return UpstreamEvent{Type: "error", Error: msg}, true
	default:
		if evType == "" {
			if txt := firstStr(obj, "text", "delta"); txt != "" {
				return UpstreamEvent{Type: "text-delta", Text: txt}, true
			}
		}
		if errObj, ok := obj["error"].(map[string]any); ok {
			return UpstreamEvent{Type: "error", Error: firstStr(errObj, "message", "error")}, true
		}
		return UpstreamEvent{}, false
	}
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func extractUsage(obj map[string]any) UpstreamUsage {
	var u UpstreamUsage
	usageMap, ok := obj["totalUsage"].(map[string]any)
	if !ok {
		usageMap, ok = obj["usage"].(map[string]any)
	}
	if !ok {
		return u
	}
	u.InputTokens = numField(usageMap, "inputTokens", "prompt_tokens", "input_tokens")
	u.OutputTokens = numField(usageMap, "outputTokens", "completion_tokens", "output_tokens")
	u.CacheReadTokens = numField(usageMap, "cacheReadTokens", "cachedInputTokens", "cache_read_input_tokens", "cache_read_tokens", "prompt_cache_hit_tokens", "cached_tokens")
	u.CacheWriteTokens = numField(usageMap, "cacheWriteTokens", "cacheCreationInputTokens", "cache_creation_input_tokens", "cache_write_tokens")
	u.ReasoningTokens = numField(usageMap, "reasoningTokens", "reasoning_tokens", "thinkingTokens", "thinking_tokens")
	for _, detKey := range []string{"inputTokenDetails", "prompt_tokens_details"} {
		if det, ok := usageMap[detKey].(map[string]any); ok {
			if u.CacheReadTokens == 0 {
				if c := numField(det, "cacheReadTokens", "cachedTokens", "cached_tokens", "cache_read_tokens"); c > 0 {
					u.CacheReadTokens = c
				}
			}
			if u.CacheWriteTokens == 0 {
				if cw := numField(det, "cacheWriteTokens", "cache_write_tokens", "cacheCreationTokens", "cache_creation_tokens"); cw > 0 {
					u.CacheWriteTokens = cw
				}
			}
		}
	}
	for _, detKey := range []string{"outputTokenDetails", "completion_tokens_details"} {
		if det, ok := usageMap[detKey].(map[string]any); ok && u.ReasoningTokens == 0 {
			if r := numField(det, "reasoningTokens", "reasoning_tokens", "thinkingTokens", "thinking_tokens"); r > 0 {
				u.ReasoningTokens = r
			}
		}
	}
	return u
}

func numField(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		if v, exists := m[k]; exists {
			switch n := v.(type) {
			case float64:
				return int64(n)
			case int64:
				return n
			}
		}
	}
	return 0
}
