package control

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"elbot/internal/events"
	"elbot/internal/logging"
	"elbot/internal/operationresult"
)

type logStub struct {
	category events.LogCategory
	query    logging.LogQuery
	result   logging.LogQueryResult
	calls    int
}

func (s *logStub) Query(_ context.Context, category events.LogCategory, query logging.LogQuery) (logging.LogQueryResult, error) {
	s.category = category
	s.query = query
	s.calls++
	result := s.result
	if query.Limit > 0 && len(result.Entries) > query.Limit {
		result.Entries = result.Entries[:query.Limit]
	}
	return result, nil
}

func TestQueryLogsReadsCategoryFiles(t *testing.T) {
	for _, item := range []struct{ category, prefix string }{
		{"log", "log"}, {"audit", "audit"}, {"elnis", "elnis"},
	} {
		t.Run(item.category, func(t *testing.T) {
			logs, err := logging.NewManager("info", filepath.Join(t.TempDir(), "db"), 30)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := logs.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})
			now := time.Now()
			data, err := json.Marshal(map[string]any{
				"time": now.Format(time.RFC3339Nano), "category": item.category,
				"level": "INFO", "event": "category_log", "module": "control", "type": "text", "content": "entry",
			})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(logs.LogDir(), item.prefix+"-"+now.Format("2006-01-02")+".log")
			if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			m, _ := testSupervisor(t, SupervisorDeps{Logs: logs})
			result, err := m.QueryLogs(testContext(true), QueryLogsRequest{Category: item.category, Query: logging.LogQuery{Days: 2}})
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != operationresult.Success || len(result.Data.Items) != 1 || result.Data.Items[0].EventName != "category_log" {
				t.Fatalf("category %s did not read its log file: %+v", item.category, result)
			}
		})
	}
}

func TestLogJSONPrecisionAndRawSelection(t *testing.T) {
	provider := &logStub{result: logging.LogQueryResult{Entries: []logging.LogEntry{
		{Type: events.ContentJSON, Content: `{"value":9007199254740993}`, Identity: events.LogIdentity{SessionID: "s", RootRequestID: "r"}, Raw: "raw-json"},
		{Type: events.ContentText, Content: "plain text", Raw: "raw-text"},
	}, DamagedCount: 1, DamagedLines: []string{"damaged"}}}
	m, _ := testSupervisor(t, SupervisorDeps{Logs: provider})
	forbidden, err := m.QueryLogs(testContext(false), QueryLogsRequest{Category: "audit"})
	if err != nil {
		t.Fatal(err)
	}
	requireStatus(t, forbidden, operationresult.Forbidden)
	if provider.calls != 0 {
		t.Fatal("unauthorized read reached log provider")
	}
	result, err := m.QueryLogs(testContext(true), QueryLogsRequest{Category: "audit"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != operationresult.Success || provider.category != events.LogCategoryAudit || len(result.Data.DamagedLines) != 0 || result.Data.Items[0].Raw != "" {
		t.Fatalf("query/result: %+v %+v", provider.query, result)
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `9007199254740993`) || !strings.Contains(string(data), `"root_request_id":"r"`) {
		t.Fatalf("lost JSON value or identity: %s", data)
	}
	result, err = m.QueryLogs(testContext(true), QueryLogsRequest{Category: "log", Query: logging.LogQuery{Raw: true}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != operationresult.Success || result.Data.Items[0].Raw != "raw-json" || len(result.Data.DamagedLines) != 1 {
		t.Fatalf("raw data missing: %+v", result)
	}
	invalid, err := m.QueryLogs(testContext(true), QueryLogsRequest{Category: "../../outside"})
	if err != nil {
		t.Fatal(err)
	}
	requireStatus(t, invalid, operationresult.InvalidArguments)
}

func usageEntry(model, prompt, total string) logging.LogEntry {
	return logging.LogEntry{Type: events.ContentJSON, Time: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC), Identity: events.LogIdentity{SessionID: "s"}, Content: `{"provider":"p","model":"` + model + `","prompt_tokens":` + prompt + `,"completion_tokens":0,"total_tokens":` + total + `,"cache_hit_tokens":0,"elapsed_ms":1}`}
}

func TestUsageSkipsUnknownAndPreservesOverflow(t *testing.T) {
	provider := &logStub{result: logging.LogQueryResult{Entries: []logging.LogEntry{usageEntry("m", "3", "10"), usageEntry("m", "null", "0"), usageEntry("other", "null", "9223372036854775807")}, DamagedCount: 2}}
	m, _ := testSupervisor(t, SupervisorDeps{Logs: provider})
	fields := map[string]string{"event": "wrong"}
	result, err := m.QueryUsage(testContext(true), QueryUsageRequest{Query: logging.LogQuery{Fields: fields}, GroupBy: "model", First: 1, Last: 100000})
	if err != nil {
		t.Fatal(err)
	}
	if fields["event"] != "wrong" || provider.query.Fields["event"] != "llm_usage" || provider.category != events.LogCategoryAudit {
		t.Fatal("usage query mutated input or failed to fix event")
	}
	if result.Status != operationresult.Success || result.Data.Total.Calls != 3 || result.Data.Total.PromptTokens == nil || *result.Data.Total.PromptTokens != 3 || result.Data.Total.TotalTokens != nil || result.Data.DamagedCount != 2 {
		t.Fatalf("totals: %+v", result)
	}
	if result.Data.Total.CompletionTokens == nil || *result.Data.Total.CompletionTokens != 0 {
		t.Fatal("explicit zero became unknown")
	}
	if len(result.Data.Items) != 2 || result.Data.Items[1].PromptTokens != nil || result.Data.Items[0].PromptTokens == nil || *result.Data.Items[0].PromptTokens != 3 || result.Data.Items[0].TotalTokens == nil || *result.Data.Items[0].TotalTokens != 10 {
		t.Fatalf("buckets: %+v", result.Data.Items)
	}
	if result.Data.Items[1].TotalTokens == nil || *result.Data.Items[1].TotalTokens != math.MaxInt64 {
		t.Fatal("maximum valid count was lost")
	}
	selected, err := m.QueryUsage(testContext(true), QueryUsageRequest{GroupBy: "model", First: 1, Last: 1})
	if err != nil {
		t.Fatal(err)
	}
	if selected.Status != operationresult.Success || selected.Data.Total.PromptTokens == nil || *selected.Data.Total.PromptTokens != 3 || selected.Data.Total.Calls != 1 {
		t.Fatalf("selected range: %+v", selected)
	}
	if provider.query.Limit != 1 {
		t.Fatal("single-call range queried more than one entry")
	}
	selected, err = m.QueryUsage(testContext(true), QueryUsageRequest{First: 2, Last: 5, GroupBy: "day"})
	if err != nil || selected.Status != operationresult.Success || selected.Data.Total.Calls != 2 || selected.Data.Total.TotalTokens == nil || *selected.Data.Total.TotalTokens != math.MaxInt64 {
		t.Fatalf("partial range: %+v %v", selected, err)
	}
	selected, err = m.QueryUsage(testContext(true), QueryUsageRequest{First: 4, Last: 5, GroupBy: "day"})
	if err != nil || selected.Status != operationresult.Success || selected.Data.Total.Calls != 0 || len(selected.Data.Items) != 0 {
		t.Fatalf("empty range: %+v %v", selected, err)
	}
}

func TestLogQueriesForwardCallerOptions(t *testing.T) {
	provider := &logStub{}
	m, _ := testSupervisor(t, SupervisorDeps{Logs: provider})
	since := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	until := since.AddDate(0, 0, 7)
	query := logging.LogQuery{Limit: 100001, Days: 90, Since: &since, Until: &until, MinLevel: "warn", Fields: map[string]string{"session_id": "s"}, Events: []string{"chosen-event"}, ContentFields: map[string]string{"model": "m"}, ContentFieldContains: map[string][]string{"tools": {"read"}}, Contains: "record", ContentContains: "content", Raw: true}
	_, err := m.QueryLogs(testContext(true), QueryLogsRequest{Category: "log", Query: query})
	if err != nil {
		t.Fatal(err)
	}
	want := query
	if provider.category != events.LogCategoryLog || !reflect.DeepEqual(provider.query, want) {
		t.Fatalf("log query options changed: %+v", provider.query)
	}
	_, err = m.QueryUsage(testContext(true), QueryUsageRequest{Query: query, GroupBy: "session", First: 100000, Last: 100001})
	if err != nil {
		t.Fatal(err)
	}
	want.Fields = map[string]string{"session_id": "s", "event": "llm_usage"}
	want.Events = nil
	if !reflect.DeepEqual(provider.query, want) || len(query.Fields) != 1 {
		t.Fatalf("usage query options changed: %+v", provider.query)
	}
}
