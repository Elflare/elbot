package gemini

import (
	"encoding/json"
	"fmt"

	"elbot/internal/llm"
)

// Content preserves the original ordered Parts when replaying model output.
type Content struct {
	Role  string            `json:"role,omitempty"`
	Parts []json.RawMessage `json:"parts"`
}

type Part struct {
	Text         string
	Thought      bool
	FunctionCall json.RawMessage
}

type FunctionCall struct {
	ID   string
	Name string
	Args json.RawMessage
}

func TextPart(text string) json.RawMessage {
	part, _ := json.Marshal(map[string]string{"text": text})
	return part
}

const FinishUnexpectedToolCall = "UNEXPECTED_TOOL_CALL"

type Response struct {
	Candidates []struct {
		Content       Content
		FinishReason  string
		FinishMessage string
	}
	PromptFeedback struct{ BlockReason string }
	UsageMetadata  *struct {
		PromptTokenCount        *int64
		CandidatesTokenCount    *int64
		TotalTokenCount         *int64
		CachedContentTokenCount *int64
	}
	Error *providerError
}

func (r Response) Parts() []json.RawMessage {
	if len(r.Candidates) == 0 {
		return nil
	}
	return r.Candidates[0].Content.Parts
}

func (r Response) FinishReason() string {
	if len(r.Candidates) == 0 {
		return ""
	}
	return r.Candidates[0].FinishReason
}

func (r Response) check() error {
	if r.Error != nil {
		return r.Error.callError(r.Error.Code)
	}
	if reason := r.PromptFeedback.BlockReason; reason != "" && reason != "BLOCK_REASON_UNSPECIFIED" {
		return llm.MapProviderError(400, "", "", "", fmt.Errorf("Gemini blocked the prompt: %s", reason))
	}
	return nil
}

// CheckFinish validates a terminal status independently of request-specific handling.
func (r Response) CheckFinish() error {
	switch reason := r.FinishReason(); reason {
	case "", "STOP", "MAX_TOKENS":
		return nil
	default:
		return llm.MapProviderError(400, "", "", "", fmt.Errorf("Gemini finishReason %s: %s", reason, r.Candidates[0].FinishMessage))
	}
}

func (r Response) Usage() *llm.Usage {
	u := r.UsageMetadata
	if u == nil {
		return nil
	}
	valid := func(value *int64) *int64 {
		if value != nil && *value < 0 {
			return nil
		}
		return value
	}
	return &llm.Usage{PromptTokens: valid(u.PromptTokenCount), CompletionTokens: valid(u.CandidatesTokenCount), TotalTokens: valid(u.TotalTokenCount), CacheHitTokens: valid(u.CachedContentTokenCount)}
}

type providerError struct {
	Code            int
	Message, Status string
}

func (e *providerError) callError(status int) error {
	return llm.MapProviderError(status, "", "", "", fmt.Errorf("Gemini %s (%d): %s", e.Status, status, e.Message))
}
