package builtin

import (
	"elbot/internal/tool/builtin/chat_history"
	"slices"
	"testing"

	"elbot/internal/llm"
)

func TestSendFileSchemaDeclaresSourceFields(t *testing.T) {
	properties := (SendFileTool{}).Definition().Schema().Parameters["properties"].(map[string]any)
	for _, field := range []string{"media", "url", "path"} {
		if properties[field] == nil {
			t.Fatalf("missing %s: %#v", field, properties)
		}
	}
	if properties["source"] != nil {
		t.Fatalf("legacy source: %#v", properties)
	}
}

func TestReadFileGlobSchema(t *testing.T) {
	properties := (ReadFileTool{}).Definition().Schema().Parameters["properties"].(map[string]any)
	glob := properties["glob"].(map[string]any)
	if glob["type"] != "array" || glob["items"].(map[string]any)["type"] != "string" {
		t.Fatalf("glob = %#v", glob)
	}
}

func TestMediaSelectionSchema(t *testing.T) {
	for _, schema := range []llm.ToolSchema{(chat_history.GetMediaTool{}).Definition().Schema(), (chat_history.ViewImageTool{}).Definition().Schema()} {
		properties := schema.Parameters["properties"].(map[string]any)
		messages := properties["message_id"].(map[string]any)
		outer := properties["media_index"].(map[string]any)
		inner := outer["items"].(map[string]any)
		item := inner["items"].(map[string]any)
		if messages["minItems"] != 1 || outer["minItems"] != 1 || inner["minItems"] != 1 || item["minimum"] != 1 {
			t.Fatalf("%s selection constraints = %#v", schema.Name, properties)
		}
	}
}

func TestToolOperationEnums(t *testing.T) {
	for _, tc := range []struct {
		schema llm.ToolSchema
		field  string
		want   []string
	}{
		{(CronWriteTool{}).Definition().Schema(), "operation", []string{"create", "update", "disable", "delete"}},
		{(CronWriteTool{}).Definition().Schema(), "schedule_mode", []string{"once", "cron"}},
		{(CronWriteTool{}).Definition().Schema(), "trigger_mode", []string{"direct", "llm"}},
		{(ResidentMemoryReadTool{}).Definition().Schema(), "section", []string{"all", "core", "normal"}},
	} {
		properties := tc.schema.Parameters["properties"].(map[string]any)
		if got := properties[tc.field].(map[string]any)["enum"].([]string); !slices.Equal(got, tc.want) {
			t.Fatalf("%s.%s = %v, want %v", tc.schema.Name, tc.field, got, tc.want)
		}
	}
}
