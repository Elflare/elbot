// 验证插件运行时、工具审计和规范化输出行为。

package runtime

import toolshare "elbot/internal/tool/share"

import (
	"bufio"
	"context"
	"elbot/internal/operationresult"
	"elbot/internal/processenv"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"elbot/internal/delivery"
	"elbot/internal/events"
	"elbot/internal/hook/share"
	"elbot/internal/llm"
	"elbot/internal/security"
	"elbot/internal/signal"
	tool "elbot/internal/tool/registry"
)

type auditTestTool struct{ err error }

func registerHookTestTool(registry *tool.Registry, candidate interface {
	Info() toolshare.Info
	PrepareCall(context.Context, toolshare.CallRequest) (operationresult.Result[*toolshare.PreparedCall], error)
}) error {
	info := candidate.Info()
	info.Description = info.Name
	_, err := registry.RegisterTools(context.Background(), toolshare.SourceBuiltin, toolshare.ToolRegistrationScope{}, []toolshare.ToolDefinition{{Definition: info, Parameters: map[string]any{"type": "object", "properties": map[string]any{}}, Prepare: candidate.PrepareCall}})
	return err
}

func (auditTestTool) Name() string { return "audit_test" }
func (auditTestTool) Info() toolshare.Info {
	return toolshare.Info{Name: "audit_test", Risk: toolshare.RiskLow}
}
func (auditTestTool) Schema() llm.ToolSchema { return llm.ToolSchema{Name: "audit_test"} }
func (a auditTestTool) PrepareCall(ctx context.Context, req toolshare.CallRequest) (operationresult.Result[*toolshare.PreparedCall], error) {
	return operationresult.Result[*toolshare.PreparedCall]{Status: operationresult.Success, Data: toolshare.NewPreparedCall(req, toolshare.RiskAssessment{Level: a.Info().Risk}, nil, func(ctx context.Context) (operationresult.Result[*toolshare.Result], string, error) {
		if a.err != nil {
			return operationresult.Result[*toolshare.Result]{}, a.err.Error(), a.err
		}
		return operationresult.Result[*toolshare.Result]{Status: operationresult.Success, Data: nil}, "tool completed", nil
	})}, nil
}

func TestPluginToolAuditOutcome(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		level  slog.Level
		status string
	}{
		{"success", nil, slog.LevelInfo, "succeeded"}, {"failure", errors.New("failed"), slog.LevelWarn, "failed"},
		{"canceled", fmt.Errorf("wrapped: %w", context.Canceled), slog.LevelInfo, "canceled"}, {"timeout", context.DeadlineExceeded, slog.LevelWarn, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var records []events.LogRecord
			connection, err := events.LogSubmitted.Observe(func(_ context.Context, record events.LogRecord) {
				if record.EventName == "hook_tool_call_completed" {
					records = append(records, record)
				}

			}, signal.ConnectOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Disconnect()
			registry := tool.NewRegistry(security.DefaultPermission())
			if err := registerHookTestTool(registry, auditTestTool{err: tc.err}); err != nil {
				t.Fatal(err)
			}
			worker := newWorker(&Manager{rootCtx: context.Background(), opts: Options{Log: testLog, Notify: testNotify, Tools: testTools{registry}}}, share.RuntimeConfig{ID: "plugin", EventTimeoutSeconds: 10, Tools: share.RuntimeToolsConfig{BackgroundAllow: []string{"audit_test"}}})
			_, err = worker.callTool(json.RawMessage(`{"name":"audit_test","arguments":{},"background":true,"target":{"platform":"cli"}}`))
			if !errors.Is(err, tc.err) {
				t.Fatalf("business error changed: %v", err)
			}
			if len(records) != 1 || records[0].EventName != "hook_tool_call_completed" || records[0].Category != events.LogCategoryAudit || records[0].Level != tc.level {
				t.Fatalf("records: %+v", records)
			}
			fields := map[string]any{}
			if err := json.Unmarshal([]byte(records[0].Content), &fields); err != nil {
				t.Fatal(err)
			}
			if fields["source"] != "plugin" || records[0].ResultStatus.String() != tc.status || (tc.err != nil && fields["result"] != tc.err.Error()) {
				t.Fatal(fields)
			}
		})
	}
}

func TestHookRuntimeHelperProcess(t *testing.T) {
	marker := -1
	for i := 0; i+1 < len(os.Args); i++ {
		if os.Args[i] == "--" && os.Args[i+1] == "hook-runtime-helper" {
			marker = i + 2
			break
		}
	}
	if marker == -1 {
		return
	}
	if !reflect.DeepEqual(os.Args[marker:], runtimeHelperArgs) {
		os.Exit(3)
	}
	reader := bufio.NewReader(os.Stdin)
	hookID := ""
	for eventCount := 0; ; {
		line, err := reader.ReadString('\n')
		if err != nil {
			os.Exit(0)
		}
		var frame map[string]any
		if json.Unmarshal([]byte(line), &frame) != nil {
			os.Exit(2)
		}
		if frame["type"] == "event" {
			if frame["method"] == "event.cancel" && hookID == "cancel-aware" {
				continue
			}
			continue
		}
		id, _ := frame["id"].(string)
		method, _ := frame["method"].(string)
		switch method {
		case "system.init":
			hookID = helperHookID(frame)
			if hookID == "env" && os.Getenv("ELBOT_WORKER_HOOK_ENV_TEST") != "from-dotenv" {
				writeHelperError(id, "worker environment is missing")
				continue
			}
			writeHelperResponse(id, map[string]any{})
			if hookID == "blocked-log" {
				fmt.Fprintln(os.Stdout, `{"type":"event","method":"hook.log","params":{"message":"hold reader"}}`)
			}
		case "event.handle":
			if helperActor(frame) == (share.ActorContext{Platform: "test", ID: "cancel"}) {
				continue
			}
			eventCount++
			if helperActor(frame) == (share.ActorContext{Platform: "test", ID: "media"}) {
				fmt.Fprintln(os.Stdout, `{"type":"request","id":"plugin:media","method":"media.import","params":{"base64":"aGVsbG8=","name":"hello.png","mime_type":"image/png"}}`)
				line, err := reader.ReadString('\n')
				var response struct {
					OK     bool `json:"ok"`
					Result struct {
						MediaID string `json:"media"`
					} `json:"result"`
				}
				if err != nil || json.Unmarshal([]byte(line), &response) != nil || !response.OK {
					os.Exit(12)
				}
				writeHelperResponse(id, map[string]any{"status": "completed", "message": map[string]any{"segments": []map[string]any{{"type": "image", "media": response.Result.MediaID}}}, "outputs": []map[string]any{{"kind": "image", "media": response.Result.MediaID}}})
				continue
			}
			if helperActor(frame) == (share.ActorContext{Platform: "test", ID: "output"}) {
				writeHelperResponse(id, map[string]any{"status": "completed", "outputs": []map[string]any{{"kind": "image", "base64": "aGVsbG8=", "name": "hello.png"}}, "target": map[string]any{"platform": "qqonebot", "chat_type": "group", "id": "42"}, "timing": "after_assistant"})
			} else if helperActor(frame) == (share.ActorContext{Platform: "test", ID: "message"}) {
				writeHelperResponse(id, map[string]any{"status": "completed", "message": map[string]any{"segments": []map[string]any{
					{"type": "text", "text": "截图完成"},
					{"type": "image", "base64": "aGVsbG8=", "mime_type": "image/png"},
				}}})
			} else if eventCount == 1 {
				writeHelperResponse(id, map[string]any{"status": "waiting", "conversation_id": "demo", "expires_at": time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339Nano)})
			} else if helperActor(frame) == (share.ActorContext{Platform: "test", ID: "defaults"}) {
				writeHelperResponse(id, map[string]any{"status": "completed"})
			} else {
				writeHelperResponse(id, map[string]any{"status": "completed", "pass_through": true})
			}
		case "system.shutdown":
			if hookID == "slow-shutdown" {
				time.Sleep(200 * time.Millisecond)
			}
			writeHelperResponse(id, map[string]any{})
			os.Exit(0)
		default:
			writeHelperError(id, "unknown method")
		}
	}
}

func helperHookID(value map[string]any) string {
	params, _ := value["params"].(map[string]any)
	hookValue, _ := params["hook"].(map[string]any)
	id, _ := hookValue["id"].(string)
	return id
}

func TestManagerBuildsCanonicalRuntimeOutputs(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config := share.RuntimeConfig{Mode: share.RuntimeModePersistent, Command: runtimeHelperCommand(), Cwd: ".", StartupTimeoutSeconds: 2, ShutdownTimeoutSeconds: 2, EventTimeoutSeconds: 2, MaxWaitSeconds: 30, Restart: share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1}, ID: "demo", Dir: t.TempDir()}
	if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	t.Cleanup(func() { manager.Close(context.Background()) })
	waitForStatus(t, manager, "demo", StatusReady)
	event := share.Event{Actor: share.ActorContext{Platform: "test", ID: "output"}}
	got, err := manager.Handle(context.Background(), "demo", event, share.Control{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Outputs) != 1 || string(got.Outputs[0].Source.Data) != "hello" || got.Outputs[0].Target.ChatType != "group" || got.Outputs[0].Target.ChatID != "42" || got.Outputs[0].Target.Platform != "qqonebot" || delivery.DeliveryTiming(got.Outputs[0]) != delivery.DeliveryAfterAssistant {
		t.Fatalf("outputs = %#v", got.Outputs)
	}
}

func TestManagerBuildsCanonicalRuntimeMessageSegments(t *testing.T) {
	manager, _, _, _ := testMediaRuntime(t)
	config := share.RuntimeConfig{Mode: share.RuntimeModePersistent, Command: runtimeHelperCommand(), Cwd: ".", StartupTimeoutSeconds: 2, ShutdownTimeoutSeconds: 2, EventTimeoutSeconds: 2, MaxWaitSeconds: 30, Restart: share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1}, ID: "demo", Dir: t.TempDir()}
	if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	t.Cleanup(func() { manager.Close(context.Background()) })
	waitForStatus(t, manager, "demo", StatusReady)
	event := share.Event{
		Point:   share.PointToolCallCompleted,
		Actor:   share.ActorContext{Platform: "test", ID: "message"},
		Message: share.MessagePayload{Role: "tool"},
		Tool:    share.ToolPayload{Name: "screenshot", Result: operationresult.Result[string]{Status: operationresult.Success}},
	}
	got, err := manager.Handle(context.Background(), "demo", event, share.Control{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Message.Segments) != 2 || got.Message.Segments[1].MediaID == "" || got.Message.Segments[1].URL != "" || got.Tool.Result.Data != "截图完成" {
		t.Fatalf("event = %#v", got)
	}
}

func TestWorkerMediaRejectionUsesProtocolError(t *testing.T) {
	manager, _, dir, _ := testMediaRuntime(t)
	worker := newWorker(manager, share.RuntimeConfig{ID: "media", Dir: dir, EventTimeoutSeconds: 2})
	var response frame
	worker.stdin = protocolTestWriter{write: func(data []byte) error {
		return json.Unmarshal(data, &response)
	}}
	worker.handlePluginRequest(frame{ID: "plugin:media", Method: "media.import", Params: json.RawMessage(`{}`)})
	if response.OK == nil || *response.OK || response.Error != "media.import requires exactly one of url, path or base64" || len(response.Result) != 0 {
		t.Fatalf("response = %+v", response)
	}
}

func TestManagerWorkersUseConfiguredProcessEnvironment(t *testing.T) {
	for _, mode := range []share.RuntimeMode{share.RuntimeModePersistent, share.RuntimeModeTransient} {
		t.Run(string(mode), func(t *testing.T) {
			baseEnv := processenv.New(os.Environ()).Fill(map[string]string{"ELBOT_WORKER_HOOK_ENV_TEST": "from-manager"})
			manager, err := NewManager(Options{Log: testLog, Notify: testNotify,
				SharedDir: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			config := share.RuntimeConfig{
				Mode:                   mode,
				Command:                runtimeHelperCommand(),
				Cwd:                    ".",
				StartupTimeoutSeconds:  2,
				ShutdownTimeoutSeconds: 2,
				EventTimeoutSeconds:    2,
				MaxWaitSeconds:         30,
				Restart:                share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1},
				ID:                     "env",
				Dir:                    t.TempDir(),
				ProcessEnv:             baseEnv.Overlay(map[string]string{"ELBOT_WORKER_HOOK_ENV_TEST": "from-dotenv"}),
			}
			if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
				t.Fatalf("ReplacePlugin: %v", err)
			}
			t.Cleanup(func() { manager.Close(context.Background()) })
			if mode == share.RuntimeModePersistent {
				waitForStatus(t, manager, "env", StatusReady)
				return
			}
			event := share.Event{Chat: share.ChatContext{Platform: "test", ChatType: "private", ID: "env"}, Actor: share.ActorContext{ID: "env"}}
			if _, err := manager.Handle(context.Background(), "env", event, share.Control{}); err != nil {
				t.Fatalf("Handle: %v", err)
			}
		})
	}
}

type discardWriteCloser struct{}

func (discardWriteCloser) Write(data []byte) (int, error) { return len(data), nil }
func (discardWriteCloser) Close() error                   { return nil }

func TestWorkerRejectsOversizedInputFrame(t *testing.T) {
	w := &worker{stdin: discardWriteCloser{}}
	err := w.write(t.Context(), frame{Type: "request", Error: strings.Repeat("x", share.MaxProtocolFrameBytes)})
	if err == nil || !strings.Contains(err.Error(), "stdin frame exceeds 16 MiB limit") {
		t.Fatalf("err = %v", err)
	}
}

func helperActor(value map[string]any) share.ActorContext {
	params, _ := value["params"].(map[string]any)
	event, _ := params["event"].(map[string]any)
	actor, _ := event["actor"].(map[string]any)
	platform, _ := actor["platform"].(string)
	id, _ := actor["id"].(string)
	return share.ActorContext{Platform: platform, ID: id}
}

func writeHelperResponse(id string, result any) {
	data, _ := json.Marshal(map[string]any{"type": "response", "id": id, "ok": true, "result": result})
	fmt.Fprintln(os.Stdout, string(data))
}

func writeHelperError(id, message string) {
	data, _ := json.Marshal(map[string]any{"type": "response", "id": id, "ok": false, "error": message})
	fmt.Fprintln(os.Stdout, string(data))
}

func TestManagerRoutesWaitingConversation(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config := share.RuntimeConfig{
		Mode:                   share.RuntimeModePersistent,
		Command:                runtimeHelperCommand(),
		Cwd:                    ".",
		StartupTimeoutSeconds:  2,
		ShutdownTimeoutSeconds: 2,
		EventTimeoutSeconds:    2,
		MaxWaitSeconds:         30,
		Restart:                share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1},
		ID:                     "demo",
		Dir:                    t.TempDir(),
	}
	if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	t.Cleanup(func() { manager.Close(context.Background()) })
	waitForStatus(t, manager, "demo", StatusReady)
	event := share.Event{Chat: share.ChatContext{Platform: "test", ChatType: "private", ID: "1"}, Actor: share.ActorContext{ID: "1"}}
	observed, finished := 0, 0
	observe := func(ctx context.Context, name string) (context.Context, func(), error) {
		if name != "demo" {
			t.Fatalf("observed worker = %q", name)
		}
		observed++
		return ctx, func() { finished++ }, nil
	}
	if _, routed, err := manager.Route(context.Background(), event, observe); err != nil || routed || observed != 0 {
		t.Fatalf("unmatched route registered a request: routed=%v observed=%d err=%v", routed, observed, err)
	}
	if _, err := manager.Handle(context.Background(), "demo", event, share.Control{Consume: true, StopPropagation: true}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	updated, handled, err := manager.Route(context.Background(), event, observe)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if observed != 1 || finished != 1 {
		t.Fatal("continuation lifetime=/ outcome=", observed, finished)
	}
	if !handled || len(updated.Outputs) != 0 || updated.Control.Consume || updated.Control.StopPropagation {
		t.Fatalf("Route = handled=%v event=%#v", handled, updated)
	}
	updated, handled, err = manager.Route(context.Background(), event, observe)
	if err != nil {
		t.Fatalf("Route after completion: %v", err)
	}
	if handled || len(updated.Outputs) != 0 || observed != 1 || finished != 1 {
		t.Fatalf("Route after completion = handled=%v event=%#v", handled, updated)
	}
	if _, err := manager.Stop(context.Background(), "demo"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestManagerReclaimsTransientWorkerAfterPassThrough(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config := share.RuntimeConfig{
		Mode:                   share.RuntimeModeTransient,
		Command:                runtimeHelperCommand(),
		Cwd:                    ".",
		StartupTimeoutSeconds:  2,
		ShutdownTimeoutSeconds: 2,
		EventTimeoutSeconds:    2,
		MaxWaitSeconds:         30,
		Restart:                share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1},
		ID:                     "demo",
		Dir:                    t.TempDir(),
	}
	if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	t.Cleanup(func() { manager.Close(context.Background()) })
	event := share.Event{Chat: share.ChatContext{Platform: "test", ChatType: "private", ID: "transient"}, Actor: share.ActorContext{ID: "transient"}}
	if _, err := manager.Handle(context.Background(), "demo", event, share.Control{Consume: true, StopPropagation: true}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	manager.mu.RLock()
	active := len(manager.transient)
	manager.mu.RUnlock()
	if active != 1 || !manager.HasLease(event) {
		t.Fatalf("transient worker = %d leased=%v, want one leased worker", active, manager.HasLease(event))
	}
	updated, routed, err := manager.Route(context.Background(), event, nil)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if !routed || updated.Control.Consume || updated.Control.StopPropagation {
		t.Fatalf("Route = routed=%v control=%#v", routed, updated.Control)
	}
	manager.mu.RLock()
	active = len(manager.transient)
	manager.mu.RUnlock()
	if active != 0 || manager.HasLease(event) {
		t.Fatalf("transient worker = %d leased=%v after completion", active, manager.HasLease(event))
	}
}

func TestManagerStopReclaimsTransientWorkers(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config := share.RuntimeConfig{
		Mode:                   share.RuntimeModeTransient,
		Command:                runtimeHelperCommand(),
		Cwd:                    ".",
		StartupTimeoutSeconds:  2,
		ShutdownTimeoutSeconds: 2,
		EventTimeoutSeconds:    2,
		MaxWaitSeconds:         30,
		Restart:                share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1},
		ID:                     "demo",
		Dir:                    t.TempDir(),
	}
	if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	t.Cleanup(func() { manager.Close(context.Background()) })
	event := share.Event{Chat: share.ChatContext{Platform: "test", ChatType: "private", ID: "stop"}, Actor: share.ActorContext{ID: "stop"}}
	if _, err := manager.Handle(context.Background(), "demo", event, share.Control{}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if _, err := manager.Stop(context.Background(), "demo"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	manager.mu.RLock()
	active := len(manager.transient)
	manager.mu.RUnlock()
	if active != 0 || manager.HasLease(event) {
		t.Fatalf("transient worker = %d leased=%v after stop", active, manager.HasLease(event))
	}
}

func TestManagerRouteUsesConfiguredDefaults(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config := share.RuntimeConfig{
		Mode:                   share.RuntimeModePersistent,
		Command:                runtimeHelperCommand(),
		Cwd:                    ".",
		StartupTimeoutSeconds:  2,
		ShutdownTimeoutSeconds: 2,
		EventTimeoutSeconds:    2,
		MaxWaitSeconds:         30,
		Restart:                share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1},
		ID:                     "demo",
		Dir:                    t.TempDir(),
	}
	if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	t.Cleanup(func() { manager.Close(context.Background()) })
	waitForStatus(t, manager, "demo", StatusReady)
	event := share.Event{Chat: share.ChatContext{Platform: "test", ChatType: "private", ID: "defaults"}, Actor: share.ActorContext{Platform: "test", ID: "defaults"}}
	defaults := share.Control{Consume: true, StopPropagation: false}
	if _, err := manager.Handle(context.Background(), "demo", event, defaults); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	updated, routed, err := manager.Route(context.Background(), event, nil)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if !routed || !updated.Control.Consume || updated.Control.StopPropagation {
		t.Fatalf("Route = routed=%v control=%#v", routed, updated.Control)
	}
}

func TestManagerHandleSkipsReleasedWaitingOwner(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	event := share.Event{Metadata: map[string]any{skipHookIDMetadataKey: "demo"}}
	updated, err := manager.Handle(context.Background(), "demo", event, share.Control{})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if updated.Metadata[skipHookIDMetadataKey] != "demo" {
		t.Fatalf("metadata = %#v", updated.Metadata)
	}
}

func TestManagerBlockedWaitingConversationFallsThrough(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config := share.RuntimeConfig{
		Mode:                   share.RuntimeModePersistent,
		Command:                runtimeHelperCommand(),
		Cwd:                    ".",
		StartupTimeoutSeconds:  2,
		ShutdownTimeoutSeconds: 2,
		EventTimeoutSeconds:    2,
		MaxWaitSeconds:         30,
		Restart:                share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1},
		ID:                     "demo",
		Dir:                    t.TempDir(),
	}
	if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	t.Cleanup(func() { manager.Close(context.Background()) })
	waitForStatus(t, manager, "demo", StatusReady)
	event := share.Event{Chat: share.ChatContext{Platform: "qqonebot", ChatType: "group", ID: "123"}, Actor: share.ActorContext{ID: "1"}}
	policy, err := share.NewBlockPolicy(nil, map[string][]string{"qqonebot": {"123"}}, nil)
	if err != nil {
		t.Fatalf("NewBlockPolicy: %v", err)
	}
	manager.worker("demo").config.Block = policy
	if _, err := manager.Handle(context.Background(), "demo", event, share.Control{}); err != nil {
		t.Fatalf("blocked Handle: %v", err)
	}
	if manager.HasLease(event) {
		t.Fatal("blocked Handle created a waiting lease")
	}
	manager.worker("demo").config.Block = share.BlockPolicy{}
	if _, err := manager.Handle(context.Background(), "demo", event, share.Control{}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	manager.worker("demo").config.Block = policy
	updated, handled, err := manager.Route(context.Background(), event, nil)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if handled || len(updated.Outputs) != 0 || manager.HasLease(event) {
		t.Fatalf("blocked route = handled=%v event=%#v leased=%v", handled, updated, manager.HasLease(event))
	}
}

var runtimeHelperArgs = []string{"space arg", "", `C:\hook dir\`, `"quoted"`}

func TestWorkerRequestCancellationSendsEventCancelAndKeepsWorkerReady(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config := share.RuntimeConfig{Mode: share.RuntimeModePersistent, Command: runtimeHelperCommand(), Cwd: ".", StartupTimeoutSeconds: 2, ShutdownTimeoutSeconds: 2, EventTimeoutSeconds: 5, MaxWaitSeconds: 30, Restart: share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1}, ID: "cancel-aware", Dir: t.TempDir()}
	if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	t.Cleanup(func() { manager.Close(context.Background()) })
	waitForStatus(t, manager, config.ID, StatusReady)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := manager.Handle(ctx, config.ID, share.Event{Chat: share.ChatContext{ID: "cancel-me"}, Actor: share.ActorContext{Platform: "test", ID: "cancel"}}, share.Control{})
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Handle error = %v, want context canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Worker invocation did not cancel")
	}
	waitForStatus(t, manager, config.ID, StatusReady)
	if _, err := manager.Handle(context.Background(), config.ID, share.Event{Actor: share.ActorContext{Platform: "test", ID: "defaults"}}, share.Control{}); err != nil {
		t.Fatalf("Worker was not reusable after cancellation: %v", err)
	}
}

func runtimeHelperCommand() []string {
	return append([]string{os.Args[0], "-test.run=TestHookRuntimeHelperProcess", "--", "hook-runtime-helper"}, runtimeHelperArgs...)
}

func waitForStatus(t *testing.T, manager *Manager, id string, wanted Status) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, info := range manager.List() {
			if info.ID == id && info.Status == string(wanted) {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("hook %q did not reach %s: %#v", id, wanted, manager.List())
}

func TestHookReloadRequestWaitsForActiveHandle(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	committed := make(chan struct{})
	manager.SetPluginReloadPreparer(func(id string) (func() error, error) {
		if id != "demo" {
			t.Fatalf("reload id = %q, want demo", id)
		}
		return func() error {
			close(committed)
			return nil
		}, nil
	})
	worker := newWorker(manager, share.RuntimeConfig{ID: "demo"})
	worker.status = StatusRunning
	worker.active = 1
	result, err := worker.pluginRequest(frame{Method: "hooks.reload", Params: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("pluginRequest: %v", err)
	}
	if scheduled, _ := result.(map[string]any)["scheduled"].(bool); !scheduled {
		t.Fatalf("result = %#v", result)
	}
	worker.armReload()
	select {
	case <-committed:
		t.Fatal("reload committed before active handle finished")
	case <-time.After(20 * time.Millisecond):
	}
	worker.finishHandle()
	select {
	case <-committed:
	case <-time.After(time.Second):
		t.Fatal("reload was not committed after active handle finished")
	}
}

func TestManagerReplacePluginKeepsOtherWorker(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config := func(id string) share.RuntimeConfig {
		return share.RuntimeConfig{
			Mode:                   share.RuntimeModePersistent,
			Command:                runtimeHelperCommand(),
			Cwd:                    ".",
			StartupTimeoutSeconds:  2,
			ShutdownTimeoutSeconds: 2,
			EventTimeoutSeconds:    2,
			MaxWaitSeconds:         30,
			Restart:                share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1},
			ID:                     id,
			Dir:                    t.TempDir(),
		}
	}
	demo := config("demo")
	other := config("other")
	for _, cfg := range []share.RuntimeConfig{demo, other} {
		if err := manager.ReplacePlugin(cfg.ID, &cfg, func() {}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { manager.Close(context.Background()) })
	waitForStatus(t, manager, "demo", StatusReady)
	waitForStatus(t, manager, "other", StatusReady)
	oldDemo := manager.worker("demo")
	oldOther := manager.worker("other")
	moved := demo
	moved.Dir = t.TempDir()
	if err := manager.ValidatePlugin(moved); err == nil {
		t.Fatal("expected self reload to reject a plugin path change")
	}
	if err := manager.ReplacePlugin(demo.ID, &demo, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	if manager.worker("demo") == oldDemo {
		t.Fatal("demo worker was not replaced")
	}
	if manager.worker("other") != oldOther {
		t.Fatal("other worker was replaced")
	}
}

func TestManagerCloseRejectsNewStartsAndIsIdempotent(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := manager.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := manager.ReplacePlugin("demo", nil, func() {}); !errors.Is(err, share.ErrClosed) {
		t.Fatalf("ReplacePlugin after Close = %v, want share.ErrClosed", err)
	}
	if result, err := manager.Start("missing"); err != nil || result.Status != operationresult.Unavailable {
		t.Fatalf("Start after Close = %+v, %v", result, err)
	}
}

func TestManagerCloseCallerDeadlinePreservesWorkerShutdown(t *testing.T) {
	manager, err := NewManager(Options{Log: testLog, Notify: testNotify, SharedDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config := share.RuntimeConfig{
		Mode:                   share.RuntimeModePersistent,
		Command:                runtimeHelperCommand(),
		Cwd:                    ".",
		StartupTimeoutSeconds:  2,
		ShutdownTimeoutSeconds: 2,
		EventTimeoutSeconds:    2,
		MaxWaitSeconds:         30,
		Restart:                share.RuntimeRestartConfig{Strategy: "never", InitialDelaySeconds: 1, MaxDelaySeconds: 1},
		ID:                     "slow-shutdown",
		Dir:                    t.TempDir(),
	}
	if err := manager.ReplacePlugin(config.ID, &config, func() {}); err != nil {
		t.Fatalf("ReplacePlugin: %v", err)
	}
	waitForStatus(t, manager, config.ID, StatusReady)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := manager.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close = %v, want deadline exceeded", err)
	}
	if err := manager.Close(context.Background()); err != nil {
		t.Fatalf("eventual Close: %v", err)
	}
}
