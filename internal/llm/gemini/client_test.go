package gemini

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"elbot/internal/llm"
	"elbot/internal/llm/httpclient"
)

func TestCatalogAndIndependentText(t *testing.T) {
	var listRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "secret" {
			t.Error("missing API key")
		}
		switch r.URL.Path {
		case "/v1beta/models":
			listRequests.Add(1)
			if r.URL.Query().Get("pageToken") == "next+page" {
				fmt.Fprint(w, `{"models":[{"name":"models/b","inputTokenLimit":200,"supportedGenerationMethods":["generateContent"]}]}`)
			} else {
				fmt.Fprint(w, `{"models":[{"name":"models/a","inputTokenLimit":100,"supportedGenerationMethods":["generateContent"]},{"name":"models/embedding","supportedGenerationMethods":["embedContent"]}],"nextPageToken":"next+page"}`)
			}
		case "/v1beta/models/a:generateContent":
			var req struct {
				GenerationConfig map[string]int
				Contents         []Content
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Contents) != 1 || req.GenerationConfig["maxOutputTokens"] != 12 || req.GenerationConfig["topK"] != 5 {
				t.Errorf("request: %+v, %v", req, err)
			}
			fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"hidden","thought":true},{"text":"summary"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":0}}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := New(server.URL+"/v1beta", "secret", map[string]any{"generationConfig": map[string]any{"topK": 5}}, nil, httpclient.Options{}, llm.RetryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	models, err := client.ListModelMetadata(t.Context())
	if err != nil || listRequests.Load() != 2 || len(models) != 2 || models[0].ID != "a" || models[1].ID != "b" || models[1].ContextWindow != 200 {
		t.Fatal(models, listRequests.Load(), err)
	}
	result, err := client.GenerateText(t.Context(), llm.TextRequest{Model: "a", Input: "input", Instructions: "summarize", MaxOutputTokens: 12})
	if err != nil || result.Text != "summary" || result.Usage == nil || result.Usage.CacheHitTokens == nil || *result.Usage.CacheHitTokens != 0 || result.Usage.TotalTokens != nil {
		t.Fatal(result, err)
	}
}
