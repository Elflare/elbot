// Package transfer 通过对象契约编排入站、模型请求和平台交付。
package transfer

import (
	"context"
	"elbot/internal/events"
	"sync"
	"time"

	"elbot/internal/media/share"
)

// Options 包含交付配置与根部注入的日志出口，不包含后端凭据。
type Options struct {
	Log                  func(context.Context, events.LogRecord) // 根部提供的日志出口；记录由具体失败位置组织。
	Backend              string                                  // 模型交付模式：base64、s3 或 hybrid。
	MaxDirectBase64Bytes int64                                   // 直接内联的请求媒体总字节上限。
	MaxImportBytes       int64                                   // 平台解析和来源大小预检的上限。
	DownloadTimeout      time.Duration                           // 平台获取单项媒体的总时限，包含协议重试。
}

// Manager 只借用对象操作，不持有仓储或具体后端。
type Manager struct {
	objects  share.Objects     // 物化、持有与历史关联能力。
	options  Options           // 构造时固定的交付配置。
	usagesMu sync.Mutex        // 保护使用记录集合；不覆盖资源清理。
	usages   map[string]*usage // 包含仍在使用与已结束但尚未清理的资源。
}

// NewManager 接收根部裁剪的对象能力与交付配置。
func NewManager(objects share.Objects, opts Options) *Manager {
	return &Manager{objects: objects, options: opts, usages: make(map[string]*usage)}
}
