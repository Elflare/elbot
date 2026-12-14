package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	"elbot/internal/llm"
	api "elbot/internal/llm/gemini"
	"elbot/internal/storage"
)

func TestRequestProjectsPreparedMedia(t *testing.T) {
	state := transcript{history: map[string][]json.RawMessage{}, wireIDs: map[string]string{}}
	call := llm.ToolCallRequest{Name: "view_image", ID: "local"}
	if err := state.load(storage.Message{ID: "assistant-message", ToolCalls: []llm.ToolCallRequest{call}}, json.RawMessage(`[{"functionCall":{"name":"view_image","id":"wire","args":{}},"thoughtSignature":"opaque"}]`)); err != nil {
		t.Fatal(err)
	}
	image := llm.MessageSegment{Type: llm.SegmentImage, URL: "data:image/png;base64,AA==", MIMEType: "image/png", Name: "tool.png"}
	file := llm.MessageSegment{Type: llm.SegmentFile, URL: "https://media.invalid/document.pdf", MIMEType: "application/pdf"}
	body, err := state.request([]llm.LLMMessage{
		{Role: llm.RoleUser, Segments: []llm.MessageSegment{image, file}},
		{Role: llm.RoleAssistant, Segments: llm.TextSegments("plain history before the signed batch")},
		{Role: llm.RoleAssistant, MessageID: "assistant-message", ToolCalls: []llm.ToolCallRequest{call}},
		{Role: llm.RoleTool, Name: call.Name, ToolCallID: call.ID, Segments: []llm.MessageSegment{image}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	contents := body["contents"].([]api.Content)
	if !strings.Contains(string(contents[0].Parts[0]), `[图片 1；名称：tool.png`) ||
		!strings.Contains(string(contents[0].Parts[1]), `"inlineData":{"data":"AA==","mimeType":"image/png"}`) ||
		!strings.Contains(string(contents[0].Parts[2]), `[文件 1；引用 URL：https://media.invalid/document.pdf]`) ||
		!strings.Contains(string(contents[0].Parts[3]), `"fileUri":"https://media.invalid/document.pdf"`) ||
		!strings.Contains(string(contents[2].Parts[0]), `"thoughtSignature":"opaque"`) ||
		!strings.Contains(string(contents[3].Parts[0]), `"id":"wire"`) ||
		!strings.Contains(string(contents[3].Parts[0]), `"$ref":"1-tool.png"`) ||
		!strings.Contains(string(contents[3].Parts[0]), `"displayName":"1-tool.png"`) {
		t.Fatalf("unexpected media projection: %+v", contents)
	}
}
