package execution

import (
	"context"
	"elbot/internal/contextinfo"
	"elbot/internal/llm"
	"log/slog"
	"time"

	agentshare "elbot/internal/agent/share"
	"elbot/internal/contextmgr"
	"elbot/internal/delivery"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
	"elbot/internal/request"
	"elbot/internal/session"
	"elbot/internal/storage"
	"elbot/internal/turn"
)

type ExecutionDialogue interface {
	CheckSelection(modelmgr.Selection) (operationresult.Result[struct{}], error)
	PrepareTurn(context.Context, agentshare.TurnInput) (agentshare.PreparedTurn, error)
	RunTurn(context.Context, context.Context, agentshare.TurnInput, agentshare.Output) (context.Context, operationresult.Result[agentshare.TurnResult], error)
}

type ExecutionSender interface {
	SendTo(context.Context, delivery.Target, []delivery.Output) (operationresult.Result[delivery.Receipt], error)
	StartStream(context.Context) delivery.MessageStream
	Send(context.Context, delivery.StreamEvent) (delivery.Receipt, error)
	Notify(context.Context, slog.Level, string)
	// Preview takes one complete notice per tool call; multiline bodies stay in
	// one argument. General workflow notices also occupy one argument.
	Preview(context.Context, ...string)
}

type ExecutionSessions interface {
	EnterBinding(context.Context, *session.Binding) (context.Context, func(), error)
	AllocateID(context.Context, *storage.Session) (string, error)
	CreateCompacted(context.Context, session.Scope, string, session.CompactedRequest) (operationresult.Result[*storage.Session], error)
	Current(context.Context, session.Scope) (operationresult.Result[*storage.Session], error)
	CurrentBound(context.Context, session.Scope) (operationresult.Result[session.CurrentBoundData], error)
	FollowCompaction(context.Context, session.Scope, string) (operationresult.Result[session.CurrentBoundData], error)
	EnterActivation(context.Context, session.Scope, ...string) (context.Context, func(), error)
	EnterScope(context.Context, session.Scope) (context.Context, func(), error)
	EnterSessions(context.Context, ...string) (context.Context, func(), error)
	Fork(context.Context, session.Scope, string) (operationresult.Result[*storage.Session], error)
	GetOrCreateCurrent(context.Context, session.Scope, string) (operationresult.Result[*storage.Session], error)
	MaybeScheduleNaming(context.Context, string)
	RegisterOrigin(context.Context, string, llm.Origin) (operationresult.Result[*storage.Session], error)
	Resume(context.Context, session.Scope, string) (operationresult.Result[*storage.Session], error)
	RecordActivity(context.Context, *session.Binding) error
	SessionIdle(context.Context, string) error
}

type ExecutionTurns interface {
	ReleaseReservation(string, *turn.Execution)
	NewExecution(context.Context) (*turn.Execution, error)
	AllocateAttempt(context.Context) (string, error)
	AppendPendingInput(string, turn.Input) bool
	BeginAppend(string, string, turn.Input) bool
	CanCompact(string, *turn.Execution) bool
	CompleteCompactRun(string, string) bool
	CompleteTurn(string, string, bool) (turn.Input, bool)
	FinishAttempt(string, string)
	ExpireAppend(string, uint64) bool
	ReserveExecution(string, turn.Input, *turn.Execution) bool
	ResumeAppend(string) (turn.Input, *turn.Execution, bool)
	Snapshot(string) turn.Snapshot
	StartCompactRun(string, string, *turn.Execution) bool
	StartAttempt(string, turn.Input, *turn.Execution, string) bool
	StopSession(string)
	StopAll()
	StopAttempt(string, string)
	SnapshotAll() []turn.Snapshot
}

type ExecutionRequests interface {
	Get(string) (request.Request, bool)
	Cancel(string) bool
	CancelSession(string) int
	List() []request.Request
	ListBySession(string) []request.Request
	Start(context.Context, request.StartRequest) (request.Request, context.Context, func(), error)
}

type ExecutionContexts interface {
	Compact(context.Context, *storage.Session, string, modelmgr.Selection) (operationresult.Result[*contextmgr.PreparedCompact], error)
	ReachedCompactThreshold(context.Context, *llm.Usage, modelmgr.Selection) bool
	RecordTurn(context.Context, string, *llm.Usage) error
}

type ExecutionIdentity interface {
	Scope(context.Context) session.Scope
	Actor(context.Context) contextinfo.Actor
}

type ExecutionView interface {
	Context(context.Context) context.Context
	WithModel(context.Context, modelmgr.Selection) context.Context
	CheckSelection(*storage.Session, modelmgr.Selection) (operationresult.Result[struct{}], error)
}

// ExecutionCoordinatorDeps declares only the capabilities consumed by ExecutionCoordinator.
type ExecutionCoordinatorDeps struct {
	AppendConfirmation delivery.Confirmation // 根部提供追加确认操作，Actions[1].Command 用于提示丢弃并停止。
	AppendWait         agentshare.ConfirmationWaitPolicy
	Sessions           ExecutionSessions
	SessionRows        interface {
		GetSession(context.Context, string) (*storage.Session, error)
	}
	Turns            ExecutionTurns
	Requests         ExecutionRequests
	Contexts         ExecutionContexts
	SelectionForTurn func(context.Context, *storage.Session) modelmgr.Selection
	Dialogue         ExecutionDialogue
	Identity         ExecutionIdentity
	View             ExecutionView
	Output           ExecutionSender
	Status           agentshare.ExecutionStatus
	// ResponseTimeout bounds one response; non-positive values disable the deadline.
	ResponseTimeout time.Duration
}
