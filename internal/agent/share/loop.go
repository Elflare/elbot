package share

import (
	"context"

	"elbot/internal/delivery"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
	"elbot/internal/storage"
)

// Protocol supplies per-turn request encoding and response decoding, not a business loop.
type Protocol interface {
	CheckSelection(modelmgr.Selection) operationresult.Result[struct{}]
	PrepareTurn(context.Context, TurnMaterials) (operationresult.Result[ProtocolTurn], error)
}

// PreparedCall owns the encoded request and temporary media across its retries.
type PreparedCall struct {
	Attempt func(context.Context, func(delivery.StreamEvent) error, CallObservation) (operationresult.Result[CallOutput], error)
	Release func(context.Context) // Called once, including when preparation returns an error with resources acquired.
}

type ProtocolTurn struct {
	PrepareCall                    func(context.Context, LoopInput, CallInput) (operationresult.Result[PreparedCall], error)
	ReadOnlyCalls                  bool                           // The protocol requires the original tool calls to replay its native output.
	InputCommitter, ReplyCommitter MessageCommitter               // Nil uses ordinary business persistence.
	ToolCommitter                  func() ToolTranscriptCommitter // Optional native additions to each tool transaction.
	CloseInterruptedCalls          func(context.Context) (string, *storage.NativeCommit, error)
}
