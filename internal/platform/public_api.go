// public_api.go 提供原生 API 透传与媒体解析入口。

package platform

import (
	"context"
	"elbot/internal/delivery"
	"elbot/internal/media"
	"elbot/internal/operationresult"
	"elbot/internal/platform/share"
	"encoding/json"
)

// CallPlatformAPI 转交平台原生接口名称与参数，不识别、映射或登记具体接口。
func (m *Supervisor) CallPlatformAPI(ctx context.Context, platform, api string, params map[string]any) (json.RawMessage, error) {
	return m.dispatcher.CallPlatformAPI(ctx, platform, api, params)
}

// ResolveMedia 使用历史消息所属平台的解析能力，不读取当前消息上下文。
func (m *Supervisor) ResolveMedia(ctx context.Context, platform string, input media.PlatformMedia, maxBytes int64) (operationresult.Result[delivery.Source], error) {
	return m.dispatcher.ResolveMedia(ctx, platform, mediaSourceSegment(input), maxBytes)
}

func mediaSourceSegment(input media.PlatformMedia) share.MessageSegment {
	return share.MessageSegment{Type: share.MessageSegmentType(input.Type), MediaID: input.MediaID,
		URL: input.URL, PlatformFileID: input.PlatformFileID, MIMEType: input.MIMEType,
		Name: input.Name, Size: input.Size}
}
