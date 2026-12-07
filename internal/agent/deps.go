package agent

import (
	"context"
	"elbot/internal/contextmgr"
	"elbot/internal/session"
	"encoding/json"
	"time"

	"elbot/internal/command"
	"elbot/internal/config"
	"elbot/internal/contextinfo"
	"elbot/internal/control"
	"elbot/internal/delivery"
	"elbot/internal/fileops"
	"elbot/internal/llm"
	"elbot/internal/media"
	"elbot/internal/modelmgr"
	"elbot/internal/operationresult"
	"elbot/internal/residentmemory"
	"elbot/internal/security"
	"elbot/internal/storage"
	"elbot/internal/tool"
)

// SupervisorDeps borrows shared resources and business capabilities; their owners retain lifecycle control.
type SupervisorDeps struct {
	Control    *control.Supervisor // App 创建的统一操作入口，Agent 仅接入自身能力并供命令消费。
	Store      Store
	Models     ModelCapabilities
	Media      *media.MediaCenter
	Permission *security.Permission // Shared permission service; Agent does not own its lifecycle.
	Tools      ToolCapabilities
	Platform   PlatformCapabilities
}

// ModelCapabilities 声明 Agent 的模型选择和管理命令能力；生命周期归 App。
type ModelCapabilities interface {
	Resolve(config.ModelSelection) modelmgr.Selection
	ResolveMode(string) modelmgr.Selection
	ResolveCompact(modelmgr.Selection) modelmgr.Selection
	ResolveNaming(context.Context) modelmgr.NamingSelection
	ReloadProviders(context.Context) error
	CurrentModelForMode(mode string) modelmgr.ModelOption
	CurrentCompactModel(mode string) modelmgr.ModelOption
	PrepareModel(arg string) (operationresult.Result[modelmgr.ModelOption], error)
	CommitModelForMode(mode string, selected modelmgr.ModelOption) (operationresult.Result[modelmgr.ModelOption], error)
	SelectCompactModel(arg string) (operationresult.Result[modelmgr.ModelOption], error)
	SelectNamingModel(arg string) (operationresult.Result[modelmgr.ModelOption], error)
	ModelList(query string, opts modelmgr.ModelListOptions) modelmgr.ModelListResult
}

// ToolCapabilities declares the Tool operations consumed by Agent without exposing owned components.
type ToolCapabilities interface {
	Remove(context.Context, string) (operationresult.Result[struct{}], error)
	Reload(context.Context) error
	FilterSchemas(context.Context, []llm.ToolSchema) ([]llm.ToolSchema, error)
	QueryTools(context.Context, tool.ToolQuery) ([]tool.ToolInfo, error)
	LoadToolDetail(context.Context, string) (operationresult.Result[tool.DetailBlock], error)
	ToolTags(context.Context) ([]string, error)
	Schemas(context.Context, tool.Context, []tool.DiscoveredTool) ([]llm.ToolSchema, error)
	Run(context.Context, tool.RunnerDeps, tool.RunRequest) tool.RunResult
	DiscoveredToolsForSession(context.Context, string, bool) ([]tool.DiscoveredTool, error)
	DecodeState(string) (tool.State, error)
	Commit(context.Context, string, tool.StateUpdate) (tool.StateCommit, error)
	PrepareBackground(context.Context, tool.BackgroundPreloadRequest) (tool.BackgroundPreload, error)
	PrepareAvailabilityContext(context.Context) (context.Context, error)
	PrepareTools(context.Context, []string) (tool.ToolPreload, error)
	PrepareSkills(context.Context, string, []string) (tool.SkillPreload, error)
	TagPrompts(context.Context, []string) ([]tool.TagPrompt, error)
	Read(context.Context, contextinfo.ActorIdentity) (residentmemory.Memory, error)
	WithBinding(context.Context, fileops.Binding, ...fileops.CommitAdmission) context.Context
	Forget(fileops.Binding)
	ListRollbacks(context.Context) operationresult.Result[[]fileops.RollbackInfo]
	RollbackByID(context.Context, uint64) (operationresult.Result[fileops.RollbackResult], error)
}

// PlatformCapabilities supplies platform-owned input normalization, identity, and delivery.
type PlatformCapabilities interface {
	NormalizeInput(context.Context, []llm.MessageSegment) (operationresult.Result[[]llm.MessageSegment], error)
	SendCommandResult(context.Context, command.Result, error) (delivery.Receipt, error)
	SessionIDCode(string, contextinfo.ChatType) (string, error)
	RestoreMessageContext(context.Context, context.Context) context.Context
	SendTo(context.Context, delivery.Target, []delivery.Output) (operationresult.Result[delivery.Receipt], error)
	StartStream(context.Context) (operationresult.Result[delivery.MessageStream], error)
}

// Store 是本业务借用的持久化操作，不拥有连接或关闭权。
type Store interface {
	FindByPlatformMessage(ctx context.Context, platform string, conversationKind contextinfo.ChatType, scopeID string, platformMessageID string) (*storage.Message, error)
	session.Store
	contextmgr.Store
	storage.DialogueRepository
	LoadMessageNativeContent(context.Context, llm.APIType, []string) (map[string]json.RawMessage, error)
	GetMedia(ctx context.Context, id string) (*storage.Media, error)
	FindOutputs(ctx context.Context, platform string, conversationKind contextinfo.ChatType, scopeID string, messageID string, now time.Time) ([]storage.MediaOutput, error)
	UsageBySession(ctx context.Context, sessionID string) ([]storage.ToolUsageSummary, error)
	ListInputHistory(ctx context.Context, account contextinfo.ActorIdentity, limit int) ([]string, error)
	SuccessfulIDs(ctx context.Context, sessionID string, toolCallIDs []string) (map[string]bool, error)
	CreateToolCallRecord(ctx context.Context, record *storage.ToolCallRecord) error
	GetByPlatformMessage(context.Context, string, contextinfo.ChatType, string, string) (*storage.ChatMessage, error)
}
