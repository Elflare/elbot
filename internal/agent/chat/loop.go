package chat

import (
	"context"
	"fmt"

	agentshare "elbot/internal/agent/share"
	"elbot/internal/contextmgr"
	"elbot/internal/delivery"
	"elbot/internal/llm/chatcompletions"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
	"elbot/internal/session"
	"elbot/internal/storage"
)

type Loop struct {
	LoopDeps
	compactor contextmgr.Compactor
}

// CheckSelection validates the native capability before any turn input is saved.
func (r *Loop) CheckSelection(selection modelmgr.Selection) operationresult.Result[struct{}] {
	if _, ok := selection.Client.(chatcompletions.Streamer); !ok {
		return operationresult.Result[struct{}]{Status: operationresult.Incompatible, Message: fmt.Sprintf("provider %q does not provide the Chat streaming capability", selection.Provider)}
	}
	return operationresult.Result[struct{}]{Status: operationresult.Success}
}

type LoopDeps struct {
	Caller *Caller
}

func (r *Loop) PrepareTurn(context.Context, agentshare.TurnMaterials) (operationresult.Result[agentshare.ProtocolTurn], error) {
	turn := agentshare.ProtocolTurn{PrepareCall: func(ctx context.Context, in agentshare.LoopInput, input agentshare.CallInput) (operationresult.Result[agentshare.PreparedCall], error) {
		client := in.Selection.Client.(chatcompletions.Streamer)
		toolsEnabled := input.ToolChoice != "none" && (in.Session.Mode == storage.SessionModeWork || in.Session.Mode == storage.SessionModeBackground)
		messages, usageID, err := r.Caller.Preparer.PrepareMaterials(ctx, input.RequestMessages)
		prepared := operationresult.Result[agentshare.PreparedCall]{Status: messages.Status, Message: messages.Message}
		prepared.Data.Release = func(ctx context.Context) { r.Caller.Preparer.FinishMaterials(ctx, usageID) }
		if err != nil || messages.Status != operationresult.Success {
			return prepared, err
		}
		req := chatcompletions.Request{Model: in.Selection.Model, SessionID: in.Session.ID, Messages: messages.Data, Tools: input.Tools, ToolChoice: input.ToolChoice}
		prepared.Data.Attempt = func(ctx context.Context, emit func(delivery.StreamEvent) error, observation agentshare.CallObservation) (operationresult.Result[agentshare.CallOutput], error) {
			output, err := r.Caller.callOnce(ctx, client, req, observation, emit, toolsEnabled)
			if err != nil {
				return operationresult.Result[agentshare.CallOutput]{}, err
			}
			return operationresult.Result[agentshare.CallOutput]{Status: operationresult.Success, Data: output}, nil
		}
		return prepared, nil
	}}
	return operationresult.Result[agentshare.ProtocolTurn]{Status: operationresult.Success, Data: turn}, nil
}

func NewLoop(deps LoopDeps, compactor contextmgr.Compactor) *Loop {
	return &Loop{LoopDeps: deps, compactor: compactor}
}

func (r *Loop) Compactor() contextmgr.Compactor    { return r.compactor }
func (r *Loop) Material() session.MaterialPreparer { return session.DisplayMaterial{} }
