package chat

import (
	"context"
	agentshare "elbot/internal/agent/share"
	"elbot/internal/media"
	"elbot/internal/operationresult"
	"errors"
	"strings"

	"elbot/internal/delivery"
	"elbot/internal/events"
	"elbot/internal/llm"
	"elbot/internal/llm/chatcompletions"
)

// Caller owns Chat request construction and stream consumption.
type Caller struct {
	Preparer interface {
		PrepareMaterials(context.Context, []llm.LLMMessage) (operationresult.Result[[]llm.LLMMessage], media.UsageID, error)
		FinishMaterials(context.Context, media.UsageID)
	}
}

func (c *Caller) callOnce(ctx context.Context, client chatcompletions.Streamer, req chatcompletions.Request, observation agentshare.CallObservation, emit func(delivery.StreamEvent) error, toolsEnabled bool) (result agentshare.CallOutput, callErr error) {
	completed := observation.Event()
	var assistant, reasoning strings.Builder
	var usage *llm.Usage
	var toolCalls []llm.ToolCallRequest
	defer func() {
		text := assistant.String()
		result = agentshare.CallOutput{Text: text, SourceText: text, ReasoningContent: reasoning.String(), Usage: usage, ToolCalls: toolCalls}
		completed.Text, completed.SourceText, completed.Usage = text, text, usage
		completed.ToolCalls, completed.ToolCallCount = toolCalls, len(toolCalls)
		completed.OutputReady = text != "" || len(toolCalls) > 0
	}()
	fail := func(err error) (agentshare.CallOutput, error) {
		completed.Err = err
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			observation.LogRecord().ResultStatus = events.ResultCanceled
		} else {
			completed.ProviderError = true
			observation.LogRecord().ResultStatus = events.ResultFailed
		}
		return agentshare.CallOutput{}, err
	}
	observation.LogRecord().EventName = "llm_usage"
	observation.LogRecord().ResultStatus = events.ResultCanceled
	callCtx, cancel := context.WithCancel(ctx)
	ch, err := client.Stream(callCtx, req)
	defer func() {
		cancel()
		if ch != nil {
			for range ch {
			}
		}
	}()
	if err != nil {
		return fail(err)
	}
	for chunk := range ch {
		if chunk.Error != nil {
			return fail(chunk.Error)
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if chunk.DeltaReasoningContent != "" {
			reasoning.WriteString(chunk.DeltaReasoningContent)
			_ = emit(delivery.StreamEvent{Type: delivery.StreamReasoningDelta, Text: chunk.DeltaReasoningContent})
		}
		if toolsEnabled {
			for _, delta := range chunk.ToolCallDeltas {
				toolCalls = append(toolCalls, llm.ToolCallRequest{ID: delta.ID, Name: delta.Name, Arguments: delta.Args})
			}
		}
		delta := chunk.DeltaContent
		assistant.WriteString(delta)
		if delta != "" {
			if err := emit(delivery.StreamEvent{Type: delivery.StreamTextDelta, Text: delta}); err != nil {
				return agentshare.CallOutput{}, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	observation.LogRecord().ResultStatus = events.ResultSucceeded
	return agentshare.CallOutput{}, nil
}
