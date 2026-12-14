package llm

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

func CloneMessages(messages []LLMMessage) []LLMMessage {
	out := append([]LLMMessage(nil), messages...)
	for i := range out {
		out[i].Segments = append([]MessageSegment(nil), messages[i].Segments...)
		out[i].ToolCalls = append([]ToolCallRequest(nil), messages[i].ToolCalls...)
	}
	return out
}

func TextSegments(text string) []MessageSegment {
	if text == "" {
		return nil
	}
	return []MessageSegment{{Type: SegmentText, Text: text}}
}

// SetSegmentText replaces all text content while retaining non-text segments.
func SetSegmentText(segments []MessageSegment, text string) []MessageSegment {
	out := make([]MessageSegment, 0, len(segments)+1)
	inserted := false
	for _, segment := range segments {
		if segment.Type != SegmentText {
			out = append(out, segment)
			continue
		}
		if !inserted && text != "" {
			segment.Text = text
			out = append(out, segment)
			inserted = true
		}
	}
	if !inserted && text != "" {
		out = append([]MessageSegment{{Type: SegmentText, Text: text}}, out...)
	}
	return out
}

// SegmentsTextOnly returns only text segment content.
func SegmentsTextOnly(segments []MessageSegment) string {
	var text strings.Builder
	for _, segment := range segments {
		if segment.Type != SegmentText {
			continue
		}
		text.WriteString(segment.Text)
	}
	return strings.TrimSpace(text.String())
}

// SegmentsContentText returns readable plain text for storage, logs and summary.
func SegmentsContentText(segments []MessageSegment) string {
	return strings.TrimSpace(SegmentsRawContentText(segments))
}

// SegmentsRawContentText renders readable text and media references without
// trimming text whitespace. Logging callers retain the original indentation.
func SegmentsRawContentText(segments []MessageSegment) string {
	var text strings.Builder
	imageIndex := 0
	for _, segment := range segments {
		switch segment.Type {
		case SegmentText:
			text.WriteString(segment.Text)
		case SegmentImage:
			if strings.TrimSpace(segment.URL) != "" || segment.MediaID != "" {
				imageIndex++
				writeSegmentText(&text, ImageReferenceText(segment, imageIndex))
			} else {
				writeSegmentLabel(&text, "图片", "", segment.Name, segment.Text, segment.MIMEType)
			}
		case SegmentFile:
			source := displaySegmentURL(segment.URL)
			if segment.MediaID != "" {
				source = segment.MediaID
			}
			writeSegmentLabel(&text, "文件", source, segment.Name, segment.Text, segment.MIMEType)
		}
	}
	return text.String()
}

// MediaReferences 在一条消息内按媒体类型分别编号。
type MediaReferences struct {
	imageIndex int
	fileIndex  int
}

// Label 生成与原生附件配对的文本标签。
func (refs *MediaReferences) Label(segment MessageSegment) string {
	switch segment.Type {
	case SegmentImage:
		refs.imageIndex++
		return ImageReferenceText(segment, refs.imageIndex)
	case SegmentFile:
		refs.fileIndex++
		return mediaReferenceText(segment, "文件", refs.fileIndex)
	}
	return ""
}

// ImageReferenceText returns the text label paired with one image in an LLM request.
func ImageReferenceText(segment MessageSegment, index int) string {
	return mediaReferenceText(segment, "图片", index)
}

func mediaReferenceText(segment MessageSegment, kind string, index int) string {
	if strings.TrimSpace(segment.URL) == "" && segment.MediaID == "" {
		return ""
	}
	parts := []string{fmt.Sprintf("%s %d", kind, index)}
	if name := strings.TrimSpace(segment.Name); name != "" {
		parts = append(parts, "名称："+name)
	}
	if segment.MediaID != "" {
		parts = append(parts, "媒体 ID："+segment.MediaID)
	} else if reusableURL, ok := reusableMediaURL(segment.URL); ok {
		parts = append(parts, "引用 URL："+reusableURL)
	} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(segment.URL)), "data:") {
		parts = append(parts, "内嵌"+kind+"，无可复用 URL")
	} else {
		parts = append(parts, "无可复用 URL")
	}
	return "[" + strings.Join(parts, "；") + "]"
}

func reusableMediaURL(value string) (string, bool) {
	value = strings.TrimSpace(value)
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) {
		return "", false
	}
	return value, true
}

func displaySegmentURL(value string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "data:") {
		return ""
	}
	return value
}

func PrependSegmentText(segments []MessageSegment, prefix string) []MessageSegment {
	if prefix == "" {
		return segments
	}
	out := append([]MessageSegment(nil), segments...)
	for i := range out {
		if out[i].Type == SegmentText {
			out[i].Text = prefix + out[i].Text
			return out
		}
	}
	return append([]MessageSegment{{Type: SegmentText, Text: prefix}}, out...)
}

func AppendSegmentText(segments []MessageSegment, suffix string) []MessageSegment {
	if suffix == "" {
		return segments
	}
	out := append([]MessageSegment(nil), segments...)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Type == SegmentText {
			out[i].Text += suffix
			return out
		}
	}
	return append(out, MessageSegment{Type: SegmentText, Text: suffix})
}

func ReplaceSegmentText(segments []MessageSegment, pattern *regexp.Regexp, replacement string, all bool) []MessageSegment {
	out := append([]MessageSegment(nil), segments...)
	for i := range out {
		if out[i].Type != SegmentText {
			continue
		}
		if all {
			out[i].Text = pattern.ReplaceAllString(out[i].Text, replacement)
			continue
		}
		loc := pattern.FindStringIndex(out[i].Text)
		if loc == nil {
			continue
		}
		out[i].Text = out[i].Text[:loc[0]] + pattern.ReplaceAllString(out[i].Text[loc[0]:loc[1]], replacement) + out[i].Text[loc[1]:]
		return out
	}
	return out
}

func HasImageSegment(segments []MessageSegment) bool {
	for _, segment := range segments {
		if segment.Type == SegmentImage {
			return true
		}
	}
	return false
}

func SetLatestUserSegments(messages []LLMMessage, segments []MessageSegment) []LLMMessage {
	out := append([]LLMMessage(nil), messages...)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Role == RoleUser {
			out[i].Segments = append([]MessageSegment(nil), segments...)
			return out
		}
	}
	return out
}

func writeSegmentText(text *strings.Builder, value string) {
	if value == "" {
		return
	}
	if text.Len() > 0 {
		text.WriteString(" ")
	}
	text.WriteString(value)
}

func writeSegmentLabel(text *strings.Builder, kind string, values ...string) {
	if text.Len() > 0 {
		text.WriteString(" ")
	}
	text.WriteString("[")
	text.WriteString(kind)
	if value := firstNonEmpty(values...); value != "" {
		text.WriteString(": ")
		text.WriteString(value)
	}
	text.WriteString("]")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
