package execution

import (
	"elbot/internal/operationresult"
	"elbot/internal/testutil"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"elbot/internal/contextinfo"
	"elbot/internal/fileops"
	"elbot/internal/llm"
	"elbot/internal/media"
	"elbot/internal/residentmemory"
	"elbot/internal/security"
	"elbot/internal/storage"
	"elbot/internal/testutil/mediatest"
	"elbot/internal/tool/builtin"
	toolmedia "elbot/internal/tool/media"
	toolregistry "elbot/internal/tool/registry"
	"elbot/internal/tool/share"
	"elbot/internal/workspace"
)

func TestSendFileSourcePermissionsAndConfirmation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "report.txt")
	if err := os.WriteFile(path, []byte("report"), 0600); err != nil {
		t.Fatal(err)
	}
	fileURI := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}).String()
	store, err := testutil.OpenStore(ctx, filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	center := mediatest.New(t, media.MediaCenterDeps{Store: store}, t.TempDir())
	item, err := center.ImportBytes(ctx, []byte("media"), media.Input{Name: "media.txt", MIMEType: "text/plain"}, media.ImportLimits{})
	if err != nil {
		t.Fatal(err)
	}
	registry := toolregistry.NewRegistry(security.DefaultPermission())
	if _, err := registry.RegisterTools(t.Context(), share.SourceBuiltin, share.ToolRegistrationScope{}, builtin.NewTools(builtin.Deps{ResidentMemory: residentmemory.NewStore(filepath.Join(t.TempDir(), "memories.toml"), residentmemory.Limits{}), FileRollback: fileops.NewService(nil), LongMemoryDir: t.TempDir(), Media: toolmedia.NewMediaRuntime(center, "", center.PublishUsageFinished)})); err != nil {
		t.Fatal(err)
	}
	userCtx := contextinfo.WithActor(ctx, contextinfo.Actor{Role: contextinfo.RoleUser})
	available, err := registry.Query(userCtx, share.ToolQuery{Names: []string{"send_file"}})
	if err != nil || len(available) != 1 {
		t.Fatalf("regular user discovery = %v, err = %v", available, err)
	}

	for _, tc := range []struct {
		name          string
		field, source string
		role          contextinfo.Role
		userMaxRisk   string
		confirmRisk   string
		reject        bool
		wantConfirm   bool
		wantError     string
	}{
		{name: "user HTTP", field: "url", source: "http://example.com/report.txt", role: contextinfo.RoleUser},
		{name: "user HTTPS", field: "url", source: "https://example.com/report.txt", role: contextinfo.RoleUser},
		{name: "user media ID with local storage", field: "media", source: item.Data.ID, role: contextinfo.RoleUser},
		{name: "superadmin URL", field: "url", source: "https://example.com/report.txt", role: contextinfo.RoleSuperadmin},
		{name: "superadmin media ID", field: "media", source: item.Data.ID, role: contextinfo.RoleSuperadmin},
		{name: "user relative path", field: "path", source: "report.txt", role: contextinfo.RoleUser, wantError: "发送本地文件需要超级管理员权限"},
		{name: "user absolute path", field: "path", source: path, role: contextinfo.RoleUser, wantError: "发送本地文件需要超级管理员权限"},
		{name: "user file URI", field: "path", source: fileURI, role: contextinfo.RoleUser, wantError: "发送本地文件需要超级管理员权限"},
		{name: "user high risk allowance", field: "path", source: path, role: contextinfo.RoleUser, userMaxRisk: "critical", wantError: "发送本地文件需要超级管理员权限"},
		{name: "missing actor before filesystem access", field: "path", source: "missing.txt", wantError: "发送本地文件需要超级管理员权限"},
		{name: "superadmin relative path", field: "path", source: "report.txt", role: contextinfo.RoleSuperadmin, wantConfirm: true},
		{name: "superadmin absolute path", field: "path", source: path, role: contextinfo.RoleSuperadmin, wantConfirm: true},
		{name: "superadmin file URI", field: "path", source: fileURI, role: contextinfo.RoleSuperadmin, wantConfirm: true},
		{name: "local confirmation rejected", field: "path", source: path, role: contextinfo.RoleSuperadmin, reject: true, wantConfirm: true, wantError: "rejected"},
		{name: "local custom confirmation threshold", field: "path", source: path, role: contextinfo.RoleSuperadmin, confirmRisk: "critical"},
		{name: "URL custom confirmation threshold", field: "url", source: "https://example.com/report.txt", role: contextinfo.RoleSuperadmin, confirmRisk: "low", wantConfirm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actor := contextinfo.Actor{Role: tc.role}
			callCtx := workspace.WithPathScope(t.Context(), workspace.PathScope{Dir: dir})
			if tc.role != "" {
				callCtx = contextinfo.WithActor(callCtx, actor)
			}
			permission := security.DefaultPermission()
			if tc.userMaxRisk != "" {
				permission.UserMaxToolRisk = security.RiskLevel(tc.userMaxRisk)
			}
			if tc.confirmRisk != "" {
				permission.SuperadminConfirmRisk = security.RiskLevel(tc.confirmRisk)
			}
			manager := newTestManager(registry, permission, center)
			args, err := json.Marshal(map[string]string{tc.field: tc.source})
			if err != nil {
				t.Fatal(err)
			}
			deps := &runnerTestDeps{reject: tc.reject}
			committer := &testToolCommitter{}
			result := manager.Run(callCtx, deps, share.RunRequest{
				Committer: committer,
				Session:   &storage.Session{ID: "send-file", Mode: storage.SessionModeWork},
				Actor:     actor,
				Calls:     []llm.ToolCallRequest{{ID: "send-file-call", Name: "send_file", Arguments: string(args)}},
			})
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			if deps.confirmed != tc.wantConfirm {
				t.Fatalf("confirmed = %v, want %v", deps.confirmed, tc.wantConfirm)
			}
			if len(committer.messages) != 1 {
				t.Fatalf("messages = %#v", committer.messages)
			}
			content := llm.SegmentsContentText(committer.messages[0].Segments)
			if tc.wantError != "" {
				if deps.completed != 0 || !strings.Contains(content, tc.wantError) {
					t.Fatalf("completed = %d, content = %q, want error %q", deps.completed, content, tc.wantError)
				}
			} else if deps.completed != 1 || !strings.HasPrefix(content, "已发送文件：") {
				t.Fatalf("completed = %d, content = %q", deps.completed, content)
			}
		})
	}
}

func TestSendFileDirectCallRejectsLocalForRegularUser(t *testing.T) {
	permission := security.NewPermission("critical", "high", nil)
	registry := toolregistry.NewRegistry(permission)
	if _, err := registry.RegisterTools(t.Context(), share.SourceBuiltin, share.ToolRegistrationScope{}, builtin.NewTools(builtin.Deps{ResidentMemory: residentmemory.NewStore(filepath.Join(t.TempDir(), "memories.toml"), residentmemory.Limits{}), FileRollback: fileops.NewService(nil), LongMemoryDir: t.TempDir()})); err != nil {
		t.Fatal(err)
	}
	manager := newTestManager(registry, permission)
	ctx := contextinfo.WithActor(t.Context(), contextinfo.Actor{Role: contextinfo.RoleUser})
	result, _, err := manager.CallTool(ctx, share.CallRequest{Name: "send_file", Arguments: json.RawMessage(`{"path":"missing.txt"}`)})
	if err != nil || result.Status != operationresult.Forbidden || !strings.Contains(result.Message, "发送本地文件需要超级管理员权限") {
		t.Fatalf("direct local call error = %v", err)
	}
}
