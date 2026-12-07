package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"elbot/internal/agent/share"
	"elbot/internal/delivery"
	"elbot/internal/events"
	"elbot/internal/llm"
	api "elbot/internal/llm/gemini"
	"elbot/internal/media"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
)

type materialPreparer interface {
	PrepareMaterials(context.Context, []llm.LLMMessage) (operationresult.Result[[]llm.LLMMessage], media.UsageID, error)
	FinishMaterials(context.Context, media.UsageID)
}

type nativeContentReader interface {
	LoadMessageNativeContent(context.Context, llm.APIType, []string) (map[string]json.RawMessage, error)
}

type Loop struct {
	preparer   materialPreparer
	repository nativeContentReader
	replies    share.MessageCommitter
}

func NewLoop(preparer materialPreparer, repository nativeContentReader, replies share.MessageCommitter) *Loop {
	return &Loop{preparer, repository, replies}
}

func (*Loop) CheckSelection(selection modelmgr.Selection) operationresult.Result[struct{}] {
	if _, ok := selection.Client.(*api.Client); !ok {
		return operationresult.Result[struct{}]{Status: operationresult.Incompatible, Message: fmt.Sprintf("provider %q does not provide Gemini GenerateContent", selection.Provider)}
	}
	return operationresult.Result[struct{}]{Status: operationresult.Success}
}

func (l *Loop) PrepareTurn(ctx context.Context, materials share.TurnMaterials) (operationresult.Result[share.ProtocolTurn], error) {
	var ids []string
	for _, message := range materials.Loaded.Messages {
		if message.Role == llm.RoleAssistant {
			ids = append(ids, message.ID)
		}
	}
	saved, err := l.repository.LoadMessageNativeContent(ctx, llm.APITypeGemini, ids)
	if err != nil {
		return operationresult.Result[share.ProtocolTurn]{}, err
	}
	state := &transcript{history: make(map[string][]json.RawMessage), wireIDs: make(map[string]string), replies: l.replies}
	for _, message := range materials.Loaded.Messages {
		if payload := saved[message.ID]; payload != nil {
			if err := state.load(message, payload); err != nil {
				return operationresult.Result[share.ProtocolTurn]{}, fmt.Errorf("Gemini message %s: %w", message.ID, err)
			}
		}
	}
	turn := share.ProtocolTurn{ReadOnlyCalls: true, ReplyCommitter: state,
		ToolCommitter: func() share.ToolTranscriptCommitter { return state },
		PrepareCall: func(ctx context.Context, in share.LoopInput, input share.CallInput) (operationresult.Result[share.PreparedCall], error) {
			client := in.Selection.Client.(*api.Client)
			messages, usage, err := l.preparer.PrepareMaterials(ctx, input.RequestMessages)
			prepared := operationresult.Result[share.PreparedCall]{Status: messages.Status, Message: messages.Message}
			prepared.Data.Release = func(ctx context.Context) { l.preparer.FinishMaterials(ctx, usage) }
			if err != nil || messages.Status != operationresult.Success {
				return prepared, err
			}
			tools := input.Tools
			if input.ToolChoice == "none" {
				tools = nil
			}
			body, err := state.request(messages.Data, tools)
			if err != nil {
				return prepared, err
			}
			model := in.Selection.Model
			payload, err := client.Prepare(model, body)
			if err != nil {
				return prepared, err
			}
			prepared.Data.Attempt = func(ctx context.Context, emit func(delivery.StreamEvent) error, observation share.CallObservation) (operationresult.Result[share.CallOutput], error) {
				return state.attempt(ctx, client, model, payload, len(tools) > 0, emit, observation)
			}
			return prepared, nil
		},
	}
	return operationresult.Result[share.ProtocolTurn]{Status: operationresult.Success, Data: turn}, nil
}

func (s *transcript) attempt(ctx context.Context, client *api.Client, model string, payload []byte, tools bool, emit func(delivery.StreamEvent) error, observation share.CallObservation) (operationresult.Result[share.CallOutput], error) {
	var output share.CallOutput
	var text, reasoning strings.Builder
	var parts, functionCalls []json.RawMessage
	var emitErr error
	var finish string
	observation.LogRecord().EventName = "llm_usage"
	err := client.Stream(ctx, model, payload, func(chunk api.Response) error {
		if usage := chunk.Usage(); usage != nil {
			output.Usage = usage
		}
		if reason := chunk.FinishReason(); reason != "" {
			finish = reason
			if tools || finish != api.FinishUnexpectedToolCall {
				if err := chunk.CheckFinish(); err != nil {
					return err
				}
			}
		}
		for _, raw := range chunk.Parts() {
			var part api.Part
			if err := json.Unmarshal(raw, &part); err != nil {
				return llm.MapStreamError(err)
			}
			parts = append(parts, raw)
			if len(part.FunctionCall) != 0 {
				functionCalls = append(functionCalls, part.FunctionCall)
			}
			if part.Text == "" {
				continue
			}
			if part.Thought {
				reasoning.WriteString(part.Text)
				_ = emit(delivery.StreamEvent{Type: delivery.StreamReasoningDelta, Text: part.Text})
			} else {
				text.WriteString(part.Text)
				emitErr = emit(delivery.StreamEvent{Type: delivery.StreamTextDelta, Text: part.Text})
				if emitErr != nil {
					return emitErr
				}
			}
		}
		return nil
	})
	output.Text, output.SourceText, output.ReasoningContent = text.String(), text.String(), reasoning.String()
	var wireIDs []string
	if err == nil && len(functionCalls) != 0 && tools && finish == "STOP" {
		output.ToolCalls, wireIDs, err = requestedCalls(functionCalls)
		if err != nil {
			err = llm.MapStreamError(err)
		}
	}
	completed := observation.Event()
	completed.Text, completed.SourceText, completed.Usage = output.Text, output.SourceText, output.Usage
	completed.ToolCalls, completed.ToolCallCount = output.ToolCalls, len(output.ToolCalls)
	completed.OutputReady = output.Text != "" || len(output.ToolCalls) != 0
	if err != nil {
		completed.Err, completed.ProviderError = err, emitErr == nil && ctx.Err() == nil
		observation.LogRecord().ResultStatus = events.LogStatus(err)
		return operationresult.Result[share.CallOutput]{}, err
	}
	if finish == api.FinishUnexpectedToolCall || len(functionCalls) != 0 && len(output.ToolCalls) == 0 {
		// Never replay a disabled or truncated function call.
		parts = nil
	}
	s.parts, s.calls, s.callWireIDs = parts, output.ToolCalls, wireIDs
	observation.LogRecord().ResultStatus = events.ResultSucceeded
	return operationresult.Result[share.CallOutput]{Status: operationresult.Success, Data: output}, nil
}
