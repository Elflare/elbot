package routes_test

import (
	agentshare "elbot/internal/agent/share"
	"elbot/internal/testutil"

	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"elbot/internal/agent/dialogue"
	"elbot/internal/agent/routes"
	"elbot/internal/config"
	"elbot/internal/contextinfo"
	"elbot/internal/contextmgr"
	"elbot/internal/delivery"
	"elbot/internal/llm"
	"elbot/internal/media"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
	"elbot/internal/request"
	runtimestatus "elbot/internal/runtime"
	"elbot/internal/session"
	"elbot/internal/storage"
	"elbot/internal/testutil/mediatest"
	"elbot/internal/tool"
	"elbot/internal/turn"
)

const testProtocol llm.APIType = "test"

type testClient struct{}

func (*testClient) ListModels(context.Context) ([]string, error) { return []string{"m"}, nil }
func (*testClient) RetryOptions() llm.RetryOptions               { return llm.RetryOptions{} }

func (*testClient) GenerateText(context.Context, llm.TextRequest) (llm.TextResult, error) {
	return llm.TextResult{Text: "text"}, nil
}

type testLoop struct {
	messages *dialogue.MessageStore
	t        *testing.T
	prepared int
	ran      int
}

func (*testLoop) CheckSelection(modelmgr.Selection) operationresult.Result[struct{}] {
	return operationresult.Result[struct{}]{Status: operationresult.Success}
}

func (l *testLoop) PrepareTurn(ctx context.Context, materials agentshare.TurnMaterials) (operationresult.Result[agentshare.ProtocolTurn], error) {
	if contextinfo.RootRequestIDFromContext(ctx) == "" {
		l.t.Fatal("materials loaded without request registration")
	}
	if model, ok := contextinfo.ModelFromContext(ctx); !ok || model.APIType != string(testProtocol) || model.Provider != "test-provider" {
		l.t.Fatalf("preparation model facts = %+v, %v", model, ok)
	}
	l.prepared++
	protocol := agentshare.ProtocolTurn{
		PrepareCall: func(ctx context.Context, in agentshare.LoopInput, input agentshare.CallInput) (operationresult.Result[agentshare.PreparedCall], error) {
			if contextinfo.RootRequestIDFromContext(ctx) != in.RequestID || llm.SegmentsContentText(input.Messages[len(input.Messages)-1].Segments) != "canonical input" {
				l.t.Fatal("protocol did not receive prepared request materials")
			}
			return operationresult.Result[agentshare.PreparedCall]{Status: operationresult.Success, Data: agentshare.PreparedCall{Attempt: func(_ context.Context, _ func(delivery.StreamEvent) error, _ agentshare.CallObservation) (operationresult.Result[agentshare.CallOutput], error) {
				l.ran++
				return operationresult.Result[agentshare.CallOutput]{Status: operationresult.Success, Data: agentshare.CallOutput{Text: "source reply", SourceText: "source reply", Usage: &llm.Usage{TotalTokens: new(int64(7))}}}, nil
			}}}, nil
		},
	}
	return operationresult.Result[agentshare.ProtocolTurn]{Status: operationresult.Success, Data: protocol}, nil
}

type testToolRunner struct{ *dialogue.ToolExecutor }

func (testToolRunner) Schemas(context.Context, *storage.Session) ([]llm.ToolSchema, error) {
	return nil, nil
}

type testHooks struct{}

func (testHooks) LLMTurnPrepared(context.Context, agentshare.Session, agentshare.LLMInput) (agentshare.LLMInputResult, error) {
	return agentshare.LLMInputResult{Segments: llm.TextSegments("canonical input")}, nil
}
func (testHooks) LLMRequestPrepared(_ context.Context, _ agentshare.Session, in agentshare.LLMInput) (agentshare.LLMInputResult, error) {
	return agentshare.LLMInputResult{Segments: in.Message.Segments, Tools: in.Tools}, nil
}
func (testHooks) LLMResponseReceived(_ context.Context, _ agentshare.Session, in agentshare.LLMResponse) (agentshare.LLMResponseResult, error) {
	return agentshare.LLMResponseResult{Text: "visible reply", SourceText: in.SourceText, Usage: in.Usage}, nil
}
func (testHooks) ErrorOccurred(context.Context, agentshare.Session, agentshare.LLMResponse, error) {}

type testToolManager struct{ *tool.Supervisor }

func (testToolManager) FilterSchemas(_ context.Context, schemes []llm.ToolSchema) ([]llm.ToolSchema, error) {
	return schemes, nil
}

func (testToolManager) DecodeState(string) (tool.State, error) { return tool.State{}, nil }

type testCompactor struct{ calls int }

func (c *testCompactor) Prepare(_ context.Context, row *storage.Session, reason string, selection modelmgr.Selection) (operationresult.Result[*contextmgr.PreparedCompact], error) {
	c.calls++
	return operationresult.Result[*contextmgr.PreparedCompact]{Status: operationresult.Success, Data: &contextmgr.PreparedCompact{
		Title: "compacted test",
		State: &contextmgr.CompactState{SourceSessionID: row.ID, TriggerReason: reason, Provider: selection.Provider, Model: selection.Model},
	}}, nil
}

type testOutput struct {
	t        *testing.T
	messages storage.MessageRepository
	sent     []string
}

func (o *testOutput) PrepareAssistant(_ context.Context, text string) (string, error) {
	return text, nil
}
func (o *testOutput) StartStream(context.Context) delivery.MessageStream {
	return delivery.StreamFunc(o.Send)
}
func (o *testOutput) Send(ctx context.Context, event delivery.StreamEvent) (delivery.Receipt, error) {
	if event.Type != delivery.StreamSend {
		return delivery.Receipt{}, nil
	}
	rows, err := o.messages.ListSessionMessages(ctx, "session")
	if err != nil || len(rows) != 1 || rows[0].Content != "canonical input" {
		o.t.Fatalf("route bypassed common input persistence: rows=%+v err=%v", rows, err)
	}
	o.sent = append(o.sent, event.Text)
	return delivery.Receipt{}, nil
}
func (*testOutput) SendTo(context.Context, delivery.Target, []delivery.Output) (operationresult.Result[delivery.Receipt], error) {
	return operationresult.Result[delivery.Receipt]{Status: operationresult.Success}, nil
}
func (*testOutput) Notify(context.Context, slog.Level, string) {}
func (*testOutput) SendPreview(context.Context, ...string)     {}

type testStatus struct{}

func (testStatus) Record(context.Context, runtimestatus.Snapshot) {}

func TestRegisteredProtocolUsesCommonTurnAndCompaction(t *testing.T) {
	ctx := t.Context()
	store, err := testutil.OpenStore(ctx, filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	row := &storage.Session{ID: "session", Mode: storage.SessionModeWork, Status: storage.SessionStatusActive}
	if err := store.CreateSession(ctx, row); err != nil {
		t.Fatal(err)
	}
	registry := routes.New()
	sessions := newSessionSupervisor(t, store)
	turns := turn.NewSupervisor(testutil.IDSequence())
	loop, compactor := &testLoop{t: t, messages: &dialogue.MessageStore{NewMessageID: testutil.IDSequence().MessageID, Dialogues: store, Gate: &dialogue.CommitGate{Sessions: sessions, Turns: turns, View: dialogue.ExecutionView{Sessions: store}}}}, &testCompactor{}
	origin := llm.Origin{Provider: "test-provider", APIType: testProtocol, BaseURL: "https://test.invalid"}
	client := &testClient{}
	registry.Register(routes.Binding{APIType: testProtocol, Protocol: loop, Compactor: compactor})
	registry.Register(routes.Binding{APIType: llm.APITypeChat, Protocol: &testLoop{t: t}})
	registered, err := sessions.RegisterOrigin(ctx, row.ID, origin)
	if err != nil || registered.Status != operationresult.Success {
		t.Fatalf("register origin: %+v %v", registered, err)
	}
	row = registered.Data
	contexts := contextmgr.New(contextmgr.Options{Store: store, Compactors: registry})
	out := &testOutput{t: t, messages: store}
	view := dialogue.ExecutionView{Sessions: store}
	pre := &dialogue.Preparer{NewMessageID: testutil.IDSequence().MessageID, Contexts: contexts, Media: mediatest.New(t, media.MediaCenterDeps{Store: store}, t.TempDir()), Hooks: testHooks{}, Tools: &dialogue.ToolExecutor{Manager: testToolManager{}}}
	runner := &dialogue.Runner{Status: testStatus{}, Routes: registry, Preparer: pre,
		Calls:    &dialogue.CallProcessor{Preparer: pre, Hooks: testHooks{}, Tools: pre.Tools},
		System:   dialogue.NewSystemPromptManager(dialogue.SoulSystemPromptSource{Soul: dialogue.StaticSoulProvider{Prompt: "SOUL"}}),
		Scope:    func(context.Context) session.Scope { return session.Scope{} },
		LoopDeps: dialogue.LoopDeps{View: view, Turns: turns, Tools: testToolRunner{}},
		Messages: loop.messages,
		Replies:  &dialogue.ReplyCommitter{NewMessageID: testutil.IDSequence().MessageID, Persistence: loop.messages.Committer("append_assistant_message"), Output: out},
		Turns:    turns, View: view}
	in := agentshare.TurnInput{
		Session:   row,
		Text:      "incoming",
		Selection: modelmgr.Selection{ModelSelection: config.ModelSelection{Provider: origin.Provider, Model: "m"}, Client: client, Origin: origin},
	}
	in.Prepared, err = runner.PrepareTurn(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	requests := request.NewManager(testutil.IDSequence())
	info, requestCtx, done, _ := requests.Start(ctx, request.StartRequest{SessionID: row.ID, Kind: request.KindTurn})
	defer done()
	in.RequestID = info.ID
	finalCtx, operation, err := runner.RunTurn(ctx, requestCtx, in, out)
	if err != nil || operation.Status != operationresult.Success {
		t.Fatalf("common execution failed: %+v / %v", operation, err)
	}
	result := operation.Data
	if model, ok := contextinfo.ModelFromContext(finalCtx); !ok || model.Model != "m" || result.Selection.Model != model.Model {
		t.Fatalf("lost loop selection: final context=%+v result=%+v", model, result.Selection)
	}
	if result.Outcome != agentshare.Completed || result.Committed.MessageID == "" || result.Usage == nil || (result.Usage.TotalTokens == nil || *result.Usage.TotalTokens != 7) {
		t.Fatalf("common execution failed: %+v", result)
	}
	if loop.prepared != 1 || loop.ran != 1 || len(out.sent) != 1 || out.sent[0] != "visible reply" {
		t.Fatalf("wrong route or delivery: prepared=%d ran=%d sent=%v", loop.prepared, loop.ran, out.sent)
	}
	rows, err := store.ListSessionMessages(ctx, row.ID)
	if err != nil || len(rows) != 2 || rows[1].Content != "source reply" {
		t.Fatalf("common commit lost canonical reply: %+v / %v", rows, err)
	}
	// Source ownership chooses the compactor even when the target selection
	// belongs to a different provider and wire protocol.
	compressed, err := contexts.Compact(ctx, row, "manual", modelmgr.Selection{ModelSelection: config.ModelSelection{Provider: "other", Model: "m"}, Client: &testClient{}})
	if err != nil || compressed.Status != operationresult.Success || compactor.calls != 1 || compressed.Data.State.SourceSessionID != row.ID || compressed.Data.State.TriggerReason != "manual" {
		t.Fatalf("wrong compaction route: %+v / %v", compressed, err)
	}
}

func TestRegistryRejectsUnknownProtocol(t *testing.T) {
	registry := routes.New()
	if _, err := registry.ProtocolFor("unknown"); err == nil {
		t.Fatal("unknown protocol accepted")
	}
}
func TestProtocolRoutesKeepHistoricalSourceCapabilities(t *testing.T) {
	registry := routes.New()
	loop, compactor := &testLoop{t: t}, &testCompactor{}
	registry.Register(routes.Binding{APIType: llm.APITypeChat, Protocol: loop, Compactor: compactor, Material: session.DisplayMaterial{}})
	registry.Register(routes.Binding{APIType: llm.APITypeResponse})
	for _, origin := range []llm.Origin{
		{APIType: llm.APITypeChat},
		{Provider: "removed", APIType: llm.APITypeChat, BaseURL: "https://old.invalid"},
		{Provider: "renamed", APIType: llm.APITypeChat, BaseURL: "https://new.invalid"},
	} {
		if got, err := registry.ProtocolFor(origin.APIType); err != nil || got != loop {
			t.Fatalf("loop: %v", err)
		}
		if got, err := registry.CompactorFor(origin); err != nil || got != compactor {
			t.Fatalf("compactor: %v", err)
		}
		if _, err := registry.MaterialFor(origin); err != nil {
			t.Fatalf("material: %v", err)
		}
	}
	if _, err := registry.CompactorFor(llm.Origin{}); err == nil {
		t.Fatal("missing source defaulted to a protocol")
	}
}
