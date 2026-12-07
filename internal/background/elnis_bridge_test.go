package background

import (
	"context"
	"database/sql"
	"elbot/internal/contextinfo"
	"elbot/internal/llm"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"elbot/internal/background/elnis"
	"elbot/internal/background/share"
	"elbot/internal/config"
	"elbot/internal/delivery"
	"elbot/internal/media"
	"elbot/internal/operationresult"
	"elbot/internal/storage"
	"elbot/internal/testutil"
	"elbot/internal/testutil/mediatest"
	"elbot/internal/tool"
)

type elnisTestStore struct {
	*storage.Supervisor
	db *sql.DB // Independent reader for facts not exposed by the execution projection.
}

type savedEventState struct{ ID, Status, Error, Result, UpdatedAt string }

func (s *elnisTestStore) state(t *testing.T, id string) savedEventState {
	t.Helper()
	var row savedEventState
	if err := s.db.QueryRow(`SELECT id,status,COALESCE(error,''),COALESCE(result,''),updated_at FROM elnis_events WHERE id=?`, id).
		Scan(&row.ID, &row.Status, &row.Error, &row.Result, &row.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	return row
}

func newElnisBridgeFixture(t *testing.T) (elnisBridge, *elnisTestStore) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "sessions.db")
	s, err := testutil.OpenStore(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return elnisBridge{next: s.NextIDSequence, repo: s, media: mediatest.New(t, media.MediaCenterDeps{Store: s}, root)}, &elnisTestStore{s, db}
}
func elnisBridgeRequest(mode string) elnis.Request {
	return elnis.Request{Version: "elvena.v2", Elwisp: elnis.Elwisp{Name: "watcher"}, Source: "source", ID: "event", Mode: mode, Format: "text", Content: "hello", Targets: []elnis.Target{{Platform: "cli"}}}
}
func newElnisBridgeService(t *testing.T, b elnisBridge, opts elnis.Options) *elnis.Service {
	t.Helper()
	opts.Store = b
	opts.Media = b
	opts.Tokens = map[string]string{"home": "secret"}
	opts.Config.Enabled = true
	opts.Config.Elwisps = map[string]config.ElnisElwispConfig{"watcher": {AllowedTokens: []string{"home"}}}
	opts.EnabledPlatforms = []string{"cli"}
	opts.IsSessionForeground = func(context.Context, string) (bool, error) { return false, nil }
	opts.ToolPreloader = emptyElnisSelections{}
	opts.ResolveModel = func(string) config.ModelSelection { return config.ModelSelection{Provider: "provider", Model: "model"} }
	if opts.Send == nil {
		opts.Send = func(context.Context, delivery.Target, []delivery.Output) (operationresult.Result[delivery.Receipt], error) {
			return operationresult.Result[delivery.Receipt]{Status: operationresult.Success}, nil
		}
	}
	svc, err := elnis.NewService(opts)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetLLMEnqueuer(func(context.Context, elnis.QueuedLLMEvent) error { return nil })
	return svc
}

type emptyElnisSelections struct{}

func (emptyElnisSelections) BackgroundSelections(context.Context, []string) ([]tool.BackgroundSelection, error) {
	return nil, nil
}
func seedElnisReportMessage(t *testing.T, store *storage.Supervisor) {
	t.Helper()
	ctx := t.Context()
	if err := store.CreateSession(ctx, &storage.Session{ID: "session", Owner: contextinfo.ActorIdentity{Platform: "cli", ID: "owner"}, Platform: "cli", ChatType: "elnis", ChatID: "test", Mode: storage.SessionModeBackground, Status: storage.SessionStatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage(ctx, &storage.Message{ID: "message", SessionID: "session", Role: llm.RoleAssistant, Content: "report"}); err != nil {
		t.Fatal(err)
	}
}
func TestElnisBridgeRecordsAndTerminalReferences(t *testing.T) {
	b, store := newElnisBridgeFixture(t)
	ctx := t.Context()
	info, err := b.ImportReader(ctx, strings.NewReader("input"), 5, media.Input{Name: "input.txt"}, media.ImportLimits{})
	if err != nil || info.Status != operationresult.Success {
		t.Fatalf("import input=%+v err=%v", info, err)
	}
	id := info.Data.ID
	now := time.Now().UTC().Truncate(time.Second)
	req := elnis.CreateEventRequest{MediaIDs: []string{id}, EventKey: "key", OriginKind: "http_token", OriginName: "token", ElwispName: "watcher", Source: "source", SourceID: "one", Tags: `["tag"]`, Mode: elnis.ModeLLM, ModelSlot: "slot", ContentHash: "hash", ToolDeclarations: "{opaque tools", ToolHash: "toolhash", RequestedTargets: "{opaque requested", ResolvedTargets: "{opaque resolved", Status: elnis.StatusQueued, ReceivedAt: now, CreatedAt: now.Add(-time.Second)}
	row, err := b.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var stored bool
	err = store.db.QueryRow(`SELECT origin_kind=? AND origin_name=? AND elwisp_name=? AND source=? AND source_id=? AND tags=?
AND mode=? AND model_slot=? AND tool_declarations=? AND tool_hash=? AND requested_targets=? AND resolved_targets=? AND status=?
AND received_at=? AND created_at=? FROM elnis_events WHERE id=?`, req.OriginKind, req.OriginName, req.ElwispName,
		req.Source, req.SourceID, req.Tags, req.Mode, req.ModelSlot, req.ToolDeclarations, req.ToolHash, req.RequestedTargets,
		req.ResolvedTargets, req.Status, req.ReceivedAt.Format(time.RFC3339Nano), req.CreatedAt.Format(time.RFC3339Nano), row.ID).Scan(&stored)
	if err != nil || !stored {
		t.Fatalf("lost create fields: matched=%v err=%v", stored, err)
	}
	got, err := b.GetByKey(ctx, "watcher", "source", "one")
	if err != nil || *got != *row {
		t.Fatalf("record=%#v %v", got, err)
	}
	if _, err := b.Create(ctx, req); err == nil {
		t.Fatal("duplicate accepted")
	}
	for _, read := range []func() error{func() error { _, err := b.Get(ctx, "missing"); return err }, func() error { _, err := b.GetByKey(ctx, "missing", "", ""); return err }} {
		if err := read(); !errors.Is(err, elnis.ErrEventNotFound) {
			t.Fatal(err)
		}
	}
	if err := b.Update(ctx, elnis.UpdateEventRequest{ID: "missing"}); !errors.Is(err, elnis.ErrEventNotFound) {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := b.Get(canceled, row.ID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	refs, err := store.ListMediaIDs(ctx, id)
	if err != nil || len(refs) != 1 {
		t.Fatal(refs, err)
	}
	if err := b.Update(ctx, elnis.UpdateEventRequest{ID: row.ID, Status: elnis.StatusFailed, SessionID: "session", Result: "result", Error: "failure", ResolvedTargets: "[]"}); err != nil {
		t.Fatal(err)
	}
	got, err = b.Get(ctx, row.ID)
	if err != nil || got.SessionID != "session" || got.Result != "result" || got.ResolvedTargets != "[]" {
		t.Fatal(got, err)
	}
	saved := store.state(t, row.ID)
	if saved.Status != elnis.StatusFailed || saved.Error != "failure" {
		t.Fatal(saved)
	}
	refs, err = store.ListMediaIDs(ctx, id)
	if err != nil || len(refs) != 0 {
		t.Fatal(refs, err)
	}
}

type duplicateElnisReceiptRepo struct{ storage.ElnisEventRepository }

func (r duplicateElnisReceiptRepo) MarkReportDeliveriesDelivered(ctx context.Context, ids []string, receipt string, mappings []storage.PlatformMessageMap) error {

	mappings = append(mappings, mappings[0])
	return r.ElnisEventRepository.MarkReportDeliveriesDelivered(ctx, ids, receipt, mappings)
}
func TestElnisBridgeReportTransactionsAndRecovery(t *testing.T) {
	b, store := newElnisBridgeFixture(t)
	ctx := t.Context()
	seedElnisReportMessage(t, store.Supervisor)
	row, err := b.Create(ctx, elnis.CreateEventRequest{ReceivedAt: time.Now(), CreatedAt: time.Now(), EventKey: "key", ElwispName: "watcher", Source: "source", SourceID: "one", Mode: elnis.ModeLLM, Status: elnis.StatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	info, err := b.ImportReader(ctx, strings.NewReader("report"), 6, media.Input{Name: "report.txt"}, media.ImportLimits{})
	if err != nil || info.Status != operationresult.Success {
		t.Fatalf("import report=%+v err=%v", info, err)
	}
	id := info.Data.ID
	if err := b.AddEventReference(ctx, id, row.ID, "report"); err != nil {
		t.Fatal(err)
	}
	if err := b.PrepareReport(ctx, elnis.PrepareReportRequest{EventID: row.ID, SessionID: "session", ResolvedTargets: "[]", Result: "report", ResultReadyStatus: elnis.StatusResultReady, Deliveries: []elnis.CreateReportDeliveryRequest{{Target: `{"platform":"target-1"}`, Output: `{"text":"output-1"}`, MessageID: "message"}, {Target: `{"platform":"target-2"}`, Output: `{"text":"output-2"}`, MessageID: "message"}}}); err != nil {
		t.Fatal(err)
	}
	ids, err := b.ListResultReadyReportIDs(ctx, elnis.StatusResultReady)
	if err != nil || len(ids) != 1 || ids[0] != row.ID {
		t.Fatal(ids, err)
	}
	if ok, err := b.ClaimReport(ctx, row.ID, elnis.StatusResultReady, elnis.StatusDelivering); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := b.ClaimReport(ctx, row.ID, elnis.StatusResultReady, elnis.StatusDelivering); err != nil || ok {
		t.Fatal(ok, err)
	}
	items, err := b.ListReportDeliveries(ctx, row.ID)
	if err != nil || len(items) != 2 || items[0].Target != `{"platform":"target-1"}` || items[1].Output != `{"text":"output-2"}` || items[0].MessageID != "message" {
		t.Fatal(items, err)
	}
	if err := b.StartReportDelivery(ctx, items[0].ID); err != nil {
		t.Fatal(err)
	}
	mappings := []share.ReportMessageMap{{Platform: "telegram", ChatType: "private", ChatID: "1", PlatformMessageID: "77", SessionID: "session", MessageID: "message"}}
	broken := b
	broken.repo = duplicateElnisReceiptRepo{b.repo}
	if err := broken.MarkReportDeliveriesDelivered(ctx, []string{items[0].ID}, "receipt", mappings); err == nil {
		t.Fatal("expected transaction failure")
	}
	if _, err := store.FindByPlatformMessage(ctx, "telegram", "private", "1", "77"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("mapping survived rollback: %v", err)
	}
	var receipt sql.NullString
	var status string
	err = store.db.QueryRow(`SELECT status,receipt FROM elnis_report_deliveries WHERE id=?`, items[0].ID).Scan(&status, &receipt)
	if err != nil || status != storage.ElnisReportDeliveryPending || receipt.Valid {
		t.Fatal(status, receipt, err)
	}
	if err := b.MarkReportDeliveryFailed(ctx, row.ID, items[0].ID, elnis.StatusResultReady, "partial failure", "partial receipt", mappings); err != nil {
		t.Fatal(err)
	}
	mapped, err := store.FindByPlatformMessage(ctx, "telegram", "private", "1", "77")
	if err != nil || mapped.ID != "message" {
		t.Fatal(mapped, err)
	}
	saved := store.state(t, row.ID)
	if saved.Status != elnis.StatusResultReady || saved.Error != "partial failure" {
		t.Fatal(saved)
	}
	if ok, err := b.ClaimReport(ctx, row.ID, elnis.StatusResultReady, elnis.StatusDelivering); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := b.ResetDeliveringReports(ctx, elnis.StatusDelivering, elnis.StatusResultReady); err != nil {
		t.Fatal(err)
	}
	if ok, err := b.ClaimReport(ctx, row.ID, elnis.StatusResultReady, elnis.StatusDelivering); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := b.ReleaseReport(ctx, row.ID, elnis.StatusDelivering, elnis.StatusResultReady, "retry"); err != nil {
		t.Fatal(err)
	}
	if ok, err := b.ClaimReport(ctx, row.ID, elnis.StatusResultReady, elnis.StatusDelivering); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for _, item := range items {
		if err := b.StartReportDelivery(ctx, item.ID); err != nil {
			t.Fatal(err)
		}
	}
	mappings[0].PlatformMessageID = "78"
	mappings = append(mappings, share.ReportMessageMap{Platform: "telegram", ChatType: "private", ChatID: "2", PlatformMessageID: "78", SessionID: "session", MessageID: "message"})
	if err := b.MarkReportDeliveriesDelivered(ctx, []string{items[0].ID, items[1].ID}, "complete receipt", mappings); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"1", "2"} {
		msg, err := store.FindByPlatformMessage(ctx, "telegram", "private", scope, "78")
		if err != nil || msg.ID != "message" {
			t.Fatal(msg, err)
		}
	}
	if err := b.CompleteReport(ctx, row.ID, elnis.StatusDelivering, elnis.StatusCompleted); err != nil {
		t.Fatal(err)
	}
	refs, err := store.ListMediaIDs(ctx, id)
	if err != nil || len(refs) != 0 {
		t.Fatal(refs, err)
	}
	items, err = b.ListReportDeliveries(ctx, row.ID)
	if err != nil || items[0].Status != elnis.ReportDeliveryDelivered || items[1].Status != elnis.ReportDeliveryDelivered {
		t.Fatal(items, err)
	}
}

func TestElnisBridgeImportLimitsArePerCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, _ := newElnisBridgeFixture(t)
		server := testutil.NewVirtualDefaultHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(50 * time.Millisecond):
				_, _ = io.WriteString(w, "1234")
			case <-r.Context().Done():
			}
		}))
		if result, err := b.ImportSource(t.Context(), delivery.Source{URL: server.URL}, media.Input{Name: "file.txt"}, media.ImportLimits{MaxImportBytes: 3, DownloadTimeout: time.Second}); err == nil && result.Status == operationresult.Success {
			t.Fatal("size limit ignored")
		}
		if result, err := b.ImportSource(t.Context(), delivery.Source{URL: server.URL}, media.Input{Name: "file.txt"}, media.ImportLimits{MaxImportBytes: 4, DownloadTimeout: time.Second}); err != nil || result.Status != operationresult.Success {
			t.Fatalf("import result=%+v err=%v", result, err)
		}
		if result, err := b.ImportSource(t.Context(), delivery.Source{URL: server.URL}, media.Input{Name: "file.txt"}, media.ImportLimits{MaxImportBytes: 4, DownloadTimeout: time.Millisecond}); err == nil && result.Status == operationresult.Success {
			t.Fatal("timeout ignored")
		}
		if result, err := b.ImportSource(t.Context(), delivery.Source{URL: server.URL}, media.Input{}, media.ImportLimits{}); err != nil || result.Status != operationresult.Success {
			t.Fatalf("per-call limits changed default imports: result=%+v err=%v", result, err)
		}
	})
}

type elnisBridgeRunner struct{ result string }

func (r elnisBridgeRunner) RunBackground(ctx context.Context, _ share.RunRequest) (context.Context, operationresult.Result[share.RunResult], error) {
	return ctx, operationresult.Result[share.RunResult]{Status: operationresult.Success, Data: share.RunResult{SessionID: "session", MessageID: "message", Text: r.result}}, nil
}
func TestElnisBridgeReportMediaSurvivesWorkspaceRemoval(t *testing.T) {
	b, store := newElnisBridgeFixture(t)
	seedElnisReportMessage(t, store.Supervisor)
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "elnis", "watcher")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chart.png"), []byte("report image"), 0600); err != nil {
		t.Fatal(err)
	}
	sendErr := errors.New("offline")
	svc := newElnisBridgeService(t, b, elnis.Options{SandboxRoot: root, Runner: elnisBridgeRunner{result: `{"completed":true,"need_report":true,"report":"result","report_segments":[{"type":"image","path":"chart.png"}]}`}, Send: func(context.Context, delivery.Target, []delivery.Output) (operationresult.Result[delivery.Receipt], error) {
		return operationresult.Result[delivery.Receipt]{}, sendErr
	}})
	var queued elnis.QueuedLLMEvent
	svc.SetLLMEnqueuer(func(_ context.Context, e elnis.QueuedLLMEvent) error { queued = e; return nil })
	if _, err := svc.Handle(ctx, "secret", elnisBridgeRequest(elnis.ModeLLM)); err != nil {
		t.Fatal(err)
	}
	if err := svc.RunLLMEvent(ctx, queued.Event, queued.EventID); !errors.Is(err, sendErr) {
		t.Fatal(err)
	}
	items, err := b.ListReportDeliveries(ctx, queued.EventID)
	if err != nil || len(items) != 2 {
		t.Fatal(items, err)
	}
	var out delivery.Output
	if err := json.Unmarshal([]byte(items[1].Output), &out); err != nil {
		t.Fatal(err)
	}
	if !media.ValidID(out.Source.MediaID) || out.Source.Path != "" || out.Source.URL != "" {
		t.Fatal(out)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	refs, err := store.ListMediaIDs(ctx, out.Source.MediaID)
	if err != nil || len(refs) != 1 {
		t.Fatal(refs, err)
	}
	if err := b.Update(ctx, elnis.UpdateEventRequest{ID: queued.EventID, Status: elnis.StatusCompleted}); err != nil {
		t.Fatal(err)
	}
	refs, err = store.ListMediaIDs(ctx, out.Source.MediaID)
	if err != nil || len(refs) != 0 {
		t.Fatal(refs, err)
	}
	if issues, err := store.CheckReferences(ctx); err != nil || len(issues) != 0 {
		t.Fatal(issues, err)
	}
	data, _, err := mediatest.Read(ctx, b.media, out.Source.MediaID)
	if err != nil || data.Status != operationresult.Success || string(data.Data) != "report image" {
		t.Fatalf("lost report: %q %v", data, err)
	}
}

func TestElnisBridgeCancelledEnqueueReleasesInput(t *testing.T) {
	b, store := newElnisBridgeFixture(t)
	info, err := b.ImportReader(t.Context(), strings.NewReader("input"), 5, media.Input{Name: "input.txt"}, media.ImportLimits{})
	if err != nil || info.Status != operationresult.Success {
		t.Fatalf("import input=%+v err=%v", info, err)
	}
	id := info.Data.ID
	svc := newElnisBridgeService(t, b, elnis.Options{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc.SetLLMEnqueuer(func(ctx context.Context, _ elnis.QueuedLLMEvent) error { cancel(); return ctx.Err() })
	req := elnisBridgeRequest(elnis.ModeLLM)
	req.Segments = []elnis.Segment{{Kind: elnis.SegmentKindFile, MediaID: id}}
	if response, err := svc.Handle(ctx, "secret", req); err != nil || response.Status != operationresult.Success || response.Data.Status != elnis.StatusFailed || response.Data.Error != context.Canceled.Error() {
		t.Fatal(response, err)
	}
	row, err := store.GetByKey(t.Context(), "watcher", "source", "event")
	if err != nil || store.state(t, row.ID).Status != elnis.StatusFailed {
		t.Fatal(row, err)
	}
	refs, err := store.ListMediaIDs(t.Context(), id)
	if err != nil || len(refs) != 0 {
		t.Fatal(refs, err)
	}
}

func TestElnisBridgeURLImportAndReferenceValidation(t *testing.T) {
	b, store := newElnisBridgeFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "url media") }))
	defer server.Close()
	info, err := b.ImportSource(t.Context(), delivery.Source{URL: server.URL}, media.Input{Name: "download.txt", MIMEType: "text/plain"}, media.ImportLimits{})
	if err != nil || info.Status != operationresult.Success || !media.ValidID(info.Data.ID) {
		t.Fatal(info, err)
	}
	id := info.Data.ID
	if err := b.AddEventReference(t.Context(), id, "event", "report"); err != nil {
		t.Fatal(err)
	}
	refs, err := store.ListMediaIDs(t.Context(), id)
	if err != nil || len(refs) != 1 || refs[0].OwnerType != "elnis_event" || refs[0].OwnerID != "event" || refs[0].Purpose != "report" {
		t.Fatal(refs, err)
	}
	data, item, err := mediatest.Read(t.Context(), b.media, id)
	if err != nil || data.Status != operationresult.Success || string(data.Data) != "url media" || item.Name != "download.txt" {
		t.Fatal(item, err)
	}
	if err := b.AddEventReference(t.Context(), "media:"+strings.Repeat("f", 64), "event", "report"); err == nil {
		t.Fatal("accepted missing media")
	}
	if result, err := b.ImportSource(t.Context(), delivery.Source{URL: "invalid"}, media.Input{}, media.ImportLimits{}); err == nil && result.Status == operationresult.Success {
		t.Fatal("discarded import error")
	}
}

func TestElnisBridgeDirectCancellationReleasesImportedMedia(t *testing.T) {
	b, store := newElnisBridgeFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var id string
	svc := newElnisBridgeService(t, b, elnis.Options{Send: func(ctx context.Context, _ delivery.Target, out []delivery.Output) (operationresult.Result[delivery.Receipt], error) {
		id = out[0].Source.MediaID
		cancel()
		return operationresult.Result[delivery.Receipt]{}, ctx.Err()
	}})
	req := elnisBridgeRequest(elnis.ModeDirect)
	req.Segments = []elnis.Segment{{Kind: elnis.SegmentKindFile, URL: "data:text/plain;base64,aGVsbG8=", Name: "input.txt"}}
	if response, err := svc.Handle(ctx, "secret", req); err != nil || response.Status != operationresult.Success || response.Data.Status != elnis.StatusFailed || response.Data.Error != context.Canceled.Error() {
		t.Fatal(response, err)
	}
	if !media.ValidID(id) {
		t.Fatal(id)
	}
	refs, err := store.ListMediaIDs(t.Context(), id)
	if err != nil || len(refs) != 0 {
		t.Fatal(refs, err)
	}
}

func TestElnisBridgeServiceDeduplicatesAndPersistsReportMappings(t *testing.T) {
	b, store := newElnisBridgeFixture(t)
	seedElnisReportMessage(t, store.Supervisor)
	sends := 0
	svc := newElnisBridgeService(t, b, elnis.Options{SandboxRoot: t.TempDir(), Runner: elnisBridgeRunner{result: `{"completed":true,"need_report":true,"report":"done"}`}, Send: func(context.Context, delivery.Target, []delivery.Output) (operationresult.Result[delivery.Receipt], error) {
		sends++
		return operationresult.Result[delivery.Receipt]{Status: operationresult.Success, Data: delivery.Receipt{SentMessages: []delivery.SentMessage{{Platform: "telegram", ChatType: "private", ChatID: "1", PlatformMessageID: "77"}, {Platform: "telegram", ChatType: "private", ChatID: "2", PlatformMessageID: "77"}}}}, nil
	}})
	var queued elnis.QueuedLLMEvent
	enqueues := 0
	svc.SetLLMEnqueuer(func(_ context.Context, e elnis.QueuedLLMEvent) error { queued = e; enqueues++; return nil })
	req := elnisBridgeRequest(elnis.ModeLLM)
	if _, err := svc.Handle(t.Context(), "secret", req); err != nil {
		t.Fatal(err)
	}
	duplicate, err := svc.Handle(t.Context(), "secret", req)
	if err != nil || duplicate.Status != operationresult.Success || !duplicate.Data.Duplicate || enqueues != 1 {
		t.Fatal(duplicate, err, enqueues)
	}
	if err := svc.RunLLMEvent(t.Context(), queued.Event, queued.EventID); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"1", "2"} {
		row, err := store.FindByPlatformMessage(t.Context(), "telegram", "private", scope, "77")
		if err != nil || row.ID != "message" {
			t.Fatal(row, err)
		}
	}
	row := store.state(t, queued.EventID)
	if row.Status != elnis.StatusCompleted || sends != 1 {
		t.Fatal(row, sends)
	}
}

func TestRecoverInterruptedPreservesDurableReportsAndTerminalEvents(t *testing.T) {
	ctx := t.Context()
	b, store := newElnisBridgeFixture(t)
	repo := store
	const mediaID = "report-media"
	if err := store.CreateMedia(ctx, &storage.Media{ID: mediaID, Backend: "local", MIMEType: "text/plain", CreatedAt: time.Now(), LastAccessedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	before := map[string]savedEventState{}
	for _, status := range []string{elnis.StatusAccepted, elnis.StatusQueued, elnis.StatusRunning, elnis.StatusCompleted, elnis.StatusFailed, elnis.StatusTakenOver, elnis.StatusResultReady, elnis.StatusDelivering} {
		var mediaIDs []string
		if status == elnis.StatusAccepted || status == elnis.StatusQueued || status == elnis.StatusRunning {
			mediaIDs = []string{mediaID}
		}
		row, err := repo.CreateElnisEvent(ctx, storage.CreateElnisEventRequest{ID: storage.NewID(),
			EventKey: status, ElwispName: "recovery", Source: "test", SourceID: status,
			Status: status, MediaIDs: mediaIDs, ReceivedAt: time.Now(), CreatedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.UpdateElnisEvent(ctx, storage.UpdateElnisEventRequest{ID: row.ID, Status: status, Error: "existing error", Result: "existing result"}); err != nil {
			t.Fatal(err)
		}
		if status == elnis.StatusResultReady || status == elnis.StatusDelivering {
			if err := repo.PrepareReport(ctx, storage.PrepareElnisReportRequest{
				EventID: row.ID, ResultReadyStatus: status, Result: "durable report",
				Deliveries: []storage.CreateElnisReportDeliveryRequest{{Target: "{}", Output: `{"Source":{"media":"report-media"}}`}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		before[status] = store.state(t, row.ID)
	}
	for pass := range 2 {
		if err := elnis.RecoverInterrupted(ctx, b); err != nil {
			t.Fatal(err)
		}
		for status, previous := range before {
			row := store.state(t, previous.ID)
			wantStatus, wantError := previous.Status, previous.Error
			interrupted := status == elnis.StatusAccepted || status == elnis.StatusQueued || status == elnis.StatusRunning
			if interrupted {
				wantStatus, wantError = elnis.StatusFailed, "interrupted before durable report"
			}
			if row.Status != wantStatus || row.Error != wantError || row.Result != previous.Result {
				t.Fatalf("%s: recovered event = %#v", status, row)
			}
			if (pass > 0 || !interrupted) && row.UpdatedAt != previous.UpdatedAt {
				t.Fatalf("%s: unchanged event timestamp was rewritten", status)
			}
			before[status] = row
			if status == elnis.StatusResultReady || status == elnis.StatusDelivering {
				items, err := repo.ListReportDeliveries(ctx, row.ID)
				if err != nil || len(items) != 1 || items[0].Output != `{"Source":{"media":"report-media"}}` {
					t.Fatalf("%s: outbox changed: %#v, %v", status, items, err)
				}
			}
		}
		refs, err := store.ListMediaIDs(ctx, mediaID)
		if err != nil || len(refs) != 2 {
			t.Fatalf("durable report references = %#v, %v", refs, err)
		}
	}
}

func TestQueuedMediaReferencesRecoverAfterInterruption(t *testing.T) {
	ctx := context.Background()
	b, store := newElnisBridgeFixture(t)
	s := newElnisBridgeService(t, b, elnis.Options{})
	item, err := b.media.ImportBytes(ctx, []byte("queued"), media.Input{Name: "input.png"}, media.ImportLimits{})
	if err != nil || item.Status != operationresult.Success {
		t.Fatalf("import media=%+v err=%v", item, err)
	}
	id := item.Data.ID
	req := elnisBridgeRequest(elnis.ModeLLM)
	req.Segments = []elnis.Segment{{Kind: elnis.SegmentKindImage, MediaID: id}}
	if _, err := s.Handle(ctx, "secret", req); err != nil {
		t.Fatal(err)
	}
	refs, err := store.ListMediaIDs(ctx, id)
	if err != nil || len(refs) != 1 {
		t.Fatalf("queue refs %v %v", refs, err)
	}
	if err := store.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	refs, err = store.ListMediaIDs(ctx, id)
	if err != nil || len(refs) != 1 {
		t.Fatalf("media cleanup changed event references: %v, %v", refs, err)
	}
	row, err := store.GetByKey(ctx, req.Elwisp.Name, req.Source, req.ID)
	if err != nil || store.state(t, row.ID).Status != elnis.StatusQueued {
		t.Fatalf("media cleanup changed event: %#v, %v", row, err)
	}
	if err := elnis.RecoverInterrupted(ctx, b); err != nil {
		t.Fatal(err)
	}
	refs, err = store.ListMediaIDs(ctx, id)
	if err != nil || len(refs) != 0 {
		t.Fatalf("interrupted refs %v %v", refs, err)
	}
}

type blockedElnisRunner struct{ entered, release chan struct{} }

func (r blockedElnisRunner) RunBackground(ctx context.Context, _ share.RunRequest) (context.Context, operationresult.Result[share.RunResult], error) {
	close(r.entered)
	<-r.release
	return ctx, operationresult.Result[share.RunResult]{}, ctx.Err()
}

func TestRuntimeCloseCommitsInterruptedEventsAndPreservesOutbox(t *testing.T) {
	b, store := newElnisBridgeFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	svc := newElnisBridgeService(t, b, elnis.Options{SandboxRoot: t.TempDir(), Runner: blockedElnisRunner{entered, release}})
	cfg := config.Default().Elnis.HTTP
	cfg.Addr = "127.0.0.1:0"
	cfg.Workers = 1
	runtime := elnis.NewRuntime(cfg, svc)
	if err := runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(context.Background()) })
	req := elnisBridgeRequest(elnis.ModeLLM)
	if _, err := svc.Handle(t.Context(), "secret", req); err != nil {
		t.Fatal(err)
	}
	<-entered
	runtime.BeginClose()
	// All workers are canceled; the occupied execution keeps cleanup from starting.
	const mediaID = "shutdown-media"
	if err := store.CreateMedia(t.Context(), &storage.Media{ID: mediaID, Backend: "local", MIMEType: "text/plain", CreatedAt: time.Now(), LastAccessedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, status := range []string{elnis.StatusAccepted, elnis.StatusQueued, elnis.StatusRunning, elnis.StatusResultReady, elnis.StatusDelivering} {
		var mediaIDs []string
		if status == elnis.StatusAccepted || status == elnis.StatusQueued || status == elnis.StatusRunning {
			mediaIDs = []string{mediaID}
		}
		row, err := store.CreateElnisEvent(t.Context(), storage.CreateElnisEventRequest{ID: storage.NewID(),
			ReceivedAt: time.Now(), CreatedAt: time.Now(), EventKey: status, ElwispName: "close", Source: "test", SourceID: status, Status: status, MediaIDs: mediaIDs,
		})
		if err != nil {
			t.Fatal(err)
		}
		rows[status] = row.ID
		if status == elnis.StatusResultReady || status == elnis.StatusDelivering {
			if err := store.PrepareReport(t.Context(), storage.PrepareElnisReportRequest{
				EventID: row.ID, ResultReadyStatus: status, Result: "durable",
				Deliveries: []storage.CreateElnisReportDeliveryRequest{{Target: "{}", Output: `{"Source":{"media":"shutdown-media"}}`}},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	select {
	case <-runtime.Done():
		t.Fatal("closed before writer exit")
	default:
	}
	close(release)
	if err := runtime.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	for status, id := range rows {
		row := store.state(t, id)
		if status == elnis.StatusResultReady || status == elnis.StatusDelivering {
			items, err := store.ListReportDeliveries(t.Context(), id)
			if err != nil || len(items) != 1 || row.Status != status || row.Result != "durable" {
				t.Fatalf("outbox lost: %#v %#v %v", row, items, err)
			}
		} else if row.Status != elnis.StatusFailed || row.Error != "elnis stopped before durable report" {
			t.Fatalf("unfinished event not finalized: %#v", row)
		}
	}
	refs, err := store.ListMediaIDs(t.Context(), mediaID)
	if err != nil || len(refs) != 2 {
		t.Fatalf("remaining references=%#v %v", refs, err)
	}
}
