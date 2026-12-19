package share

import (
	"context"
	"net/http"

	"elbot/internal/delivery"
	"elbot/internal/httpx"
	"elbot/internal/operationresult"
)

// MediaDownload 的 HTTP 失败信息只供适配器判断是否重试，不进入媒体契约。
type MediaDownload struct {
	Result     operationresult.Result[delivery.Source] // 下载后的字节或可交付的失败结果。
	HTTPStatus int                                     // HTTP 响应状态码。
	ErrorBody  []byte                                  // 非成功响应的前 4 KiB。
}

// DownloadMedia 在调用方的下载期限内执行一次 HTTP GET，不处理平台凭据或重试。
func DownloadMedia(ctx context.Context, rawURL string, maxBytes int64) (MediaDownload, error) {
	response, err := httpx.Get(ctx, http.DefaultClient, rawURL, maxBytes)
	if err != nil {
		return MediaDownload{}, err
	}
	download := MediaDownload{HTTPStatus: response.Data.StatusCode}
	download.Result.Status, download.Result.Message = response.Status, response.Message
	if response.Status == operationresult.Success {
		download.Result.Data = delivery.Source{Data: response.Data.Body, MIMEType: response.Data.Header.Get("Content-Type"), OriginURL: rawURL}
	} else {
		download.ErrorBody = response.Data.Body
	}
	return download, nil
}
