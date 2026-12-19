package tool

import toolshare "elbot/internal/tool/share"

import (
	"bytes"
	"context"
	"elbot/internal/operationresult"
	"elbot/internal/testutil"
	toolmedia "elbot/internal/tool/media"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"path/filepath"
	"strings"
	"testing"

	"elbot/internal/config"
	"elbot/internal/contextinfo"
	"elbot/internal/delivery"
	"elbot/internal/media"
	"elbot/internal/storage"
	"elbot/internal/testutil/mediatest"
	"elbot/internal/tool/builtin"
	"elbot/internal/tool/builtin/chat_history"
)

type getMediaResolver struct {
	data  []byte
	calls int
	fail  bool
}

func (r *getMediaResolver) ResolveMedia(_ context.Context, _ string, s media.PlatformMedia, _ int64) (operationresult.Result[delivery.Source], error) {
	r.calls++
	if r.fail {
		return operationresult.Result[delivery.Source]{Status: operationresult.Unavailable, Message: "https://secret-token/private"}, nil
	}
	if r.data != nil {
		return operationresult.Result[delivery.Source]{Status: operationresult.Success, Data: delivery.Source{Data: r.data, MIMEType: "image/png"}}, nil
	}
	return operationresult.Result[delivery.Source]{Status: operationresult.Success, Data: delivery.Source{Data: []byte(s.PlatformFileID), MIMEType: "image/png"}}, nil
}

type historyMediaToolFixture struct {
	toolshare.ToolDefinition
	deps        chat_history.Deps
	history     storage.ChatHistoryRepository
	center      *toolmedia.MediaRuntime
	mediaCenter *media.MediaCenter
}

func newHistoryMediaToolTest(t *testing.T, configure ...func(*config.Config)) (context.Context, historyMediaToolFixture, *getMediaResolver) {
	t.Helper()
	ctx := context.Background()
	store, err := testutil.OpenStore(ctx, filepath.Join(t.TempDir(), "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	history, err := testutil.OpenChatHistory(ctx, filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { history.Close() })
	root := t.TempDir()
	center := mediatest.New(t, media.MediaCenterDeps{Store: store, ChatHistory: history}, root, configure...)
	var segments []media.PlatformMedia
	for i := 1; i <= 7; i++ {
		segments = append(segments, media.PlatformMedia{Type: "image", PlatformFileID: fmt.Sprint(i)})
	}
	var storedSegments []map[string]any
	for _, segment := range segments {
		storedSegments = append(storedSegments, map[string]any{"type": segment.Type, "platform_file_id": segment.PlatformFileID})
	}
	encoded, err := json.Marshal(storedSegments)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2"} {
		if err := history.AppendChatMessage(ctx, &storage.ChatMessage{Platform: "p", ChatID: "s", PlatformMessageID: id, SenderID: "u", Text: "pictures", Segments: string(encoded)}); err != nil {
			t.Fatal(err)
		}
	}
	resolver := &getMediaResolver{}
	ctx = contextinfo.WithConversation(ctx, contextinfo.Conversation{Source: contextinfo.Source{Platform: "p", ChatID: "s"}})
	mediaRuntime := toolmedia.NewMediaRuntime(center, root, center.PublishUsageFinished)
	deps := chat_history.Deps{Repository: history, ResolveMedia: resolver.ResolveMedia, Media: mediaRuntime}
	return ctx, historyMediaToolFixture{ToolDefinition: builtinTestTool(t, "get_media", builtin.Deps{ChatHistory: deps}), deps: deps, history: history, center: mediaRuntime, mediaCenter: center}, resolver
}

func TestGetMediaLimitCacheDefaultsAndTextOnly(t *testing.T) {
	ctx, tools, resolver := newHistoryMediaToolTest(t)
	result, _, err := callTool(ctx, (tools).ToolDefinition, toolshare.CallRequest{Arguments: json.RawMessage(`{"message_id":["1"],"media_index":[[1,2,3,4,5,6,1]]}`)})
	if err != nil || result.Status != operationresult.Success || resolver.calls != 5 || len(result.Data.Segments) != 0 || len(result.Data.Outputs) != 0 || !strings.Contains(result.Data.Content, "history media fetch limit reached (5 attempts)") {
		t.Fatalf("result = %#v err=%v calls=%d", result, err, resolver.calls)
	}
	result, _, err = callTool(ctx, (tools).ToolDefinition, toolshare.CallRequest{Arguments: json.RawMessage(`{"message_id":["h1","2"]}`)})
	if err != nil || result.Status != operationresult.Success || resolver.calls != 6 || strings.Count(result.Data.Content, "[图片 media:") != 2 {
		t.Fatalf("defaults = %#v %v calls=%d", result, err, resolver.calls)
	}
	result, _, err = callTool(ctx, (tools).ToolDefinition, toolshare.CallRequest{Arguments: json.RawMessage(`{"message_id":["1"],"media_index":[[1,2,3,4,5,6,7]]}`)})
	if err != nil || result.Status != operationresult.Success || resolver.calls != 8 || strings.Contains(result.Data.Content, "fetch limit reached") {
		t.Fatalf("cache counted = %#v %v calls=%d", result, err, resolver.calls)
	}
}

func TestGetMediaValidationAndFailureBudget(t *testing.T) {
	ctx, tools, resolver := newHistoryMediaToolTest(t)
	for _, raw := range []string{`{}`, `{"message_id":[]}`, `{"message_id":[""]}`, `{"message_id":["1"],"media_index":[]}`, `{"message_id":["1"],"media_index":[[]]}`, `{"message_id":["1"],"media_index":[[0]]}`, `{"message_id":["1"],"media_index":[[-1]]}`} {
		if result, _, err := callTool(ctx, (tools).ToolDefinition, toolshare.CallRequest{Arguments: json.RawMessage(raw)}); err != nil || result.Status == operationresult.Success {
			t.Fatalf("accepted %s", raw)
		}
	}
	if resolver.calls != 0 {
		t.Fatal("invalid arguments downloaded")
	}
	resolver.fail = true
	result, _, err := callTool(ctx, (tools).ToolDefinition, toolshare.CallRequest{Arguments: json.RawMessage(`{"message_id":["1"],"media_index":[[1,1,2,3,4,5,6,100]]}`)})
	if err != nil || result.Status != operationresult.Failed || resolver.calls != 5 || !strings.Contains(result.Message, "https://secret-token/private") || !strings.Contains(result.Message, "媒体序号 100 越界") || !strings.Contains(result.Message, "history media fetch limit reached (5 attempts)") {
		t.Fatalf("failure result = %#v %v calls=%d", result, err, resolver.calls)
	}
	other := contextinfo.WithConversation(ctx, contextinfo.Conversation{Source: contextinfo.Source{Platform: "p", ChatID: "other"}})
	result, _, err = callTool(other, (tools).ToolDefinition, toolshare.CallRequest{Arguments: json.RawMessage(`{"message_id":["1"]}`)})
	if err != nil || result.Status != operationresult.Failed || resolver.calls != 5 || !strings.Contains(result.Message, "没有该消息") {
		t.Fatalf("scope leaked: %#v %v", result, err)
	}
}

func TestHistoryQueriesShowMediaWithoutDownload(t *testing.T) {
	ctx, tools, resolver := newHistoryMediaToolTest(t)
	search := builtinTestTool(t, "search_chat_history", builtin.Deps{ChatHistory: tools.deps})
	around := builtinTestTool(t, "get_chat_history_around", builtin.Deps{ChatHistory: tools.deps})
	for _, call := range []struct {
		tool toolshare.ToolDefinition
		args string
	}{{search, `{}`}, {around, `{"message_id":"1"}`}} {
		result, _, err := callTool(ctx, call.tool, toolshare.CallRequest{Arguments: json.RawMessage(call.args)})
		if err != nil || result.Status != operationresult.Success || resolver.calls != 0 || !strings.Contains(result.Data.Content, "1. [图片 media:未下载]") || len(result.Data.Segments) != 0 {
			t.Fatalf("history result = %#v %v", result, err)
		}
	}
	if result, _, err := callTool(ctx, (tools).ToolDefinition, toolshare.CallRequest{Arguments: json.RawMessage(`{"message_id":["1"]}`)}); err != nil || result.Status != operationresult.Success {
		t.Fatal(err)
	}
	row, err := tools.history.GetByPlatformMessage(ctx, "p", "", "s", "1")
	if err != nil {
		t.Fatal(err)
	}
	cached, err := tools.center.CachedHistoryMedia(ctx, media.HistoryMessage{Platform: row.Platform, ChatType: row.ChatType, ChatID: row.ChatID, ID: row.ID, MessageID: row.PlatformMessageID})
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := callTool(ctx, search, toolshare.CallRequest{Arguments: json.RawMessage(`{}`)})
	if err != nil || result.Status != operationresult.Success || resolver.calls != 1 || !strings.Contains(result.Data.Content, "[图片 "+cached[1].MediaID+"]") {
		t.Fatalf("downloaded history = %#v %v", result, err)
	}
}

func TestGetMediaReturnsCompressedHistoryID(t *testing.T) {
	ctx, tools, resolver := newHistoryMediaToolTest(t, func(cfg *config.Config) { cfg.Media.LLMImageMaxLength = 32 })
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewNRGBA(image.Rect(0, 0, 80, 40))); err != nil {
		t.Fatal(err)
	}
	resolver.data = data.Bytes()
	request := toolshare.CallRequest{Arguments: json.RawMessage(`{"message_id":["1"]}`)}
	first, _, err := callTool(ctx, (tools).ToolDefinition, request)
	if err != nil || first.Status != operationresult.Success {
		t.Fatal(err)
	}
	row, err := tools.history.GetByPlatformMessage(ctx, "p", "", "s", "1")
	if err != nil {
		t.Fatal(err)
	}
	cached, err := tools.center.CachedHistoryMedia(ctx, media.HistoryMessage{Platform: row.Platform, ChatType: row.ChatType, ChatID: row.ChatID, ID: row.ID, MessageID: row.PlatformMessageID})
	if err != nil {
		t.Fatal(err)
	}
	stored, item, err := mediatest.Read(ctx, tools.mediaCenter, cached[1].MediaID)
	if err != nil || stored.Status != operationresult.Success {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(stored.Data))
	if err != nil || format != "jpeg" || cfg.Width >= 32 || cfg.Height >= 32 || item.MIMEType != "image/jpeg" || !strings.Contains(first.Data.Content, cached[1].MediaID) || len(first.Data.Segments) != 0 {
		t.Fatalf("compressed result = %#v, media %#v, dimensions %#v, %v", first, item, cfg, err)
	}
	again, _, err := callTool(ctx, (tools).ToolDefinition, request)
	if err != nil || again.Status != operationresult.Success || again.Data.Content != first.Data.Content || resolver.calls != 1 {
		t.Fatalf("cached result = %#v, calls %d, error %v", again, resolver.calls, err)
	}
}

func historyTestDeps(repository storage.ChatHistoryRepository) chat_history.Deps {
	return chat_history.Deps{Repository: repository}
}
