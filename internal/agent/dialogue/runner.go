package dialogue

import (
	"context"
	agentshare "elbot/internal/agent/share"
	"elbot/internal/contextinfo"
	"elbot/internal/contextmgr"
	"elbot/internal/llm"
	"elbot/internal/media"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
	"elbot/internal/request"
	"elbot/internal/residentmemory"
	runtimestatus "elbot/internal/runtime"
	"elbot/internal/session"
	"elbot/internal/storage"
	"elbot/internal/tool"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"elbot/internal/delivery"
	"elbot/internal/turn"
)

type attemptOutput struct {
	agentshare.Output
	mu     sync.Mutex
	stream *attemptMessageStream
}

type attemptMessageStream struct {
	delivery.MessageStream
	mu        sync.Mutex
	committed bool
}

func (s *attemptMessageStream) Send(ctx context.Context, event delivery.StreamEvent) (delivery.Receipt, error) {
	receipt, err := s.MessageStream.Send(ctx, event)
	if err == nil {
		s.mu.Lock()
		switch event.Type {
		case delivery.StreamSend:
			s.committed = true
		case delivery.StreamReset:
			s.committed = false
		}
		s.mu.Unlock()
	}
	return receipt, err
}

func (o *attemptOutput) StartStream(ctx context.Context) delivery.MessageStream {
	stream := &attemptMessageStream{MessageStream: o.Output.StartStream(ctx)}
	o.mu.Lock()
	o.stream = stream
	o.mu.Unlock()
	return stream
}

func (o *attemptOutput) reset(ctx context.Context) error {
	o.mu.Lock()
	stream := o.stream
	o.mu.Unlock()
	if stream == nil {
		return nil
	}
	stream.mu.Lock()
	committed := stream.committed
	stream.mu.Unlock()
	if committed {
		return nil
	}
	_, err := stream.Send(context.WithoutCancel(ctx), delivery.StreamEvent{Type: delivery.StreamReset})
	return err
}

type Runner struct {
	Status interface {
		Record(context.Context, runtimestatus.Snapshot)
	}
	Calls    *CallProcessor
	System   SystemPromptManager
	Routes   protocolResolver
	Preparer *Preparer
	Messages *MessageStore
	Replies  *ReplyCommitter
	Turns    interface {
		Snapshot(string) turn.Snapshot
	}
	View     ExecutionView
	LoopDeps LoopDeps
	Scope    func(context.Context) session.Scope
}
type PreparedTurn struct {
	route    agentshare.Protocol
	input    agentshare.TurnInput
	preparer *Preparer
}

// CheckSelection validates route availability before compaction or input writes.
func (r *Runner) CheckSelection(selection modelmgr.Selection) (operationresult.Result[struct{}], error) {
	if selection.Client == nil {
		return operationresult.Result[struct{}]{Status: operationresult.NotFound, Message: fmt.Sprintf("model provider %q not found", selection.Provider)}, nil
	}
	loop, err := r.Routes.ProtocolFor(selection.Origin.APIType)
	if err != nil {
		return operationresult.Result[struct{}]{}, fmt.Errorf("provider %q 主对话尚未接入或接线无效：%w", selection.Provider, err)
	}
	return loop.CheckSelection(selection), nil
}

func (r *Runner) PrepareTurn(ctx context.Context, in agentshare.TurnInput) (agentshare.PreparedTurn, error) {
	route, err := r.Routes.ProtocolFor(in.Selection.Origin.APIType)
	if err != nil {
		return nil, err
	}
	return &PreparedTurn{route: route, input: in, preparer: r.Preparer}, nil
}

func (r *Runner) RunTurn(ctx, requestCtx context.Context, in agentshare.TurnInput, out agentshare.Output) (requestContext context.Context, operation operationresult.Result[agentshare.TurnResult], runErr error) {
	var result agentshare.TurnResult
	streamOutput := &attemptOutput{Output: out}
	out = streamOutput
	result.StartedAt = time.Now()
	result.Selection = in.Selection
	defer func() {
		if result.Outcome != agentshare.Completed {
			current := r.Turns.Snapshot(in.Session.ID)
			execution := current.Execution
			if execution != nil && execution == turn.ExecutionFromContext(ctx) && current.Attempt == turn.AttemptFromContext(ctx) && current.Phase == turn.PhaseAwaitAppendConfirm {
				if err := streamOutput.reset(ctx); err != nil {
					slog.WarnContext(context.WithoutCancel(ctx), "reset interrupted reply stream", "session_id", in.Session.ID, "error", err)
				}
				result.Outcome = agentshare.Paused
			} else if execution != nil && current.Attempt != turn.AttemptFromContext(ctx) {
				result.Outcome = agentshare.Superseded
			}
		}
		if operation.Status == operationresult.Success {
			operation.Data = result
		}
	}()
	ctx = r.View.WithModel(ctx, in.Selection)
	requestCtx = r.View.WithModel(requestCtx, in.Selection)
	loopIn := agentshare.LoopInput{Session: in.Session, Selection: in.Selection, RequestID: in.RequestID, StartedAt: result.StartedAt}
	materials, preparation, err := in.Prepared.PrepareTurn(requestCtx)
	if err != nil {
		return requestCtx, operationresult.Result[agentshare.TurnResult]{}, err
	}
	if preparation.Status != operationresult.Success {
		result.Outcome = agentshare.Failed
		return requestCtx, operationresult.Result[agentshare.TurnResult]{Status: preparation.Status, Message: preparation.Message}, nil
	}
	prepared := preparation.Data
	state := NewLoopState(ctx, requestCtx, loopIn)
	if prepared.ReadOnlyCalls {
		state.RequestCtx = agentshare.WithReadOnlyCalls(state.RequestCtx)
	}
	input, messages, tools, err := r.prepareInput(&state, materials)
	if err != nil {
		return requestCtx, operationresult.Result[agentshare.TurnResult]{}, err
	}
	if err := requestCtx.Err(); err != nil {
		return requestCtx, operationresult.Result[agentshare.TurnResult]{}, err
	}
	persistence := prepared.InputCommitter
	if persistence == nil {
		persistence = r.Messages.Committer("append_turn_input")
	}
	if err := commitInput(requestCtx, in.Session, input, persistence); err != nil {
		return requestCtx, operationresult.Result[agentshare.TurnResult]{}, err
	}
	executed, err := r.RunLoop(&state, in.Prepared, prepared, materials.Loaded.Messages, persistence, messages, tools, out)
	if err != nil {
		return requestCtx, operationresult.Result[agentshare.TurnResult]{}, err
	}
	if executed.Status != operationresult.Success {
		result.Outcome = agentshare.Failed
		return requestCtx, operationresult.Result[agentshare.TurnResult]{Status: executed.Status, Message: executed.Message}, nil
	}
	loop := executed.Data
	result.Outcome = loop.Outcome
	result.Usage, result.Selection = loop.Usage, loop.Selection
	if loop.Outcome != agentshare.Completed {
		return requestCtx, operationresult.Result[agentshare.TurnResult]{Status: operationresult.Success, Data: result}, nil
	}
	requestCtx, err = r.View.RefreshSession(requestCtx, in.Session)
	if err != nil {
		return requestCtx, operationresult.Result[agentshare.TurnResult]{}, err
	}
	ctx = r.View.Context(ctx)
	ctx = r.View.WithModel(ctx, result.Selection)
	requestCtx = r.View.WithModel(requestCtx, result.Selection)
	r.Status.Record(ctx, runtimestatus.Snapshot{SessionID: in.Session.ID, Phase: runtimestatus.PhaseSending,
		Provider: result.Selection.Provider, Model: result.Selection.Model, Mode: in.Session.Mode, RequestID: in.RequestID,
		Kind: request.KindTurn, Label: "chat", TurnStartedAt: result.StartedAt, StageStartedAt: time.Now()})
	result.Committed, err = r.Replies.Commit(ctx, requestCtx, loop.Commit, out)
	if err != nil {
		return requestCtx, operationresult.Result[agentshare.TurnResult]{}, err
	}
	return requestCtx, operationresult.Result[agentshare.TurnResult]{Status: operationresult.Success, Data: result}, nil
}

// RunnerDeps contains external capabilities needed to build the common single-turn collaborators.
type protocolResolver interface {
	ProtocolFor(llm.APIType) (agentshare.Protocol, error)
}
type RunnerDeps struct {
	NewMessageID func(context.Context) (string, error) // 根部注入，供消息创建与提交共用。
	Status       interface {
		Record(context.Context, runtimestatus.Snapshot)
		RecordUsage(context.Context, string, *llm.Usage)
	}
	Routes    protocolResolver
	Dialogues interface {
		CommitDialogue(context.Context, storage.DialogueCommit) error
	}
	Sessions interface {
		EnterBinding(context.Context, *session.Binding) (context.Context, func(), error)
		EnterSessions(context.Context, ...string) (context.Context, func(), error)
	}
	Turns interface {
		Snapshot(string) turn.Snapshot
		StartToolPhase(string, string) bool
		DrainMergedInput(string, string) turn.Input
	}
	Contexts interface {
		Load(context.Context, string) (*contextmgr.LoadedContext, error)
	}
	Media interface {
		AcquireForLLM(context.Context, []llm.LLMMessage) (operationresult.Result[[]llm.LLMMessage], media.UsageID, error)
	}
	PublishUsageFinished func(context.Context, media.UsageID) // 根部连接 Media 的结束信号。
	Identity             interface {
		Actor(context.Context) contextinfo.Actor
		IsCLI(context.Context) bool
	}
	Hooks interface {
		LLMTurnPrepared(context.Context, agentshare.Session, agentshare.LLMInput) (agentshare.LLMInputResult, error)
		LLMRequestPrepared(context.Context, agentshare.Session, agentshare.LLMInput) (agentshare.LLMInputResult, error)
		LLMResponseReceived(context.Context, agentshare.Session, agentshare.LLMResponse) (agentshare.LLMResponseResult, error)
		ErrorOccurred(context.Context, agentshare.Session, agentshare.LLMResponse, error)
	}
	Output      AssistantPreparer
	ToolManager interface {
		QueryTools(context.Context, tool.ToolQuery) ([]tool.ToolInfo, error)
		FilterSchemas(context.Context, []llm.ToolSchema) ([]llm.ToolSchema, error)
		Run(context.Context, tool.RunnerDeps, tool.RunRequest) tool.RunResult
		Schemas(context.Context, tool.Context, []tool.DiscoveredTool) ([]llm.ToolSchema, error)
		DiscoveredToolsForSession(context.Context, string, bool) ([]tool.DiscoveredTool, error)
		DecodeState(string) (tool.State, error)
	}
	ToolDeps     agentshare.ToolDepsFactory
	ToolProvider toolNameProvider
	// MaxRounds bounds tool batches within one turn.
	MaxRounds int
	SoulPath  string
	Memory    interface {
		Read(context.Context, contextinfo.ActorIdentity) (residentmemory.Memory, error)
	}
	Preloader interface {
		TagPrompts(context.Context, []string) ([]tool.TagPrompt, error)
		DecodeState(string) (tool.State, error)
	}
	View             ExecutionView
	SelectionForTurn func(context.Context, *storage.Session) modelmgr.Selection
	Scope            func(context.Context) session.Scope
}

func NewRunner(deps RunnerDeps) *Runner {
	tools := &ToolExecutor{Manager: deps.ToolManager, Identity: deps.Identity, Deps: deps.ToolDeps, MaxRounds: deps.MaxRounds}
	messages := &MessageStore{NewMessageID: deps.NewMessageID, Dialogues: deps.Dialogues, Gate: &CommitGate{Sessions: deps.Sessions, Turns: deps.Turns, View: deps.View}}
	replies := &ReplyCommitter{NewMessageID: deps.NewMessageID, Output: deps.Output, Persistence: messages.Committer("append_assistant_message")}
	preparer := &Preparer{NewMessageID: deps.NewMessageID, Contexts: deps.Contexts, Media: deps.Media, PublishUsageFinished: deps.PublishUsageFinished, Hooks: deps.Hooks, Tools: tools}
	messages.Preparer = preparer
	calls := &CallProcessor{Status: deps.Status, Preparer: preparer, Hooks: deps.Hooks, Tools: tools}
	soul := SoulProvider(StaticSoulProvider{Prompt: "You are a helpful assistant."})
	if deps.SoulPath != "" {
		soul = &FileSoulProvider{Path: deps.SoulPath}
	}
	system := NewSystemPromptManager(
		SoulSystemPromptSource{Soul: soul},
		ToolNamesSystemPromptSource{Tools: deps.ToolProvider},
		ToolTagsSystemPromptSource{Preloader: deps.Preloader},
		BackgroundPathsSystemPromptSource{},
		ResidentMemorySystemPromptSource{Store: deps.Memory},
		ConversationMetaSystemPromptSource{},
	)
	return &Runner{Status: deps.Status, Routes: deps.Routes, Preparer: preparer, Messages: messages, Replies: replies, Turns: deps.Turns, View: deps.View, Calls: calls, System: system, Scope: deps.Scope,
		LoopDeps: LoopDeps{NewMessageID: deps.NewMessageID, SelectionForTurn: deps.SelectionForTurn, View: deps.View, Turns: deps.Turns, Tools: tools}}
}

func (p *PreparedTurn) CheckSelection(selection modelmgr.Selection) operationresult.Result[struct{}] {
	return p.route.CheckSelection(selection)
}

// PrepareTurn delays material loading until the execution attempt is admitted.
func (p *PreparedTurn) PrepareTurn(ctx context.Context) (agentshare.TurnMaterials, operationresult.Result[agentshare.ProtocolTurn], error) {
	materials, err := p.preparer.LoadMaterials(ctx, p.input)
	if err != nil {
		return agentshare.TurnMaterials{}, operationresult.Result[agentshare.ProtocolTurn]{}, err
	}
	result, err := p.route.PrepareTurn(ctx, materials)
	return materials, result, err
}
