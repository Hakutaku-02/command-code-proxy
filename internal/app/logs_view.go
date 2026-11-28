package app

import (
	"fmt"
	"sort"
	"strings"

	"github.com/egoist/mygo/ui"

	"cmdc-proxy/internal/logging"
)

const (
	logFilterAll     = 0
	logFilterRequest = 1
	logFilterApp     = 2
	logFilterIssues  = 3
)

func (a *GatewayApp) viewLogsTab(c *ui.Context, t *ui.Theme) {
	var entries []logging.Entry
	if a.logStore != nil {
		entries, _ = a.logStore.Snapshot()
	}
	filtered := filterLogEntries(entries, a.logFilterIdx)

	ui.Column(c).Grow(1).Gap(10).Children(func() {
		ui.Row(c).Wrap().GapX(8).GapY(8).Padding(0, scrollTrackGutter, 0, 0).AlignItems(ui.Center).Children(func() {
			ui.Segmented(c.Key("log-filter"), &a.logFilterIdx, "全部", "请求", "操作与系统", "仅异常")
			if len(filtered) == len(entries) {
				ui.Textf(c, "最近 %d 条", len(entries)).FontSize(12).TextColor(t.TextMuted).Shrink(0)
			} else {
				ui.Textf(c, "显示 %d / %d 条", len(filtered), len(entries)).FontSize(12).TextColor(t.TextMuted).Shrink(0)
			}
			ui.Spacer(c)
			if ui.Button(c.Key("log-clear"), "清空全部").Shrink(0).Disabled(len(entries) == 0).Clicked() {
				if a.logStore != nil {
					a.logStore.ClearMemory()
				}
			}
		})

		if len(entries) == 0 {
			ui.Column(c).Grow(1).Center().Padding(0, scrollTrackGutter, 0, 0).Children(func() {
				ui.Text(c, "暂无运行日志").FontSize(14).TextColor(t.TextMuted)
			})
			return
		}
		if len(filtered) == 0 {
			ui.Column(c).Grow(1).Center().Padding(0, scrollTrackGutter, 0, 0).Children(func() {
				ui.Text(c, "当前筛选条件下暂无日志").FontSize(14).TextColor(t.TextMuted)
			})
			return
		}

		ui.Scroll(c.Key("log-scroll")).Grow(1).Children(func() {
			ui.Column(c).Gap(6).Padding(0, scrollTrackGutter, 6, 0).Children(func() {
				for idx, entry := range filtered {
					entry := entry
					idx := idx
					ui.Row(c.Key(fmt.Sprintf("log-row-%d", idx))).Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Text(c.Key(fmt.Sprintf("log-ts-%d", idx)), entry.Timestamp.Local().Format("15:04:05")).
							FontSize(11).TextColor(t.TextMuted).Shrink(0)
						pillBadge(c.Key(fmt.Sprintf("log-kind-%d", idx)), logKindLabel(entry.Kind), logKindColor(t, entry))
						ui.Text(c.Key(fmt.Sprintf("log-msg-%d", idx)), formatLogEntryText(entry)).
							FontSize(12).TextColor(logLevelColor(t, entry.Level)).Grow(1)
					})
				}
			})
		})
	})
}

func filterLogEntries(entries []logging.Entry, filterIdx int) []logging.Entry {
	switch filterIdx {
	case logFilterRequest:
		out := make([]logging.Entry, 0, len(entries))
		for _, e := range entries {
			if e.Kind == logging.KindRequest {
				out = append(out, e)
			}
		}
		return out
	case logFilterApp:
		out := make([]logging.Entry, 0, len(entries))
		for _, e := range entries {
			if e.Kind == logging.KindAction || e.Kind == logging.KindSystem {
				out = append(out, e)
			}
		}
		return out
	case logFilterIssues:
		out := make([]logging.Entry, 0, len(entries))
		for _, e := range entries {
			if e.Level == logging.LevelWarn || e.Level == logging.LevelError {
				out = append(out, e)
			}
		}
		return out
	default:
		return entries
	}
}

func logKindLabel(kind logging.Kind) string {
	switch kind {
	case logging.KindRequest:
		return "请求"
	case logging.KindAction:
		return "操作"
	default:
		return "系统"
	}
}

func logKindColor(t *ui.Theme, entry logging.Entry) ui.Color {
	switch entry.Level {
	case logging.LevelError:
		return t.Danger
	case logging.LevelWarn:
		return t.Warning
	}
	switch entry.Kind {
	case logging.KindRequest:
		return t.Accent
	case logging.KindAction:
		return t.Success
	default:
		return t.TextMuted
	}
}

func logLevelColor(t *ui.Theme, lv logging.Level) ui.Color {
	switch lv {
	case logging.LevelError:
		return t.Danger
	case logging.LevelWarn:
		return t.Warning
	default:
		return t.Text
	}
}

func formatLogEntryText(entry logging.Entry) string {
	if entry.Kind == logging.KindRequest && entry.Request != nil {
		return formatRequestLogText(entry.Request, entry.Error)
	}
	msg := strings.TrimSpace(entry.Message)
	if msg == "" {
		msg = strings.TrimSpace(entry.Action)
	}
	if entry.Target != "" {
		msg += " · " + entry.Target
	}
	if len(entry.Fields) > 0 {
		keys := make([]string, 0, len(entry.Fields))
		for k := range entry.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, entry.Fields[k]))
		}
		msg += " (" + strings.Join(parts, ", ") + ")"
	}
	if entry.Error != "" {
		if msg != "" {
			msg += "  |  " + entry.Error
		} else {
			msg = entry.Error
		}
	}
	return msg
}

func formatRequestLogText(r *logging.RequestInfo, errMsg string) string {
	parts := []string{strings.TrimSpace(r.Method + " " + r.Path)}
	if r.Model != "" {
		parts = append(parts, r.Model)
	}
	statusText := fmt.Sprintf("%d (%dms)", r.Status, r.DurationMs)
	if r.Stream {
		statusText += " stream"
	}
	parts = append(parts, statusText)

	if (r.Status < 400 && errMsg == "") || r.InputTokens > 0 || r.OutputTokens > 0 || r.CacheReadTokens > 0 || r.ReasoningTokens > 0 {
		tokText := fmt.Sprintf("in:%d out:%d", r.InputTokens, r.OutputTokens)
		if r.CacheReadTokens > 0 {
			tokText += fmt.Sprintf(" cached:%d", r.CacheReadTokens)
		}
		if r.ReasoningTokens > 0 {
			tokText += fmt.Sprintf(" reason:%d", r.ReasoningTokens)
		}
		parts = append(parts, tokText)
	}
	if r.RequestBytes > 0 {
		parts = append(parts, "req:"+formatByteSize(r.RequestBytes))
	}
	if r.Account != "" {
		parts = append(parts, "acc:"+r.Account)
	}
	if r.Stage != "" {
		parts = append(parts, "stage:"+r.Stage)
	}
	if errMsg != "" {
		parts = append(parts, errMsg)
	}
	return strings.Join(parts, "  |  ")
}

func formatByteSize(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
	)
	switch {
	case n >= mb:
		return fmt.Sprintf("%.1fMB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1fKB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%dB", n)
	}
}
