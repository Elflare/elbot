package responses

import (
	"context"
	"fmt"

	agentshare "elbot/internal/agent/share"
	"elbot/internal/contextmgr"
	"elbot/internal/llm"
	api "elbot/internal/llm/responses"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
	"elbot/internal/session"
	"elbot/internal/storage"
)

type Loop struct {
	LoopDeps
	Context   *Context
	compactor contextmgr.Compactor
}

// CheckSelection validates the native capability before any turn input is saved.
func (r *Loop) CheckSelection(selection modelmgr.Selection) operationresult.Result[struct{}] {
	if _, ok := selection.Client.(api.Streamer); !ok {
		return operationresult.Result[struct{}]{Status: operationresult.Incompatible, Message: fmt.Sprintf("provider %q does not provide Responses streaming", selection.Provider)}
	}
	return operationresult.Result[struct{}]{Status: operationresult.Success}
}

type turnState struct {
	requestReferences []inputReference
	route             *Loop
	agentshare.LoopInput
	tools       []llm.ToolSchema
	definitions toolDefinitions
	checkpoint  *storage.NativeCheckpoint
	// window retains unresolved material for the current immutable checkpoint.
	window         *nativeWindow
	seed           *storage.NativeSeed
	exchange       *storage.NativeExchange
	response       *api.Response
	skipCheckpoint bool // A text-only summary contained an unsolicited native call.
	consumed       []string
	calls          []llm.ToolCallRequest
}

func (r *Loop) PrepareTurn(ctx context.Context, materials agentshare.TurnMaterials) (operationresult.Result[agentshare.ProtocolTurn], error) {
	checkpoint, err := r.Repository.CurrentCheckpoint(ctx, materials.Session.ID)
	if err != nil {
		return operationresult.Result[agentshare.ProtocolTurn]{}, err
	}
	records, err := r.Repository.LoadNativeWindow(ctx, materials.Session, checkpoint)
	if err != nil {
		return operationresult.Result[agentshare.ProtocolTurn]{}, err
	}
	seed := records.Seed
	if checkpoint == nil && seed == nil {
		if len(materials.Loaded.Messages) > 0 {
			checked, err := checkInputFormat(materials.Session)
			if err != nil {
				return operationresult.Result[agentshare.ProtocolTurn]{}, err
			}
			if checked.Status != operationresult.Success {
				return operationresult.Result[agentshare.ProtocolTurn]{Status: checked.Status, Message: checked.Message}, nil
			}
		}
		if err := r.validateInitialInputs(ctx, materials.Session, materials.Loaded.Messages); err != nil {
			return operationresult.Result[agentshare.ProtocolTurn]{}, err
		}
	}
	if checkpoint == nil && seed != nil && seed.Consumed {
		return operationresult.Result[agentshare.ProtocolTurn]{}, fmt.Errorf("原生 seed 已消费但缺少 checkpoint")
	}
	definitions := toolDefinitions{}
	var window *nativeWindow
	if checkpoint != nil || seed != nil {
		loaded, err := r.Context.Load(ctx, materials.Session, checkpoint, records)
		if err != nil {
			return operationresult.Result[agentshare.ProtocolTurn]{}, err
		}
		if loaded.Status != operationresult.Success {
			return operationresult.Result[agentshare.ProtocolTurn]{Status: loaded.Status, Message: loaded.Message}, nil
		}
		window = loaded.Data
		definitions, err = definitionsIn(window.Items)
		if err != nil {
			return operationresult.Result[agentshare.ProtocolTurn]{}, err
		}
	}
	s := &turnState{route: r, checkpoint: checkpoint, seed: seed, window: window, definitions: definitions}
	s.Session = materials.Session
	checked, err := s.ensureInputFormat(ctx)
	if err != nil || checked.Status != operationresult.Success {
		return operationresult.Result[agentshare.ProtocolTurn]{Status: checked.Status, Message: checked.Message}, err
	}
	protocol := agentshare.ProtocolTurn{
		PrepareCall:    s.prepareCall,
		ReadOnlyCalls:  true,
		InputCommitter: inputCommitter{state: s}, ReplyCommitter: replyCommitter{state: s},
		ToolCommitter:         func() agentshare.ToolTranscriptCommitter { return &toolCommitter{state: s} },
		CloseInterruptedCalls: s.closeInterruptedCalls,
	}
	return operationresult.Result[agentshare.ProtocolTurn]{Status: operationresult.Success, Data: protocol}, nil
}

func NewLoop(deps LoopDeps, compactor *Compactor) *Loop {
	nativeContext := &Context{Repository: deps.Repository, Preparer: deps.Preparer}
	compactor.Context, compactor.Gate = nativeContext, deps.Gate
	return &Loop{
		LoopDeps:  deps,
		Context:   nativeContext,
		compactor: compactor,
	}
}

func (r *Loop) Compactor() contextmgr.Compactor    { return r.compactor }
func (r *Loop) Material() session.MaterialPreparer { return r.Context }
