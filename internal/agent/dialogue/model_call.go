package dialogue

import (
	"context"
	agentshare "elbot/internal/agent/share"
	"elbot/internal/contextinfo"
	"elbot/internal/delivery"
	"elbot/internal/operationresult"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"time"

	"elbot/internal/elyph"
	"elbot/internal/events"
	"elbot/internal/llm"
	"elbot/internal/logging"
	"elbot/internal/modelmgr"
	"elbot/internal/storage"
)

type CallProcessor struct {
	// Status owns the latest raw provider usage, independently of response Hooks.
	Status interface {
		RecordUsage(context.Context, string, *llm.Usage)
	}
	Preparer *Preparer
	Hooks    interface {
		LLMRequestPrepared(context.Context, agentshare.Session, agentshare.LLMInput) (agentshare.LLMInputResult, error)
		LLMResponseReceived(context.Context, agentshare.Session, agentshare.LLMResponse) (agentshare.LLMResponseResult, error)
		ErrorOccurred(context.Context, agentshare.Session, agentshare.LLMResponse, error)
	}
	Tools *ToolExecutor
}
type CallObservation struct {
	processor *CallProcessor
	sessionID string
	startedAt time.Time
	published bool
	event     agentshare.ModelCallCompletedEvent
	// Protocol branches supply the call outcome. Publish records usage facts,
	// without reporting the error that is returned to the task entrypoint.
	logRecord events.LogRecord
}

// Call owns the shared preparation, retry and completion boundaries. Protocol
// callbacks retain their private request state and finish each attempt before returning.
func (c *CallProcessor) Call(
	ctx context.Context, session *storage.Session, selection modelmgr.Selection,
	messages []llm.LLMMessage, tools []llm.ToolSchema,
	pending *agentshare.PendingInput, persistence agentshare.MessageCommitter,
	stream delivery.MessageStream, summarizing bool,
	prepare func(context.Context, agentshare.CallInput) (operationresult.Result[agentshare.PreparedCall], error),
) (operationresult.Result[agentshare.CallOutput], error) {
	startedAt := time.Now()
	observation := c.Begin(session.ID, selection)
	input, err := c.PrepareCall(ctx, session, selection, messages, tools, pending, persistence, summarizing)
	if err != nil {
		observation.Publish(ctx, err)
		return operationresult.Result[agentshare.CallOutput]{}, err
	}
	prepared, err := prepare(ctx, input)
	if prepared.Data.Release != nil {
		defer prepared.Data.Release(ctx)
	}
	if err != nil {
		observation.Publish(ctx, err)
		return operationresult.Result[agentshare.CallOutput]{}, err
	}
	if prepared.Status != operationresult.Success {
		observation.LogRecord().ResultStatus = events.ResultRejected
		observation.Publish(ctx, nil)
		return operationresult.Result[agentshare.CallOutput]{Status: prepared.Status, Message: prepared.Message}, nil
	}
	retrying := false
	result, err := llm.Retry(ctx, selection.Client, func(ctx context.Context, selection modelmgr.Selection) (result operationresult.Result[agentshare.CallOutput], err error) {
		observation = c.Begin(session.ID, selection)
		if retrying {
			if _, err := stream.Send(ctx, delivery.StreamEvent{Type: delivery.StreamReset}); err != nil {
				return result, err
			}
		}
		retrying = true
		defer func() { observation.Publish(ctx, err) }()
		emit := func(event delivery.StreamEvent) error {
			_, err := stream.Send(ctx, event)
			switch event.Type {
			case delivery.StreamReasoningDelta, delivery.StreamReasoningDone:
				return nil // Reasoning preview is best-effort.
			default:
				if err != nil {
					observation.Event().Err = err
					observation.LogRecord().ResultStatus = events.LogStatus(err)
				}
				return err
			}
		}
		result, err = prepared.Data.Attempt(ctx, emit, observation)
		if err != nil || result.Status != operationresult.Success {
			return result, err
		}
		return result, emit(delivery.StreamEvent{Type: delivery.StreamFinish})
	}, selection)
	if err != nil {
		completed := observation.Event()
		if completed.ProviderError && !(ctx.Err() != nil && errors.Is(err, ctx.Err())) {
			// Provider faults retain their source-owned observation; failed Result.Data is not consumed.
			c.NotifyError(ctx, session.ID, agentshare.LLMResponse{Provider: selection.Provider, Model: selection.Model, Text: completed.Text, SourceText: completed.SourceText, ToolCalls: completed.ToolCalls, Usage: completed.Usage, ElapsedMS: completed.ElapsedMS}, err)
		}
		return operationresult.Result[agentshare.CallOutput]{}, err
	}
	if result.Status != operationresult.Success || summarizing {
		return result, nil
	}
	data := result.Data
	final, err := c.CompleteCall(ctx, session, selection, data.SourceText, data.ReasoningContent, data.Usage, data.ToolCalls, time.Since(startedAt).Milliseconds())
	if err != nil {
		return operationresult.Result[agentshare.CallOutput]{}, err
	}
	final.SourceText = data.SourceText
	return operationresult.Result[agentshare.CallOutput]{Status: operationresult.Success, Data: final}, nil
}

func (c *CallProcessor) Begin(sessionID string, selected modelmgr.Selection) agentshare.CallObservation {
	return &CallObservation{
		processor: c,
		sessionID: sessionID,
		startedAt: time.Now(),
		event:     agentshare.ModelCallCompletedEvent{Provider: selected.Provider, Model: selected.Model, ElapsedMS: -1},
		logRecord: events.LogRecord{
			Category:     events.LogCategoryAudit,
			Level:        slog.LevelInfo,
			Module:       "agent",
			Type:         events.ContentJSON,
			ResultStatus: events.ResultSkipped,
		},
	}
}
func (o *CallObservation) Publish(ctx context.Context, err error) {
	if o.published {
		return
	}
	o.published = true
	o.event.Execution, _ = contextinfo.ExecutionFromContext(ctx)
	o.event.Execution.SessionID = o.sessionID
	if o.event.ElapsedMS < 0 {
		o.event.ElapsedMS = time.Since(o.startedAt).Milliseconds()
	}
	o.event.Usage = agentshare.CloneUsage(o.event.Usage)
	if o.processor.Status != nil {
		o.processor.Status.RecordUsage(ctx, o.sessionID, o.event.Usage)
	}
	if o.event.Err == nil {
		o.event.Err = err
	}
	content := map[string]any{
		"provider":          o.event.Provider,
		"model":             o.event.Model,
		"elapsed_ms":        o.event.ElapsedMS,
		"prompt_tokens":     nil,
		"completion_tokens": nil,
		"total_tokens":      nil,
		"cache_hit_tokens":  nil,
		"cache_hit_percent": o.event.Usage.CacheHitPercent(),
	}
	if usage := o.event.Usage; usage != nil {
		content["prompt_tokens"], content["completion_tokens"], content["total_tokens"], content["cache_hit_tokens"] = usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens, usage.CacheHitTokens
	}
	data, _ := json.Marshal(content)
	o.logRecord.Content = string(data)
	o.logRecord.Level = slog.LevelInfo
	o.logRecord.Identity = events.LogIdentityFromContext(ctx)
	o.logRecord.Identity.SessionID = o.sessionID
	if o.logRecord.EventName != "" {
		events.Log(context.WithoutCancel(ctx), o.logRecord)
	}
	if o.event.OutputReady {
		record := o.logRecord
		record.Category, record.Type, record.EventName = events.LogCategoryLog, events.ContentJSON, "assistant_message"
		content := map[string]any{
			"provider": o.event.Provider, "model": o.event.Model, "elapsed_ms": o.event.ElapsedMS,
			"text": logging.TruncateContent(o.event.Text, 512), "tool_call_count": o.event.ToolCallCount,
		}
		if o.event.Text != o.event.SourceText {
			content["raw_text"] = logging.TruncateContent(o.event.SourceText, 512)
		}
		data, _ := json.Marshal(content)
		record.Content = string(data)
		events.Log(context.WithoutCancel(ctx), record)
	}
}
func (c *CallProcessor) NotifyError(ctx context.Context, sessionID string, response agentshare.LLMResponse, err error) {
	c.Hooks.ErrorOccurred(ctx, agentshare.Session{ID: sessionID}, response, err)
}

// PrepareCall applies common hooks and authorization to canonical business
// material. PrepareMaterials expands only the material selected for this call.
func (c *CallProcessor) PrepareCall(ctx context.Context, session *storage.Session, selection modelmgr.Selection, messages []llm.LLMMessage, tools []llm.ToolSchema, pending *agentshare.PendingInput, persistence agentshare.MessageCommitter, summarizing bool) (agentshare.CallInput, error) {
	sessionID := session.ID
	baseMessages := llm.CloneMessages(messages)
	var segments []llm.MessageSegment
	commit := storage.DialogueCommit{SessionID: sessionID}
	if pending != nil {
		commit.Messages = pending.Reports
		if pending.Message != nil {
			commit.Messages = append(commit.Messages, pending.Message)
		}
		for _, m := range commit.Messages {
			if err := storage.PrepareMessageID(ctx, c.Preparer.NewMessageID, m); err != nil {
				return agentshare.CallInput{}, err
			}
		}
		for _, m := range pending.Reports {
			projected, err := agentshare.MessageFromStorage(*m)
			if err != nil {
				return agentshare.CallInput{}, err
			}
			baseMessages = append(baseMessages, projected)
		}
		if pending.Message != nil {
			segments = pending.Segments
			baseMessages = append(baseMessages, llm.LLMMessage{Role: llm.RoleUser, Segments: segments})
		}
	}
	input := agentshare.CallInput{Messages: baseMessages, RequestMessages: llm.CloneMessages(baseMessages)}
	if notice, ok := agentshare.ForegroundNotice(session); ok {
		input.RequestMessages = append(input.RequestMessages, notice)
	}
	if summarizing {
		input.ToolChoice = "none"
		input.RequestMessages[0].Segments = append(input.RequestMessages[0].Segments, llm.TextSegments("\n\n已达到工具调用轮数上限，请根据已有结果总结当前进度，不再调用工具。")...)
	} else {
		result, err := c.prepareRequestHook(ctx, session, selection, pending, input.RequestMessages, tools)
		if err != nil {
			return agentshare.CallInput{}, err
		}
		segments, input.Tools = result.Segments, result.Tools
	}
	if pending != nil && pending.Message != nil {
		archived, err := c.Preparer.ArchiveMaterials(ctx, []llm.LLMMessage{{Segments: segments}})
		if err != nil {
			return agentshare.CallInput{}, err
		}
		segments := archived[0].Segments
		state, err := c.Tools.Manager.DecodeState(session.Metadata)
		if err != nil {
			return agentshare.CallInput{}, err
		}
		ruleCard := elyph.RuleCardIfNeeded(pending.NeedsElyphRules, state.ElyphRulesShown)
		if ruleCard != "" {
			segments = append(llm.TextSegments(ruleCard+"\n\n"), segments...)
		}
		userIndex := len(input.Messages) - 1
		input.Messages[userIndex].Segments = segments
		input.RequestMessages[userIndex].Segments = segments
		pending.Message.Content = agentshare.MessageContent(segments)
		pending.Message.Segments = agentshare.StoredMessageSegments(segments)
		commit.ElyphRulesShown = ruleCard != ""
	}
	if pending != nil {
		if err := commitInput(ctx, session, commit, persistence); err != nil {
			return agentshare.CallInput{}, err
		}
	}
	return input, nil
}

func (c *CallProcessor) prepareRequestHook(ctx context.Context, session *storage.Session, selection modelmgr.Selection, pending *agentshare.PendingInput, messages []llm.LLMMessage, tools []llm.ToolSchema) (agentshare.LLMInputResult, error) {
	enabled := session.Mode == storage.SessionModeWork || session.Mode == storage.SessionModeBackground
	if !enabled {
		tools = nil
	}
	// Fix the background allowlist before invoking the request hook.
	var allowed map[string]bool
	if session.Mode == storage.SessionModeBackground {
		discovered, err := c.Tools.Manager.DiscoveredToolsForSession(ctx, session.ID, true)
		if err != nil {
			return agentshare.LLMInputResult{}, err
		}
		allowed = make(map[string]bool, len(discovered))
		for _, item := range discovered {
			if item.Schema.Name != "" {
				allowed[item.Schema.Name] = true
			}
		}
	}
	var message agentshare.Message
	if pending != nil && pending.Message != nil {
		message = agentshare.Message{ID: pending.Message.ID, Role: string(llm.RoleUser), PlatformText: pending.PlatformText, Segments: slices.Clone(pending.Segments)}
	}
	result, err := c.Hooks.LLMRequestPrepared(ctx, agentshare.Session{ID: session.ID}, agentshare.LLMInput{Message: message, Provider: selection.Provider, Model: selection.Model, Messages: llm.CloneMessages(messages), Tools: tools})
	if err != nil || !enabled {
		result.Tools = nil
		return result, err
	}
	result.Tools, err = c.Tools.Manager.FilterSchemas(ctx, result.Tools)
	if err != nil {
		return result, fmt.Errorf("filter tool schemas: %w", err)
	}
	if allowed != nil {
		result.Tools = slices.DeleteFunc(result.Tools, func(schema llm.ToolSchema) bool { return !allowed[schema.Name] })
	}
	return result, nil
}

func (c *CallProcessor) CompleteCall(ctx context.Context, session *storage.Session, selection modelmgr.Selection, content, reasoningContent string, usage *llm.Usage, toolCalls []llm.ToolCallRequest, elapsedMs int64) (agentshare.CallOutput, error) {
	sessionID := session.ID
	toolsEnabled := session.Mode == storage.SessionModeWork || session.Mode == storage.SessionModeBackground
	result, err := c.Hooks.LLMResponseReceived(ctx, agentshare.Session{ID: sessionID}, agentshare.LLMResponse{
		Provider:   selection.Provider,
		Model:      selection.Model,
		Usage:      usage,
		SourceText: content,
		Text:       content,
		ToolCalls:  append([]llm.ToolCallRequest(nil), toolCalls...),
		ElapsedMS:  elapsedMs,
	})
	if err != nil {
		return agentshare.CallOutput{}, fmt.Errorf("llm response hook: %w", err)
	}
	usage = result.Usage
	toolCalls = result.ToolCalls
	if !toolsEnabled {
		toolCalls = nil
	}
	return agentshare.CallOutput{Text: result.Text, SourceText: result.SourceText, ReasoningContent: reasoningContent, Usage: usage, ToolCalls: toolCalls, Outputs: result.Outputs}, nil
}

func (o *CallObservation) Event() *agentshare.ModelCallCompletedEvent { return &o.event }
func (o *CallObservation) LogRecord() *events.LogRecord               { return &o.logRecord }
