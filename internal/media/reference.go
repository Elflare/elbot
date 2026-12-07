package media

import (
	"context"
	"elbot/internal/media/object"
	"elbot/internal/media/share"
	"elbot/internal/operationresult"
	"io"
)

// Reference 只表达持久引用的业务身份，时间及存储字段归对象管理。
type Reference struct {
	MediaID   string // 被引用媒体。
	OwnerType string // 引用所属业务类别。
	OwnerID   string // 引用所属业务对象。
	SessionID string // 会话关联的引用随该会话保留。
	Purpose   string // 引用用途。
}

// HeldMedia 是单个媒体的公开持有句柄，不公开内部签名能力。
// 调用方先关闭读取器，再发布 UsageID 使用结束；Media 负责释放持有。
type HeldMedia struct {
	held    share.HeldMedia // 内部持有凭据，不向调用方开放。
	UsageID UsageID         // 本次持有对应的独立使用。
}

// Hold 为单个媒体取得临时引用，与业务持久引用独立。
func (m *MediaCenter) Hold(ctx context.Context, id string) (operationresult.Result[*HeldMedia], error) {
	if m.closed.Load() {
		return operationresult.Result[*HeldMedia]{Status: operationresult.Unavailable, Message: "media center is closed"}, nil
	}
	held, usageID, err := m.transfer.Hold(ctx, id)
	if err != nil {
		return operationresult.Result[*HeldMedia]{}, err
	}
	if held.Status != operationresult.Success {
		return operationresult.Result[*HeldMedia]{Status: held.Status, Message: held.Message}, nil
	}
	return operationresult.Result[*HeldMedia]{Status: operationresult.Success, Data: &HeldMedia{held: held.Data, UsageID: UsageID(usageID)}}, nil
}

// Info 返回已持有媒体的通用信息快照。
func (h *HeldMedia) Info() MediaInfo { return MediaInfo(h.held.Info()) }

// Open 在已有持有下打开内容，不重新查询或增加引用。
func (h *HeldMedia) Open(ctx context.Context) (io.ReadCloser, error) { return h.held.Open(ctx) }

func (h *HeldMedia) Read(ctx context.Context) ([]byte, error) { return h.held.Read(ctx) }
func (h *HeldMedia) Export(ctx context.Context, destination string) error {
	return h.held.Export(ctx, destination)
}

// AddReference 添加持久业务引用，不承担 Agent 的会话提交事务。
func (m *MediaCenter) AddReference(ctx context.Context, reference Reference) error {
	return m.objects.AddReference(ctx, object.Reference(reference))
}

// RemoveReference 删除指定业务身份的引用。
func (m *MediaCenter) RemoveReference(ctx context.Context, reference Reference) error {
	return m.objects.RemoveReference(ctx, object.Reference(reference))
}
