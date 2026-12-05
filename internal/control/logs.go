package control

import (
	"context"
	"elbot/internal/operationresult"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"elbot/internal/events"
	"elbot/internal/logging"
)

func (m *Supervisor) QueryLogs(ctx context.Context, req QueryLogsRequest) (operationresult.Result[QueryLogsResult], error) {
	result := QueryLogsResult{Items: []LogData{}, DamagedLines: []string{}}
	authorized, err := authorize(ctx, true)
	if err != nil || authorized.Status != operationresult.Success {
		return operationresult.Result[QueryLogsResult]{Status: authorized.Status, Message: authorized.Message}, err
	}
	category := events.ParseLogCategory(req.Category)
	if category == 0 {
		return operationresult.Result[QueryLogsResult]{Status: operationresult.InvalidArguments, Message: "category 必须是 log、audit 或 elnis"}, nil
	}
	listed, err := m.deps.Logs.Query(ctx, category, req.Query)
	if err != nil {
		return operationresult.Result[QueryLogsResult]{}, err
	}
	result.DamagedCount = listed.DamagedCount
	if req.Query.Raw {
		result.DamagedLines = append(result.DamagedLines, listed.DamagedLines...)
	}
	for _, entry := range listed.Entries {
		content := json.RawMessage(entry.Content)
		if entry.Type != events.ContentJSON {
			content, _ = json.Marshal(entry.Content)
		}
		item := LogData{Time: entry.Time, Category: entry.Category, Level: entry.Level, EventName: entry.EventName, Module: entry.Module, Type: entry.Type, Content: content,
			Identity: LogIdentityData{SessionID: entry.Identity.SessionID, RunID: entry.Identity.RunID, Attempt: entry.Identity.Attempt, RequestID: entry.Identity.RequestID, RootRequestID: entry.Identity.RootRequestID}, ResultStatus: entry.ResultStatus}
		if req.Query.Raw {
			item.Raw = entry.Raw
		}
		result.Items = append(result.Items, item)
	}
	return operationresult.Result[QueryLogsResult]{Status: operationresult.Success, Data: result}, nil
}

func (m *Supervisor) QueryUsage(ctx context.Context, req QueryUsageRequest) (operationresult.Result[QueryUsageResult], error) {
	result := QueryUsageResult{Items: []UsageBucket{}}
	authorized, err := authorize(ctx, true)
	if err != nil || authorized.Status != operationresult.Success {
		return operationresult.Result[QueryUsageResult]{Status: authorized.Status, Message: authorized.Message}, err
	}
	if !slices.Contains([]string{"model", "day", "session"}, req.GroupBy) {
		return operationresult.Result[QueryUsageResult]{Status: operationresult.InvalidArguments, Message: "group_by 必须是 model、day 或 session"}, nil
	}
	if req.First < 1 || req.Last < req.First {
		return operationresult.Result[QueryUsageResult]{Status: operationresult.InvalidArguments, Message: "调用区间必须满足 1 <= first <= last"}, nil
	}
	query := req.Query
	query.Limit = req.Last
	query.Fields = maps.Clone(query.Fields)
	if query.Fields == nil {
		query.Fields = map[string]string{}
	}
	query.Fields["event"] = "llm_usage"
	query.Events = nil
	listed, err := m.deps.Logs.Query(ctx, events.LogCategoryAudit, query)
	if err != nil {
		return operationresult.Result[QueryUsageResult]{}, err
	}
	result.GroupBy = req.GroupBy
	result.DamagedCount = listed.DamagedCount
	selected := listed.Entries[min(req.First-1, len(listed.Entries)):min(req.Last, len(listed.Entries))]
	buckets := map[string]*usageAccumulator{}
	grand := &usageAccumulator{}
	for _, entry := range selected {
		var fields map[string]json.RawMessage
		_ = json.Unmarshal([]byte(entry.Content), &fields)
		key := usageKey(entry, req.GroupBy, fields)
		if buckets[key] == nil {
			buckets[key] = &usageAccumulator{}
		}
		values := [5]json.RawMessage{fields["prompt_tokens"], fields["completion_tokens"], fields["total_tokens"], fields["cache_hit_tokens"], fields["elapsed_ms"]}
		buckets[key].add(values)
		grand.add(values)
	}
	keys := make([]string, 0, len(buckets))
	for key := range buckets {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		result.Items = append(result.Items, buckets[key].result(key))
	}
	result.Total = grand.result("total")
	return operationresult.Result[QueryUsageResult]{Status: operationresult.Success, Data: result}, nil
}

type usageAccumulator struct {
	calls    int
	totals   [5]int64 // 顺序为 prompt、completion、total、cache、elapsed。
	seen     [5]bool  // 是否收到过有效值，区分零和无数据。
	overflow [5]bool  // 该列已无法用 int64 表示总和。
}

func (b *usageAccumulator) add(values [5]json.RawMessage) {
	b.calls++
	for i, raw := range values {
		value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || value < 0 {
			continue
		}
		if value > math.MaxInt64-b.totals[i] {
			b.overflow[i] = true
			continue
		}
		b.seen[i] = true
		b.totals[i] += value
	}
}

func (b *usageAccumulator) result(key string) UsageBucket {
	var values [5]*int64
	for i, value := range b.totals {
		if b.seen[i] && !b.overflow[i] {
			values[i] = new(value)
		}
	}
	return UsageBucket{Key: key, Calls: b.calls, PromptTokens: values[0], CompletionTokens: values[1], TotalTokens: values[2], CacheHitTokens: values[3], ElapsedMS: values[4]}
}

func usageKey(entry logging.LogEntry, group string, fields map[string]json.RawMessage) string {
	switch group {
	case "day":
		return entry.Time.Format("2006-01-02")
	case "session":
		return entry.Identity.SessionID
	default:
		var provider, model string
		_ = json.Unmarshal(fields["provider"], &provider)
		_ = json.Unmarshal(fields["model"], &model)
		return provider + "/" + model
	}
}
