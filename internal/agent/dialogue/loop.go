package dialogue

import (
	"context"
	"elbot/internal/agent/share"
	"elbot/internal/delivery"
	"elbot/internal/llm"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
	"elbot/internal/request"
	runtimestatus "elbot/internal/runtime"
	"elbot/internal/storage"
	"elbot/internal/tool"
	"elbot/internal/turn"
	"fmt"
	"time"
)

func (r *Runner) RunLoop(s *LoopState, prepared share.PreparedTurn, protocol share.ProtocolTurn, loaded []storage.Message, persistence share.MessageCommitter, messages []llm.LLMMessage, tools []llm.ToolSchema, out share.Output) (operationresult.Result[share.LoopResult], error) {
	var result share.LoopResult
	fail := func(err error) (operationresult.Result[share.LoopResult], error) {
		return operationresult.Result[share.LoopResult]{}, err
	}
	var interruptedID string
	var native *storage.NativeCommit
	if protocol.CloseInterruptedCalls != nil {
		var err error
		interruptedID, native, err = protocol.CloseInterruptedCalls(s.RequestCtx)
		if err != nil {
			return fail(err)
		}
	}
	for i := range loaded {
		head := &loaded[i]
		matchesNative := native != nil && head.ID == interruptedID
		if head.ToolBatchStatus != "pending" && !matchesNative {
			continue
		}
		head.ToolBatchStatus = "interrupted"
		commit := storage.DialogueCommit{SessionID: s.Session.ID, ToolResult: &storage.ToolResultCommit{Call: head}}
		if matchesNative {
			commit.Native, native = native, nil
		}
		if err := r.Messages.Commit(s.RequestCtx, commit, "close_interrupted_tools"); err != nil {
			return fail(err)
		}
	}
	if native != nil {
		return fail(fmt.Errorf("interrupted tool batch header is missing"))
	}
	summarizing := false
	for {
		checked, err := s.RefreshSession(r.LoopDeps, prepared.CheckSelection, func() error {
			prompt, err := (PromptBuilder{System: r.System}).Build(s.RequestCtx, PromptBuildRequest{Session: s.Session, Scope: r.Scope(s.RequestCtx)})
			if err != nil {
				return err
			}
			messages = ReplaceSystemMessages(messages, prompt)
			if !summarizing {
				tools, err = r.LoopDeps.Tools.Schemas(s.RequestCtx, s.Session)
			}
			return err
		})
		if err != nil {
			return fail(err)
		}
		if checked.Status != operationresult.Success {
			return operationresult.Result[share.LoopResult]{Status: checked.Status, Message: checked.Message}, nil
		}
		result.Selection = s.Selection
		pending, stream := s.StartCall(r.LoopDeps, out)
		snapshot := s.LLMSnapshot(result.Usage)
		snapshot.Kind, snapshot.Label = request.KindTurn, "chat"
		if !summarizing {
			r.Status.Record(s.Ctx, snapshot)
		}
		called, err := r.Calls.Call(s.RequestCtx, s.Session, s.Selection, messages, tools, pending, persistence, stream, summarizing,
			func(ctx context.Context, input share.CallInput) (operationresult.Result[share.PreparedCall], error) {
				messages = input.Messages
				return protocol.PrepareCall(ctx, s.LoopInput, input)
			})
		if err != nil {
			return fail(err)
		}
		if called.Status != operationresult.Success {
			return operationresult.Result[share.LoopResult]{Status: called.Status, Message: called.Message}, nil
		}
		if err := s.RequestCtx.Err(); err != nil {
			return fail(err)
		}
		reply := called.Data
		if reply.Usage != nil {
			result.Usage = reply.Usage
		}
		if !summarizing {
			snapshot.Usage = result.Usage
			r.Status.Record(s.Ctx, snapshot)
		} else {
			if reply.Text == "" {
				reply.Text = "工具调用轮次已达到上限，当前流程已停止。"
				if reply.SourceText == "" {
					reply.SourceText = reply.Text
				}
			}
		}
		immediate, later := delivery.SplitByDeliveryTiming(reply.Outputs)
		if _, err := out.Send(s.Ctx, delivery.StreamEvent{Type: delivery.StreamSendExtras, Outputs: immediate}); err != nil {
			return fail(err)
		}
		if summarizing || len(reply.ToolCalls) == 0 {
			if err := s.RequestCtx.Err(); err != nil {
				return fail(err)
			}
			result.Outcome = share.Completed
			result.Commit = share.ReplyCommitInput{Persistence: protocol.ReplyCommitter, Session: s.Session, Text: reply.SourceText,
				RawText: reply.SourceText, PlatformText: reply.Text, ReasoningContent: reply.ReasoningContent, Stream: stream, Outputs: later}
			return operationresult.Result[share.LoopResult]{Status: operationresult.Success, Data: result}, nil
		}
		if err := s.SendToolOutput(out, stream, reply.Text, later); err != nil {
			return fail(err)
		}
		committer := &ToolTranscriptCommitter{Messages: r.Messages}
		if protocol.ToolCommitter != nil {
			committer.Native = protocol.ToolCommitter()
		}
		run, limit := s.RunTools(r.LoopDeps, out, reply.ToolCalls, reply.SourceText, reply.ReasoningContent, committer, func(max int) string {
			out.SendPreview(s.Ctx, fmt.Sprintf("max_rounds_per_turn=%d → 跳过后续工具，生成总结", max))
			return fmt.Sprintf("Skipped: max_rounds_per_turn=%d reached. Summarize progress; no more tools.", max)
		})
		if run.Err != nil {
			return fail(run.Err)
		}
		if run.Stopped {
			result.Outcome = share.Stopped
			return operationresult.Result[share.LoopResult]{Status: operationresult.Success, Data: result}, nil
		}
		messages = append(messages, committer.Committed()...)
		if limit {
			summarizing = true
			continue
		}
		if run.ConfirmationExtra != "" {
			if err := s.AppendUserText(r.LoopDeps, persistence, &messages, "补充："+run.ConfirmationExtra); err != nil {
				return fail(err)
			}
		}
		tools, err = r.LoopDeps.Tools.Schemas(s.RequestCtx, s.Session)
		if err != nil {
			return fail(err)
		}
	}
}

// LoopDeps is wired once for the common dialogue loop.
type LoopDeps struct {
	NewMessageID     func(context.Context) (string, error) // Allocate a history ID before a protocol attaches native material.
	SelectionForTurn func(context.Context, *storage.Session) modelmgr.Selection
	View             interface {
		Context(context.Context) context.Context
		RefreshSession(context.Context, *storage.Session) (context.Context, error)
		WithModel(context.Context, modelmgr.Selection) context.Context
		CheckSelection(*storage.Session, modelmgr.Selection) (operationresult.Result[struct{}], error)
	}
	Turns interface {
		StartToolPhase(string, string) bool
		DrainMergedInput(string, string) turn.Input
	}
	Tools interface {
		Schemas(context.Context, *storage.Session) ([]llm.ToolSchema, error)
		MaxRoundsPerTurn() int
		ExecuteWithCommitter(context.Context, *storage.Session, []llm.ToolCallRequest, string, string, string, share.Output, tool.ToolCommitter) tool.RunResult
	}
}

// LoopState tracks a single dialogue turn independently of its protocol.
type LoopState struct {
	share.LoopInput
	Ctx, RequestCtx    context.Context // Turn/output context and separately cancellable request context.
	foregroundPrepared bool            // Apply the new selection and request materials once, not once per tool round.
	rounds             int             // Executed tool batches; skipped calls do not count.
}

func NewLoopState(ctx, requestCtx context.Context, in share.LoopInput) LoopState {
	return LoopState{LoopInput: in, Ctx: ctx, RequestCtx: requestCtx, foregroundPrepared: in.Session.Mode != storage.SessionModeBackground}
}

func (s *LoopState) RefreshSession(d LoopDeps, check func(modelmgr.Selection) operationresult.Result[struct{}], refresh func() error) (operationresult.Result[struct{}], error) {
	var err error
	s.RequestCtx, err = d.View.RefreshSession(s.RequestCtx, s.Session)
	if err != nil {
		return operationresult.Result[struct{}]{}, err
	}
	s.Ctx = d.View.Context(s.Ctx)
	if !s.foregroundPrepared && s.Session.Mode != storage.SessionModeBackground {
		s.Selection = d.SelectionForTurn(s.RequestCtx, s.Session)
		if checked := check(s.Selection); checked.Status != operationresult.Success {
			return checked, nil
		}
		s.RequestCtx = d.View.WithModel(s.RequestCtx, s.Selection)
		s.Ctx = d.View.WithModel(s.Ctx, s.Selection)
		if err := refresh(); err != nil {
			return operationresult.Result[struct{}]{}, err
		}
		s.foregroundPrepared = true
	}
	return d.View.CheckSelection(s.Session, s.Selection)
}

func (s *LoopState) StartCall(d LoopDeps, out share.Output) (*share.PendingInput, delivery.MessageStream) {
	return share.DrainPending(d.Turns, s.Session.ID, turn.AttemptFromContext(s.Ctx)), out.StartStream(s.RequestCtx)
}

func (s *LoopState) LLMSnapshot(usage *llm.Usage) runtimestatus.Snapshot {
	return runtimestatus.Snapshot{
		SessionID: s.Session.ID, Phase: runtimestatus.PhaseLLM, Provider: s.Selection.Provider, Model: s.Selection.Model,
		Mode: s.Session.Mode, RequestID: s.RequestID, TurnStartedAt: s.StartedAt, StageStartedAt: time.Now(), Usage: usage,
	}
}

// SendToolOutput finishes the intermediate text, then sends deferred extras.
func (s *LoopState) SendToolOutput(out share.Output, stream delivery.MessageStream, text string, extras []delivery.Output) error {
	if _, err := stream.Send(s.RequestCtx, delivery.StreamEvent{Type: delivery.StreamSend, Text: text}); err != nil {
		return err
	}
	_, err := out.Send(s.Ctx, delivery.StreamEvent{Type: delivery.StreamSendExtras, Outputs: extras})
	return err
}

// RunTools enters the tool phase before running the first batch.
// The committer saves business results and any native checkpoint atomically.
func (s *LoopState) RunTools(d LoopDeps, out share.Output, calls []llm.ToolCallRequest, text, reasoning string, committer tool.ToolCommitter, skippedText func(int) string) (tool.RunResult, bool) {
	maxRounds := d.Tools.MaxRoundsPerTurn()
	if s.rounds == 0 && !d.Turns.StartToolPhase(s.Session.ID, turn.AttemptFromContext(s.Ctx)) {
		return tool.RunResult{Stopped: true}, false
	}
	if s.rounds >= maxRounds {
		skipText := skippedText(maxRounds)
		head := share.ToolCallStorageMessage(s.Session.ID, text, text, calls, reasoning)
		if err := committer.Begin(s.RequestCtx, &head); err != nil {
			return tool.RunResult{Err: err}, true
		}
		for i, call := range calls {
			message := llm.LLMMessage{Role: llm.RoleTool, Name: call.Name, ToolCallID: call.ID, Segments: llm.TextSegments(skipText)}
			row := share.ToolResultStorageMessage(s.Session.ID, message)
			if err := committer.Result(s.RequestCtx, i, call, message, &storage.ToolResultCommit{Result: &row}); err != nil {
				return tool.RunResult{Err: err}, true
			}
		}
		return tool.RunResult{Err: committer.Flush(s.RequestCtx)}, true
	}
	s.rounds++
	r := d.Tools.ExecuteWithCommitter(s.RequestCtx, s.Session, calls, text, text, reasoning, out, committer)
	if r.Stopped && r.Err == nil {
		r.Err = s.RequestCtx.Err()
	}
	return r, false
}

func (s *LoopState) AppendUserText(d LoopDeps, persistence share.MessageCommitter, messages *[]llm.LLMMessage, text string) error {
	row := &storage.Message{SessionID: s.Session.ID, Role: llm.RoleUser, Content: text}
	if err := storage.PrepareMessageID(s.RequestCtx, d.NewMessageID, row); err != nil {
		return err
	}
	if err := persistence.CommitDialogue(s.RequestCtx, storage.DialogueCommit{SessionID: s.Session.ID, Messages: []*storage.Message{row}}); err != nil {
		return err
	}
	projected, err := share.MessageFromStorage(*row)
	if err != nil {
		return err
	}
	*messages = append(*messages, projected)
	return nil
}

func ReplaceSystemMessages(messages, prompt []llm.LLMMessage) []llm.LLMMessage {
	updated := make([]llm.LLMMessage, 0, len(messages)+len(prompt))
	for _, m := range prompt {
		if m.Role == llm.RoleSystem {
			updated = append(updated, m)
		}
	}
	for _, m := range messages {
		if m.Role != llm.RoleSystem {
			updated = append(updated, m)
		}
	}
	return updated
}
