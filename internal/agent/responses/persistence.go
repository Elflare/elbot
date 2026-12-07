package responses

import (
	agentshare "elbot/internal/agent/share"
	"time"

	"context"
	"encoding/json"
	"fmt"

	"elbot/internal/llm"
	"elbot/internal/storage"
)

type inputCommitter struct{ state *turnState }

func (c inputCommitter) CommitDialogue(ctx context.Context, commit storage.DialogueCommit) error {
	inputs := make([]storage.NativeInput, 0, len(commit.Messages))
	for _, message := range commit.Messages {
		if message.Role == llm.RoleAssistant && len(message.ToolCalls) == 1 {
			call := message.ToolCalls[0]
			raw, err := json.Marshal(map[string]string{"type": "function_call", "name": call.Name, "arguments": call.Arguments, "call_id": call.ID})
			if err != nil {
				return err
			}
			inputs = append(inputs, storage.NativeInput{ID: storage.NewID(), SessionID: message.SessionID, MessageID: message.ID, CallID: call.ID, ItemJSON: string(raw), MediaJSON: encodeMaterials(nil)})
			continue
		}
		segments, err := agentshare.MessageSegmentsFromStorage(message.Segments)
		if err != nil {
			return err
		}
		if len(segments) == 0 {
			segments = llm.TextSegments(message.Content)
		}
		input, err := queuedInput(message.SessionID, message.ID, "", message.ToolCallID, segments)
		if err != nil {
			return err
		}
		inputs = append(inputs, input)
	}
	commit.Native = &storage.NativeCommit{ExpectedCheckpointID: c.state.checkpointID(), Inputs: inputs}
	return c.state.commit(ctx, commit, "append_turn_input")
}

func (s *turnState) checkpointID() string {
	if s.checkpoint == nil {
		return ""
	}
	return s.checkpoint.ID
}

func (s *turnState) commit(ctx context.Context, commit storage.DialogueCommit, operation string) error {
	if err := s.route.Messages.Commit(ctx, commit, operation); err != nil {
		return err
	}
	if commit.Native != nil {
		s.committed(*commit.Native)
	}
	return nil
}

func (s *turnState) committed(native storage.NativeCommit) {
	if native.Checkpoint.ID != "" {
		s.checkpoint = &native.Checkpoint
		s.window = nil
		s.consumed = nil
		if native.ConsumeSeedID != "" {
			s.seed.Consumed = true
		}
	}
}

func (s *turnState) advance(messageID string) storage.NativeCommit {
	parent := s.checkpointID()
	native := storage.NativeCommit{
		ExpectedCheckpointID: parent,
		Checkpoint:           storage.NativeCheckpoint{ID: storage.NewID(), SessionID: s.Session.ID, ParentID: parent, ExchangeID: s.exchange.ID, ResponseID: s.response.ID, MessageID: messageID},
		ConsumedInputs:       append([]string(nil), s.consumed...),
	}
	if s.seed != nil {
		native.Checkpoint.SeedID = s.seed.ID
		if !s.seed.Consumed {
			native.ConsumeSeedID = s.seed.ID
		}
	}
	return native
}

type replyCommitter struct{ state *turnState }

func (c replyCommitter) CommitDialogue(ctx context.Context, commit storage.DialogueCommit) error {
	id := ""
	if len(commit.Messages) != 0 {
		id = commit.Messages[0].ID
	}
	if !c.state.skipCheckpoint {
		native := c.state.advance(id)
		commit.Native = &native
	}
	return c.state.commit(ctx, commit, "append_assistant_message")
}

type toolCommitter struct {
	state  *turnState
	calls  []storage.NativeCall
	inputs []storage.NativeInput
}

func (c *toolCommitter) Begin(batch *storage.ToolBatch) (storage.NativeCommit, error) {
	s := c.state
	native := s.advance(batch.Call.ID)
	for i, call := range s.calls {
		slot := batch.Results[i]
		input, err := queuedInput(s.Session.ID, slot.ID, s.exchange.ID, call.ID, llm.TextSegments(slot.Content))
		if err != nil {
			return storage.NativeCommit{}, err
		}
		input.CreatedAt = batch.Call.CreatedAt
		c.inputs = append(c.inputs, input)
		c.calls = append(c.calls, storage.NativeCall{ExchangeID: s.exchange.ID, CallID: call.ID, Name: call.Name, Arguments: call.Arguments, Ordinal: i, Status: "pending", ResultInputID: input.ID})
	}
	native.Inputs, native.Calls = c.inputs, c.calls
	return native, nil
}

func (c *toolCommitter) Committed(native storage.NativeCommit) { c.state.committed(native) }

func (c *toolCommitter) Prepared(ctx context.Context, index int, call llm.ToolCallRequest) error {
	if index < 0 || index >= len(c.calls) || call.ID != c.calls[index].CallID || call.Name != c.calls[index].Name || call.Arguments != c.calls[index].Arguments {
		err := fmt.Errorf("native tool calls are read-only")
		return err
	}
	return nil
}
func (c *toolCommitter) Result(index int, segments []llm.MessageSegment, update *storage.ToolResultCommit) (storage.NativeCommit, error) {
	s := c.state
	call := c.calls[index]
	input, err := queuedInput(s.Session.ID, update.Result.ID, s.exchange.ID, call.CallID, segments)
	if err != nil {
		return storage.NativeCommit{}, err
	}
	call.Status = "completed"
	input.ID, input.CreatedAt = c.inputs[index].ID, c.inputs[index].CreatedAt
	native := storage.NativeCommit{ExpectedCheckpointID: s.checkpointID(), Inputs: []storage.NativeInput{input}, Calls: []storage.NativeCall{call}}
	if update.Call.ToolBatchStatus == "completed" {
		snapshot := *s.checkpoint
		snapshot.ID, snapshot.MessageID, snapshot.CreatedAt = storage.NewID(), update.Call.ID, update.Call.CreatedAt
		native.Snapshot = &snapshot
	}
	return native, nil
}

// closeInterruptedCalls supplies the native part of the interrupted batch write.
func (s *turnState) closeInterruptedCalls(ctx context.Context) (string, *storage.NativeCommit, error) {
	if s.checkpoint == nil {
		return "", nil, nil
	}
	calls, err := s.route.Repository.Calls(ctx, s.checkpoint.ExchangeID)
	if err != nil {
		return "", nil, err
	}
	var pending []storage.NativeCall
	for _, call := range calls {
		if call.Status == "pending" {
			call.Status = "interrupted"
			pending = append(pending, call)
		}
	}
	if len(pending) == 0 {
		return "", nil, nil
	}
	snapshot := *s.checkpoint
	snapshot.ID, snapshot.CreatedAt = storage.NewID(), time.Now()
	return s.checkpoint.MessageID, &storage.NativeCommit{ExpectedCheckpointID: s.checkpointID(), Calls: pending, Snapshot: &snapshot}, nil
}
