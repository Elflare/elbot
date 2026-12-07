package agent

import (
	"context"
	"elbot/internal/testutil"

	"elbot/internal/config"
	"elbot/internal/contextinfo"
	"elbot/internal/llm"
	"elbot/internal/llm/chatcompletions"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
	"elbot/internal/session"
	"elbot/internal/signal"
	"elbot/internal/storage"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestResponsesStoreContinuationOnWire(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		provider, model             map[string]any
		upstream, firstStore, chain bool
	}{
		{name: "default stateless"},
		{name: "provider enables chain", provider: map[string]any{"store": true}, upstream: true, firstStore: true, chain: true},
		{name: "model disables provider chain", provider: map[string]any{"store": true}, model: map[string]any{"store": false}},
		{name: "upstream declines storage", provider: map[string]any{"store": true}, firstStore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Store    *bool
					Previous string `json:"previous_response_id"`
					Input    json.RawMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					http.Error(w, "bad request", 400)
					return
				}
				calls++
				wantStore := tc.firstStore
				if calls == 2 {
					wantStore = tc.chain
					wantPrevious := ""
					if tc.chain {
						wantPrevious = "resp_1"
					}
					if req.Previous != wantPrevious || strings.Contains(string(req.Input), "first-marker") == tc.chain {
						t.Errorf("wrong continuation: prev=%q input=%s", req.Previous, req.Input)
					}
				}
				if req.Store == nil || *req.Store != wantStore {
					t.Errorf("call %d: store=%v, want %t", calls, req.Store, wantStore)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_%d\",\"store\":%t,\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n", calls, tc.upstream)
			}))
			defer server.Close()
			deps := isolatedModuleDeps(t)
			provider := config.ProviderConfig{BaseURL: server.URL, APIMode: "response", Models: []string{"m"}, ExtraPayload: tc.provider}
			if tc.model != nil {
				provider.ModelConfigs = map[string]config.ModelConfig{"m": {ExtraPayload: tc.model}}
			}
			models, err := modelmgr.NewModelManager(t.Context(), &config.Config{Providers: map[string]config.ProviderConfig{"p": provider}, ModeModels: map[string]config.ModelSelection{"work": {Provider: "p", Model: "m"}}, LLMRequest: config.LLMRequestConfig{FirstChunkTimeoutSeconds: 60, StreamIdleTimeoutSeconds: 60}})
			if err != nil {
				t.Fatal(err)
			}
			defer models.Close(context.Background())
			deps.Models = models
			agent := contractSupervisor(t, deps)
			ctx := testutil.WithCLIConversation(t.Context())
			for _, text := range []string{"first-marker", "next"} {
				if err := agent.HandleMessage(ctx, MessageRequest{Text: text}); err != nil {
					t.Fatal(err)
				}
			}
			if calls != 2 {
				t.Fatalf("calls=%d", calls)
			}
		})
	}
}
func TestSupervisorNativeResponseToolTurn(t *testing.T) {
	for _, tc := range []struct {
		name           string
		toolRounds     int
		invalidSummary bool
	}{
		{"normal", 1, false}, {"summary", 3, false}, {"summary ignores tool and can replay", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := isolatedModuleDeps(t)
			args := contractReadFile(t)
			var requests []json.RawMessage
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ToolChoice   json.RawMessage `json:"tool_choice"`
					Instructions string          `json:"instructions"`
					Input        []struct {
						Type   string
						CallID string `json:"call_id"`
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					http.Error(w, "bad request", 400)
					return
				}
				if wantSummary := tc.toolRounds == 3 && len(requests) == 3; strings.Contains(req.Instructions, "请根据已有结果总结当前进度") != wantSummary {
					t.Errorf("request %d: unexpected summary instructions", len(requests)+1)
				}
				requests = append(requests, req.ToolChoice)
				raw := fmt.Sprintf(`{"id":"response-1","status":"completed","output":[{"type":"function_call","id":"item-1","call_id":"contract-call-%d","name":"read_file","arguments":%q,"status":"completed"}]}`, len(requests), args)
				if len(requests) > tc.toolRounds && !tc.invalidSummary || len(requests) > tc.toolRounds+1 {
					if tc.invalidSummary {
						for _, item := range req.Input {
							if item.CallID == "contract-call-4" {
								t.Errorf("unsolicited summary call leaked into replay: %+v", item)
							}
						}
					}
					raw = `{"id":"response-2","status":"completed","output":[{"type":"message","id":"item-2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"native answer"}]}]}`
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", raw)
			}))
			t.Cleanup(server.Close)
			models, err := modelmgr.NewModelManager(t.Context(), &config.Config{Providers: map[string]config.ProviderConfig{"p": {BaseURL: server.URL, APIMode: "response", Models: []string{"m"}}}, ModeModels: map[string]config.ModelSelection{"work": {Provider: "p", Model: "m"}}, LLMRequest: config.LLMRequestConfig{FirstChunkTimeoutSeconds: 60, StreamIdleTimeoutSeconds: 60}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = models.Close(context.Background()) })
			deps.Models = models
			m := contractSupervisor(t, deps)
			ctx := testutil.WithCLIConversation(t.Context())
			info, _ := contextinfo.ConversationFromContext(ctx)
			info.InputID = "echo-1"
			err = m.HandleMessage(contextinfo.WithConversation(ctx, info), MessageRequest{Text: "@tool:read_file hello"})
			if err != nil {
				t.Fatal(err)
			}
			if len(requests) != tc.toolRounds+1 {
				t.Fatalf("requests=%d", len(requests))
			}
			var choice struct{ Tools []struct{ Name string } }
			if err := json.Unmarshal(requests[0], &choice); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(choice.Tools, func(tool struct{ Name string }) bool { return tool.Name == "read_file" }) {
				t.Fatal("native schema missing")
			}
			if tc.toolRounds == 3 && string(requests[3]) != `"none"` {
				t.Fatal("summary enabled tools")
			}
			rows, err := deps.Store.ListSessions(t.Context(), storage.ListSessionsRequest{IncludeAllPlatforms: true, Limit: 10})
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			messages, err := deps.Store.ListSessionMessages(t.Context(), rows[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			var meta storage.UserInputMetadata
			if err := json.Unmarshal([]byte(messages[0].Metadata), &meta); err != nil || !slices.Equal(meta.InputIDs, []string{"echo-1"}) {
				t.Fatalf("lost input ID: %s (%v)", messages[0].Metadata, err)
			}
			checkpoint, err := deps.Store.CurrentCheckpoint(t.Context(), rows[0].ID)
			if err != nil || checkpoint == nil || (checkpoint.MessageID == messages[len(messages)-1].ID) == tc.invalidSummary {
				t.Fatalf("unexpected summary checkpoint: %+v / %v", checkpoint, err)
			}
			if tc.invalidSummary {
				if messages[len(messages)-1].Content != "工具调用轮次已达到上限，当前流程已停止。" || slices.ContainsFunc(messages, func(v storage.Message) bool { return v.ToolCallID == "contract-call-4" }) {
					t.Fatalf("unexpected summary transcript: %#v", messages)
				}
				info.InputID = "echo-2"
				if err := m.HandleMessage(contextinfo.WithConversation(ctx, info), MessageRequest{Text: "continue"}); err != nil {
					t.Fatal(err)
				}
				if len(requests) != tc.toolRounds+2 {
					t.Fatalf("requests after replay=%d", len(requests))
				}
				return
			}
			if messages[len(messages)-1].Content != "native answer" || !slices.ContainsFunc(messages, func(v storage.Message) bool {
				return v.ToolCallID == "contract-call-1" && strings.Contains(v.Content, "contract result")
			}) {
				t.Fatalf("native transcript: %#v", messages)
			}
		})
	}
}

type contractUsageClient struct{ isolatedClient }

func (contractUsageClient) Stream(context.Context, chatcompletions.Request) (<-chan chatcompletions.Chunk, error) {
	ch := make(chan chatcompletions.Chunk, 1)
	ch <- chatcompletions.Chunk{DeltaContent: "answer", Usage: &llm.Usage{TotalTokens: new(int64(42))}}
	close(ch)
	return ch, nil
}
func TestSupervisorStatusSnapshotIsolation(t *testing.T) {
	deps := isolatedModuleDeps(t)
	contractModels(t, &deps, contractUsageClient{})
	m := contractSupervisor(t, deps)
	var mu sync.Mutex
	var totals []int64
	mutate, err := m.ObserveStatusChanged(func(e StatusChangedEvent) {
		if e.Snapshot.Usage != nil && e.Snapshot.Usage.TotalTokens != nil {
			*e.Snapshot.Usage.TotalTokens = -1
		}

	}, signal.ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer mutate.Disconnect()
	observe, err := m.ObserveStatusChanged(func(e StatusChangedEvent) {
		if e.Snapshot.Usage != nil && e.Snapshot.Usage.TotalTokens != nil {
			mu.Lock()
			totals = append(totals, *e.Snapshot.Usage.TotalTokens)
			mu.Unlock()
		}

	}, signal.ConnectOptions{Shutdown: signal.Drain})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.HandleMessage(testutil.WithCLIConversation(t.Context()), MessageRequest{Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := observe.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	before := len(totals)
	if !slices.Contains(totals, 42) || slices.Contains(totals, -1) {
		t.Errorf("usage snapshots: %v", totals)
	}
	mu.Unlock()
	if err := m.HandleMessage(testutil.WithCLIConversation(t.Context()), MessageRequest{Text: "again"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(totals) != before {
		t.Fatal("closed status observer called")
	}
}

type contractBlockingClient struct {
	isolatedClient
	entered chan context.Context
}

func (c *contractBlockingClient) Stream(ctx context.Context, _ chatcompletions.Request) (<-chan chatcompletions.Chunk, error) {
	c.entered <- ctx
	ch := make(chan chatcompletions.Chunk)
	go func() { <-ctx.Done(); close(ch) }()
	return ch, nil
}
func TestSupervisorStopCancelsActiveMessage(t *testing.T) {
	deps := isolatedModuleDeps(t)
	client := &contractBlockingClient{entered: make(chan context.Context, 1)}
	contractModels(t, &deps, client)
	m := contractSupervisor(t, deps)
	result := make(chan error, 1)
	go func() {
		result <- m.HandleMessage(testutil.WithCLIConversation(t.Context()), MessageRequest{Text: "hello"})
	}()
	var call context.Context
	select {
	case call = <-client.entered:
	case <-time.After(time.Second):
		t.Fatal("model not started")
	}
	if err := m.HandleMessage(testutil.WithCLIConversation(t.Context()), MessageRequest{Text: "/stop"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-call.Done():
	case <-time.After(time.Second):
		t.Fatal("model not canceled")
	}
	select {
	case <-result:
	case <-time.After(time.Second):
		t.Fatal("message not finished")
	}
	if err := m.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.Done():
	default:
		t.Fatal("supervisor did not stop")
	}
}

func TestAddressedTasksAndStopAreIndependent(t *testing.T) {
	deps := isolatedModuleDeps(t)
	client := &contractBlockingClient{entered: make(chan context.Context, 2)}
	contractModels(t, &deps, client)
	m := contractSupervisor(t, deps)
	base, cancel := context.WithCancel(testutil.WithCLIConversation(t.Context()))
	defer cancel()
	scope := session.Scope{Owner: contextinfo.ActorIdentity{Platform: "cli", ID: "local"}, Platform: "cli", ChatID: "local", ChatType: contextinfo.ChatPrivate}
	create := func() context.Context {
		t.Helper()
		created, err := m.sessions.Create(base, scope, session.CreateRequest{})
		if err != nil || created.Status != operationresult.Success {
			t.Fatal(created, err)
		}
		info, _ := contextinfo.ConversationFromContext(base)
		info.TargetSessionID = created.Data.ID
		return contextinfo.WithConversation(base, info)
	}
	first, second := create(), create()
	start := func(ctx context.Context) (context.Context, chan error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- m.HandleMessage(ctx, MessageRequest{Text: "hello"}) }()
		select {
		case call := <-client.entered:
			return call, done
		case err := <-done:
			t.Fatalf("input exited early: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("model did not start")
		}
		return nil, nil
	}
	firstCall, firstDone := start(first)
	secondCall, secondDone := start(second)
	stop := func(ctx, call context.Context, done chan error) {
		t.Helper()
		if err := m.HandleMessage(ctx, MessageRequest{Text: "/stop"}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-call.Done():
		case <-time.After(time.Second):
			t.Fatal("target not stopped")
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("task did not finish")
		}
	}
	stop(second, secondCall, secondDone)
	if firstCall.Err() != nil {
		t.Fatal("second stop canceled first task")
	}
	stop(first, firstCall, firstDone)
}

func TestSupervisorHookEntrypoints(t *testing.T) {
	m := contractSupervisor(t, isolatedModuleDeps(t))
	var woken bool
	_, err := m.RegisterHooks(Points{
		PlatformMessageReceived: func(_ context.Context, facts Facts, message Message) (PlatformMessageReceivedResult, error) {
			woken = facts.Woken
			return PlatformMessageReceivedResult{Segments: message.Segments, Consume: true}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := contextinfo.WithConversation(t.Context(), contextinfo.Conversation{Source: contextinfo.Source{ChatType: contextinfo.ChatGroup}})
	for _, tc := range []struct {
		text string
		want bool
	}{{"hello", false}, {"wake hello", true}, {"/stop", true}} {
		if err := m.HandleMessage(ctx, MessageRequest{Text: tc.text, TriggerKeywords: []string{"wake"}}); err != nil {
			t.Fatal(err)
		}
		got := woken
		if got != tc.want {
			t.Errorf("wakeup %q=%v", tc.text, got)
		}
	}
	tracked, done, _ := m.StartHookRequest(t.Context(), "", "contract-hook")
	if facts, ok := contextinfo.ExecutionFromContext(tracked); !ok || facts.RequestID == "" {
		t.Fatal("hook request not tracked")
	}
	done()
	select {
	case <-tracked.Done():
	default:
		t.Fatal("finished hook context alive")
	}
}
