package responses

import (
	"context"

	"elbot/internal/llm"
	"elbot/internal/media"
	"elbot/internal/operationresult"
	"elbot/internal/storage"
)

// LoopDeps contains protocol collaborators, never another protocol implementation.
type LoopDeps struct {
	Gate interface {
		Enter(context.Context, string) (context.Context, func(), error)
	}
	SessionRows interface {
		MutateSession(context.Context, string, func(*storage.Session) error) (*storage.Session, error)
	}

	Repository interface {
		CreateExchange(context.Context, *storage.NativeExchange) error
		FinishExchange(context.Context, string, string, string, string, string) error
		CurrentCheckpoint(context.Context, string) (*storage.NativeCheckpoint, error)
		CheckpointForMessage(context.Context, string, string) (*storage.NativeCheckpoint, error)
		LoadNativeWindow(context.Context, *storage.Session, *storage.NativeCheckpoint) (*storage.NativeWindowRecords, error)
		PendingInputs(context.Context, string) ([]storage.NativeInput, error)
		Calls(context.Context, string) ([]storage.NativeCall, error)
	}
	Preparer interface {
		PrepareMaterials(context.Context, []llm.LLMMessage) (operationresult.Result[[]llm.LLMMessage], media.UsageID, error)
		FinishMaterials(context.Context, media.UsageID)
	}
	Messages interface {
		Commit(context.Context, storage.DialogueCommit, string) error
	}
}
