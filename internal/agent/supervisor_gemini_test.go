package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"elbot/internal/config"
	"elbot/internal/llm"
	api "elbot/internal/llm/gemini"
	"elbot/internal/modelmgr"
	"elbot/internal/storage"
	"elbot/internal/testutil"
)

func TestGeminiNativeToolTranscript(t *testing.T) {
	for _, text := range []string{"summary", ""} {
		name := "body"
		if text == "" {
			name = "fallback"
		}
		t.Run(name, func(t *testing.T) { verifyGeminiNativeToolTranscript(t, text) })
	}
}

func verifyGeminiNativeToolTranscript(t *testing.T, summaryText string) {
	t.Helper()
	deps := isolatedModuleDeps(t)
	args := contractReadFile(t)
	missingMedia := "media:" + strings.Repeat("0", 64)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/m:streamGenerateContent" || r.URL.Query().Get("alt") != "sse" || r.Header.Get("x-goog-api-key") != "secret" {
			t.Errorf("unexpected Gemini request: %s", r.URL)
		}
		var req struct {
			Contents          []api.Content
			Tools             json.RawMessage
			SystemInstruction json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad request", 400)
			return
		}
		calls := requests.Add(1)
		flat, _ := json.Marshal(req.Contents)
		if (len(req.Tools) == 0) != (calls == 4) {
			t.Errorf("request %d tools = %s", calls, req.Tools)
		}
		if strings.Contains(string(req.SystemInstruction), "请根据已有结果总结当前进度") != (calls == 4) {
			t.Errorf("request %d unexpected instructions: %s", calls, req.SystemInstruction)
		}
		if calls > 1 {
			var checked bool
			for i, content := range req.Contents {
				if content.Role != "model" || len(content.Parts) != 3 || !strings.Contains(string(content.Parts[1]), `"thoughtSignature":"first-signature"`) {
					continue
				}
				checked = true
				if !strings.Contains(string(content.Parts[0]), `"text":"before"`) || !strings.Contains(string(content.Parts[2]), `"name":"read_file"`) {
					t.Errorf("ordered Parts lost: %s", content.Parts)
				}
				results := req.Contents[i+1].Parts
				if len(results) != 2 || !strings.Contains(string(results[0]), `"id":"wire-first"`) || strings.Contains(string(results[1]), `"id"`) {
					t.Errorf("unexpected result grouping or IDs: %s", results)
				}
			}
			if !checked {
				t.Errorf("request %d lost original signed message: %s", calls, flat)
			}
		}
		if calls > 2 && (!strings.Contains(string(flat), "next-signature") || !strings.Contains(string(flat), "not found or unavailable")) {
			t.Errorf("request %d lost signed call or the missing media result: %s", calls, flat)
		}
		if strings.Contains(string(flat), "must-not-replay") {
			t.Errorf("request %d replayed a disabled call: %s", calls, flat)
		}
		if calls == 6 && !strings.Contains(string(flat), `"thoughtSignature":"final-signature"`) {
			t.Errorf("next turn lost signed final text: %s", flat)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(parts, finish string) {
			fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":%s},\"finishReason\":%q}]}\n\n", parts, finish)
		}
		switch calls {
		case 1:
			send(`[{"text":"before"}]`, "")
			send(fmt.Sprintf(`[{"functionCall":{"id":"wire-first","name":"read_file","args":%s},"thoughtSignature":"first-signature"},{"functionCall":{"name":"read_file","args":%s}}]`, args, args), "STOP")
		case 2:
			send(fmt.Sprintf(`[{"functionCall":{"id":"wire-next","name":"view_image","args":{"media":%q}},"thoughtSignature":"next-signature"}]`, missingMedia), "STOP")
		case 3:
			send(fmt.Sprintf(`[{"functionCall":{"id":"wire-skipped","name":"read_file","args":%s},"thoughtSignature":"skipped-signature"}]`, args), "STOP")
		case 4:
			send(fmt.Sprintf(`[{"text":%q},{"functionCall":{"id":"must-not-replay","args":"intentionally not decoded"}}]`, summaryText), api.FinishUnexpectedToolCall)
		default:
			send(`[{"text":"plain "}]`, "")
			send(`[{"text":"answer"},{"text":"","thoughtSignature":"final-signature"}]`, "STOP")
		}
	}))
	defer server.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"p": {BaseURL: server.URL + "/v1beta", APIKey: "secret", APIMode: "gemini", Models: []string{"m"}}}, ModeModels: map[string]config.ModelSelection{"work": {Provider: "p", Model: "m"}}, LLMRequest: config.LLMRequestConfig{FirstChunkTimeoutSeconds: 10, StreamIdleTimeoutSeconds: 10}}
	if issues := cfg.ValidateProviders(); len(issues) != 0 {
		t.Fatal(issues)
	}
	models, err := modelmgr.NewModelManager(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = models.Close(context.Background()) })
	deps.Models = models
	m := contractSupervisor(t, deps)
	ctx := testutil.WithCLIConversation(t.Context())
	for _, text := range []string{"@tool:read_file @tool:view_image hello", "continue", "continue again"} {
		if err := m.HandleMessage(ctx, MessageRequest{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	if calls := requests.Load(); calls != 6 {
		t.Fatalf("requests = %d, want 6", calls)
	}
	rows, err := deps.Store.ListSessions(t.Context(), storage.ListSessionsRequest{IncludeAllPlatforms: true, Limit: 10})
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	messages, err := deps.Store.ListSessionMessages(t.Context(), rows[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	wantSummary := summaryText
	if wantSummary == "" {
		wantSummary = "工具调用轮次已达到上限，当前流程已停止。"
	}
	var batches, summaries int
	for _, message := range messages {
		if len(message.ToolCalls) != 0 {
			batches++
		}
		if message.Content == wantSummary {
			summaries++
		}
		if message.Role == llm.RoleAssistant {
			ids = append(ids, message.ID)
		}
	}
	saved, err := deps.Store.LoadMessageNativeContent(t.Context(), llm.APITypeGemini, ids)
	if err != nil || len(saved) != 5 || batches != 3 || summaries != 1 {
		t.Fatalf("native content=%v, batches=%d, summaries=%d, err=%v", saved, batches, summaries, err)
	}
}
