// 定义单次工具调用的请求与结果，提供结果的纯数据辅助。
package share

import (
	"elbot/internal/delivery"
	"elbot/internal/llm"
	"elbot/internal/logging"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// AbsolutePathWorkspaceWarning 由工具在前台使用绝对路径时附加到结果。
const AbsolutePathWorkspaceWarning = "临时绝对路径不切 workspace；多次在该目录操作 ⇒ workspace(path=该目录)"

// AbsolutePathWithinWorkspaceWarning 提示在当前 workspace 中使用相对路径。
const AbsolutePathWithinWorkspaceWarning = "目标在 workspace 内 ⇒ 须用相对路径。"

// TruncateLogContent bounds a log-only string to a positive Unicode character
// limit, including the ellipsis. Callers choose the content and limit; business
// results and execution arguments must remain unchanged.
func TruncateLogContent(text string, limit int) string {
	return logging.TruncateContent(text, limit)
}

// TimeoutDuration 将 timeout_s 转为执行时长；非正数使用工具默认值。
func TimeoutDuration(seconds float64, fallback time.Duration) (time.Duration, error) {
	if seconds <= 0 {
		return fallback, nil
	}
	nanos := seconds * float64(time.Second)
	if nanos < 1 || nanos >= 1<<63 {
		return 0, errors.New("timeout_s 超出可表示的时长范围")
	}
	return time.Duration(nanos), nil
}

type CallRequest struct {
	ID        string
	Name      string
	Arguments json.RawMessage
}

type Result struct {
	// Summary is prepended to the LLM result only; audit uses its independent summary.
	Summary string
	// NeedsElyphRules declares a language requirement of this result's content.
	NeedsElyphRules bool
	// DiscoveryText retains the insertion boundary between summary and details.
	DiscoveryText *DiscoveryText
	// Content is the text returned to the LLM for normal tool calls.
	Content string
	// Segments is the multimodal result returned to the LLM. Tools must use typed
	// segments for images/files instead of relying on URL guessing.
	Segments []llm.MessageSegment
	// Warnings are appended to the LLM-visible tool result to nudge future tool use.
	Warnings      []string
	Discovery     *DiscoveryResult // discover_tool 返回的结构化结果；普通工具不填。
	ActivateTools []string         // 请求激活的工具名，提交时仍按当前身份筛选。
	Outputs       []delivery.Output
	Changes       []delivery.ContentBlock `json:"-"` // Committed changes for display only, never model content.
}

// LogContent returns a log-only preview of the successful result, bounded to
// 1024 Unicode characters. Warnings and the independent summary are excluded.
func (r *Result) LogContent() string {
	body := ""
	if r != nil {
		body = r.Content
		if len(r.Segments) > 0 {
			body = llm.SegmentsRawContentText(r.Segments)
		}
	}
	return TruncateLogContent(body, 1024)
}

func (r *Result) LLMSegments() (segments []llm.MessageSegment) {
	if r == nil {
		return nil
	}
	if len(r.Segments) > 0 {
		segments = llm.AppendSegmentText(r.Segments, warningsSuffix(r.Warnings))
	} else {
		segments = llm.TextSegments(AppendWarnings(r.Content, r.Warnings))
	}
	if r.Summary != "" {
		segments = append(llm.TextSegments(r.Summary+"\n\n"), segments...)
	}
	return segments
}

func AppendWarnings(content string, warnings []string) string {
	warningText := formatWarnings(warnings)
	if warningText == "" {
		return content
	}
	content = strings.TrimRight(content, "\n")
	if strings.TrimSpace(content) == "" {
		return warningText
	}
	return content + "\n\n" + warningText
}

func formatWarnings(warnings []string) string {
	warnings = normalizeWarnings(warnings)
	if len(warnings) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Warnings:\n")
	for _, warning := range warnings {
		b.WriteString("- ")
		b.WriteString(strings.ReplaceAll(warning, "\n", "\n  "))
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func warningsSuffix(warnings []string) string {
	warningText := formatWarnings(warnings)
	if warningText == "" {
		return ""
	}
	return "\n\n" + warningText
}

func normalizeWarnings(warnings []string) []string {
	out := make([]string, 0, len(warnings))
	seen := map[string]bool{}
	for _, warning := range warnings {
		warning = strings.TrimSpace(warning)
		if warning == "" || seen[warning] {
			continue
		}
		seen[warning] = true
		out = append(out, warning)
	}
	return out
}
