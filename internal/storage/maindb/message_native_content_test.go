package maindb

import (
	"encoding/json"
	"testing"

	"elbot/internal/llm"
)

func TestMessageNativeContentCommitAndCopy(t *testing.T) {
	store, _ := nativeStorageFixture(t)
	ctx := t.Context()
	message := &Message{ID: "gem-msg", SessionID: "s", Role: llm.RoleAssistant, Content: "answer"}
	content := &MessageNativeContent{MessageID: message.ID, Protocol: llm.APITypeGemini, Payload: json.RawMessage(`invalid`)}
	commit := DialogueCommit{SessionID: "s", Messages: []*Message{message}, MessageContent: content}
	if err := store.CommitDialogue(ctx, commit); err == nil {
		t.Fatal("invalid native JSON committed")
	}
	if rows, err := store.ListSessionMessages(ctx, "s"); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	content.Payload = json.RawMessage(`[{"text":"answer","thoughtSignature":"opaque"}]`)
	if err := store.CommitDialogue(ctx, commit); err != nil {
		t.Fatal(err)
	}
	copy := *message
	copy.ID, copy.SessionID = "child-msg", "child"
	if err := store.CreateMaterial(ctx, SessionMaterialCreate{Session: &Session{ID: copy.SessionID}, Messages: []*Message{&copy}, CopiedMessageIDs: map[string]string{message.ID: copy.ID}}); err != nil {
		t.Fatal(err)
	}
	ids := []string{message.ID, copy.ID}
	saved, err := store.LoadMessageNativeContent(ctx, llm.APITypeGemini, ids)
	if err != nil || string(saved[message.ID]) != string(content.Payload) || string(saved[copy.ID]) != string(content.Payload) {
		t.Fatal(saved, err)
	}
	other, err := store.LoadMessageNativeContent(ctx, llm.APITypeResponse, ids)
	if err != nil || len(other) != 0 {
		t.Fatal(other, err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM messages WHERE id=?`, message.ID); err != nil {
		t.Fatal(err)
	}
	saved, err = store.LoadMessageNativeContent(ctx, llm.APITypeGemini, ids)
	if err != nil || len(saved) != 1 || saved[copy.ID] == nil {
		t.Fatal(saved, err)
	}
}
