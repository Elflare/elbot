// attachment.go 负责图片、文件的媒体来源解析与大小限制检查。
// 直链在平台内下载；仅有本地路径时由媒体服务导入。

package qqonebot

import (
	"context"
	"elbot/internal/events"
	"elbot/internal/operationresult"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"elbot/internal/delivery"
	"elbot/internal/platform/share"
)

// refreshImageURL 仅为 QQ NT 已过期的图片地址换取临时凭据；空字符串表示不重试。
func (a *Adapter) refreshImageURL(ctx context.Context, rawURL string, failure []byte) string {
	var reply struct {
		RetCode int `json:"retcode"`
	}
	if json.Unmarshal(failure, &reply) != nil || reply.RetCode != -5503007 {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host != "multimedia.nt.qq.com.cn" || u.User != nil || u.Path != "/download" {
		return ""
	}
	query := u.Query()
	if query.Get("fileid") == "" || query.Get("rkey") == "" {
		return ""
	}
	var keyType int
	switch query.Get("appid") {
	case "1406": // 私聊图片
		keyType = 10
	case "1407": // 群图片
		keyType = 20
	default:
		return ""
	}
	resp, err := a.transport.Call(ctx, "get_rkey", map[string]any{})
	if err != nil {
		return "" // Transport 已记录调用失败，保留原始下载结果。
	}
	var keys []struct {
		Type int    `json:"type"`
		RKey string `json:"rkey"`
	}
	if err := json.Unmarshal(resp.Data, &keys); err != nil {
		events.Log(ctx, events.LogRecord{Category: events.LogCategoryLog, Level: slog.LevelWarn, Module: a.Name(),
			EventName: "onebot_rkey_decode_failed", Content: fmt.Sprintf("decode get_rkey response: %v", err), ResultStatus: events.ResultFailed})
		return ""
	}
	for _, key := range keys {
		value := strings.TrimPrefix(key.RKey, "&rkey=")
		if key.Type == keyType && value != "" && value != query.Get("rkey") {
			query.Set("rkey", value)
			u.RawQuery = query.Encode()
			return u.String()
		}
	}
	return ""
}

func (a *Adapter) downloadMedia(ctx context.Context, rawURL string, kind share.MessageSegmentType, maxBytes int64) (operationresult.Result[delivery.Source], error) {
	download, err := share.DownloadMedia(ctx, rawURL, maxBytes)
	if err != nil || kind != share.SegmentImage || download.HTTPStatus != http.StatusBadRequest {
		return download.Result, err
	}
	refreshed := a.refreshImageURL(ctx, rawURL, download.ErrorBody)
	if refreshed == "" {
		return download.Result, ctx.Err()
	}
	retry, err := share.DownloadMedia(ctx, refreshed, maxBytes)
	return retry.Result, err
}

func (a *Adapter) ResolveMedia(ctx context.Context, segment share.MessageSegment, maxBytes int64) (operationresult.Result[delivery.Source], error) {
	if delivery.IsHTTPMediaSource(segment.URL) {
		return a.downloadMedia(ctx, segment.URL, segment.Type, maxBytes)
	}
	file := firstNonEmpty(segment.PlatformFileID, segment.Name)
	if file == "" {
		return operationresult.Result[delivery.Source]{Status: operationresult.Unavailable, Message: "onebot media source unavailable"}, nil
	}
	var path, url string
	switch segment.Type {
	case share.SegmentImage:
		data, err := a.transport.GetImage(ctx, file)
		if err != nil {
			return operationresult.Result[delivery.Source]{}, err
		}
		path, url = data.File, data.URL
	case share.SegmentFile:
		data, err := a.transport.GetFile(ctx, file)
		if err != nil {
			return operationresult.Result[delivery.Source]{}, err
		}
		size, _ := strconv.ParseInt(strings.TrimSpace(data.FileSize), 10, 64)
		if size > maxBytes {
			return operationresult.Result[delivery.Source]{Status: operationresult.Rejected, Message: fmt.Sprintf("onebot media exceeds import limit of %d bytes", maxBytes)}, nil
		}
		path, url = data.File, data.URL
	default:
		return operationresult.Result[delivery.Source]{Status: operationresult.InvalidTarget, Message: fmt.Sprintf("unsupported onebot media kind %q", segment.Type)}, nil
	}
	if delivery.IsHTTPMediaSource(url) {
		return a.downloadMedia(ctx, url, segment.Type, maxBytes)
	}
	if strings.TrimSpace(path) == "" {
		return operationresult.Result[delivery.Source]{Status: operationresult.Unavailable, Message: "onebot media source unavailable"}, nil
	}
	return operationresult.Result[delivery.Source]{Status: operationresult.Success, Data: delivery.Source{Path: strings.TrimSpace(path), MIMEType: segment.MIMEType}}, nil
}
