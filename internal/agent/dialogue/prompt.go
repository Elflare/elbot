package dialogue

import (
	"context"
	agentshare "elbot/internal/agent/share"
	"elbot/internal/llm"
	"elbot/internal/session"
	"elbot/internal/storage"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

type SoulProvider interface {
	SystemPrompt(ctx context.Context, mode string) (string, error)
}

type StaticSoulProvider struct{ Prompt string }

func (p StaticSoulProvider) SystemPrompt(context.Context, string) (string, error) {
	return p.Prompt, nil
}

type FileSoulProvider struct {
	Path  string
	mu    sync.Mutex
	cache soulPromptCache
}

type soulPromptCache struct {
	loaded  bool
	content string
	state   soulFileState
}

type soulFileState struct {
	size    int64
	modTime time.Time
}

func (p *FileSoulProvider) SystemPrompt(ctx context.Context, mode string) (string, error) {
	_ = mode // 两种模式都使用同一个 SOUL.md，mode 只预留给未来多 Soul 策略。
	if err := ctx.Err(); err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	state, err := currentSoulFileState(p.Path)
	if err != nil {
		return "", err
	}
	if p.cache.loaded && sameSoulFileState(p.cache.state, state) {
		return p.cache.content, nil
	}
	data, err := os.ReadFile(p.Path)
	if err != nil {
		return "", fmt.Errorf("read soul prompt %q: %w", p.Path, err)
	}
	content := string(data)
	p.cache = soulPromptCache{loaded: true, content: content, state: state}
	return content, nil
}

func currentSoulFileState(path string) (soulFileState, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return soulFileState{}, nil
		}
		return soulFileState{}, fmt.Errorf("stat soul prompt %q: %w", path, err)
	}
	return soulFileState{size: info.Size(), modTime: info.ModTime()}, nil
}

func sameSoulFileState(left, right soulFileState) bool {
	return left.size == right.size && left.modTime.Equal(right.modTime)
}

func ToolNamesText(names agentshare.PromptToolNames) string {
	parts := make([]string, 0, 3)
	if len(names.Tools) > 0 {
		parts = append(parts, fmt.Sprintf("tools: %s.", strings.Join(names.Tools, ",")))
	}
	if len(names.Skills) > 0 {
		parts = append(parts, fmt.Sprintf("skills: %s.", strings.Join(names.Skills, ",")))
	}
	if len(parts) == 0 {
		return ""
	}
	parts = append(parts, "工具/Skill：已有 schema/说明 ⇒ 直用；否则 discover_tool，宁多勿漏。")
	return strings.Join(parts, " ")
}

type PromptBuilder struct {
	System interface {
		Build(context.Context, agentshare.SystemPromptRequest) (string, error)
	}
}

type PromptBuildRequest struct {
	Session  *storage.Session
	Scope    session.Scope
	Messages []storage.Message
	Summary  *storage.ContextSummary
}

func (b PromptBuilder) Build(ctx context.Context, req PromptBuildRequest) ([]llm.LLMMessage, error) {
	mode := storage.SessionModeWork
	if req.Session != nil && req.Session.Mode != "" {
		mode = req.Session.Mode
	}
	systemPrompt, err := b.System.Build(ctx, agentshare.SystemPromptRequest{Mode: mode, Session: req.Session, Scope: req.Scope})
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(systemPrompt) == "" {
		return nil, fmt.Errorf("system prompt is required")
	}
	out := []llm.LLMMessage{{Role: llm.RoleSystem, Segments: llm.TextSegments(systemPrompt)}}
	summaryInjected := false
	for _, message := range req.Messages {
		role := message.Role
		if role != llm.RoleUser && role != llm.RoleAssistant && role != llm.RoleTool && role != llm.RoleSystem {
			continue
		}
		projected, err := agentshare.MessageFromStorage(message)
		if err != nil {
			return nil, err
		}
		// 摘要固定在 checkpoint 后的第一条 user 消息中，形成稳定的新上下文起点。
		// 仍保留原 user 的图片/文件 segments，避免破坏多模态输入结构。
		if req.Summary != nil && !summaryInjected && role == llm.RoleUser {
			projected.Segments = llm.PrependSegmentText(projected.Segments, summaryUserPrefix(req.Summary.Summary))
			summaryInjected = true
		}
		out = append(out, projected)
	}
	return out, nil
}

func summaryUserPrefix(summary string) string {
	return fmt.Sprintf("%s\n\n当前用户输入：\n", strings.TrimSpace(summary))
}
