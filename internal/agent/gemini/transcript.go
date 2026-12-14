package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"elbot/internal/agent/share"
	"elbot/internal/llm"
	api "elbot/internal/llm/gemini"
	"elbot/internal/storage"
)

type transcript struct {
	history     map[string][]json.RawMessage // Local message ID to the original model Parts.
	wireIDs     map[string]string            // Local tool call ID to Gemini ID (which can be empty).
	parts       []json.RawMessage
	calls       []llm.ToolCallRequest
	callWireIDs []string
	replies     share.MessageCommitter
}

func (s *transcript) request(messages []llm.LLMMessage, tools []llm.ToolSchema) (map[string]any, error) {
	var contents []api.Content
	var system []json.RawMessage
	previous := llm.MessageRole("")
	for _, message := range messages {
		var parts []json.RawMessage
		role := "user"
		switch message.Role {
		case llm.RoleSystem:
			system = append(system, api.TextPart(llm.SegmentsContentText(message.Segments)))
			continue
		case llm.RoleAssistant:
			role = "model"
			parts = s.history[message.MessageID]
			if len(parts) == 0 {
				if len(message.ToolCalls) != 0 {
					return nil, fmt.Errorf("Gemini tool calls are missing their original Parts")
				}
				parts = messageParts(message.Segments)
			}
		case llm.RoleTool:
			id, ok := s.wireIDs[message.ToolCallID]
			if !ok {
				return nil, fmt.Errorf("Gemini result %q has no matching functionCall", message.ToolCallID)
			}
			parts = []json.RawMessage{functionResponse(message, id)}
		default:
			parts = messageParts(message.Segments)
		}
		if len(parts) == 0 {
			continue
		}
		// All responses to one parallel batch belong in one user content, before
		// any ordinary user input. Do not merge or reorder signed model Parts.
		if message.Role == previous && (previous == llm.RoleUser || previous == llm.RoleTool) {
			contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, parts...)
		} else {
			contents = append(contents, api.Content{Role: role, Parts: parts})
		}
		previous = message.Role
	}
	body := map[string]any{"contents": contents}
	if len(system) != 0 {
		body["systemInstruction"] = api.Content{Parts: system}
	}
	if len(tools) != 0 {
		declarations := make([]map[string]any, len(tools))
		for i, tool := range tools {
			declarations[i] = map[string]any{"name": tool.Name, "description": tool.Description, "parametersJsonSchema": tool.Parameters}
		}
		body["tools"] = []map[string]any{{"functionDeclarations": declarations}}
	}
	return body, nil
}

func messageParts(segments []llm.MessageSegment) []json.RawMessage {
	var parts []json.RawMessage
	var refs llm.MediaReferences
	for _, segment := range segments {
		if label := refs.Label(segment); label != "" {
			parts = append(parts, api.TextPart(label))
		}
		switch segment.Type {
		case llm.SegmentText:
			if segment.Text != "" {
				parts = append(parts, api.TextPart(segment.Text))
			}
		case llm.SegmentImage, llm.SegmentFile:
			parts = append(parts, mediaPart(segment, ""))
		}
	}
	return parts
}

func mediaPart(segment llm.MessageSegment, displayName string) json.RawMessage {
	kind, fields := "fileData", map[string]string{"mimeType": segment.MIMEType}
	if strings.HasPrefix(segment.URL, "data:") {
		kind = "inlineData"
		_, fields["data"], _ = strings.Cut(segment.URL, ",")
	} else {
		fields["fileUri"] = segment.URL
	}
	if displayName != "" {
		fields["displayName"] = displayName
	}
	part, _ := json.Marshal(map[string]any{kind: fields})
	return part
}

func functionResponse(message llm.LLMMessage, id string) json.RawMessage {
	var media []json.RawMessage
	var text []llm.MessageSegment
	var references []map[string]string
	var refs llm.MediaReferences
	for i, segment := range message.Segments {
		if segment.Type == llm.SegmentImage || segment.Type == llm.SegmentFile {
			if label := refs.Label(segment); label != "" {
				text = append(text, llm.MessageSegment{Type: llm.SegmentText, Text: label})
			}
			name := fmt.Sprintf("%d-%s", i+1, segment.Name)
			media = append(media, mediaPart(segment, name))
			references = append(references, map[string]string{"$ref": name})
		} else {
			text = append(text, segment)
		}
	}
	response := map[string]any{"output": llm.SegmentsContentText(text)}
	call := map[string]any{"name": message.Name, "response": response}
	if id != "" {
		call["id"] = id
	}
	if len(media) != 0 {
		call["parts"], response["attachments"] = media, references
	}
	part, _ := json.Marshal(map[string]any{"functionResponse": call})
	return part
}

func requestedCalls(functionCalls []json.RawMessage) ([]llm.ToolCallRequest, []string, error) {
	calls := make([]llm.ToolCallRequest, 0, len(functionCalls))
	wireIDs := make([]string, 0, len(functionCalls))
	for _, raw := range functionCalls {
		var call api.FunctionCall
		if err := json.Unmarshal(raw, &call); err != nil {
			return nil, nil, err
		}
		if call.Name == "" {
			return nil, nil, fmt.Errorf("Gemini functionCall has no name")
		}
		args := string(call.Args)
		if args == "" {
			args = "{}"
		}
		// Local IDs associate business result slots, not signed Gemini Parts.
		calls = append(calls, llm.ToolCallRequest{ID: storage.NewID(), Name: call.Name, Arguments: args})
		wireIDs = append(wireIDs, call.ID)
	}
	return calls, wireIDs, nil
}

func (s *transcript) load(message storage.Message, payload json.RawMessage) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(payload, &parts); err != nil {
		return err
	}
	var wireIDs []string
	if len(message.ToolCalls) != 0 {
		for _, raw := range parts {
			var part struct{ FunctionCall *struct{ ID string } }
			if err := json.Unmarshal(raw, &part); err != nil {
				return err
			}
			if part.FunctionCall != nil {
				wireIDs = append(wireIDs, part.FunctionCall.ID)
			}
		}
		if len(wireIDs) != len(message.ToolCalls) {
			return fmt.Errorf("Gemini original Parts do not match the saved tool batch")
		}
	}
	s.remember(message.ID, parts, message.ToolCalls, wireIDs)
	return nil
}

func (s *transcript) remember(messageID string, parts []json.RawMessage, calls []llm.ToolCallRequest, wireIDs []string) {
	s.history[messageID] = parts
	for i, call := range calls {
		s.wireIDs[call.ID] = wireIDs[i]
	}
}

func (s *transcript) attachment(messageID string) (*storage.MessageNativeContent, error) {
	parts, err := json.Marshal(s.parts)
	if err != nil {
		return nil, err
	}
	return &storage.MessageNativeContent{MessageID: messageID, Protocol: llm.APITypeGemini, Payload: parts}, nil
}

func (s *transcript) CommitDialogue(ctx context.Context, commit storage.DialogueCommit) error {
	if len(s.parts) != 0 && len(commit.Messages) != 0 {
		content, err := s.attachment(commit.Messages[0].ID)
		if err != nil {
			return err
		}
		commit.MessageContent = content
	}
	return s.replies.CommitDialogue(ctx, commit)
}

func (s *transcript) Begin(commit *storage.DialogueCommit) error {
	call := commit.ToolBatch.Call
	if !slices.Equal(s.calls, call.ToolCalls) {
		return fmt.Errorf("Gemini tool calls are read-only")
	}
	content, err := s.attachment(call.ID)
	commit.MessageContent = content
	return err
}

func (s *transcript) Committed(commit storage.DialogueCommit) {
	s.remember(commit.ToolBatch.Call.ID, s.parts, s.calls, s.callWireIDs)
}

func (s *transcript) Prepared(_ context.Context, index int, call llm.ToolCallRequest) error {
	if s.calls[index] != call {
		return fmt.Errorf("Gemini tool calls are read-only")
	}
	return nil
}

func (*transcript) Result(int, []llm.MessageSegment, *storage.ToolResultCommit) (*storage.NativeCommit, error) {
	return nil, nil
}

var _ share.ToolTranscriptCommitter = (*transcript)(nil)
