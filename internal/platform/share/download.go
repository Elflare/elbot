package share

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"elbot/internal/delivery"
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
	var download MediaDownload
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(rawURL), nil)
	if err != nil || req.URL.Host == "" || (req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		download.Result.Status, download.Result.Message = operationresult.InvalidArguments, "invalid media URL"
		return download, nil
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err // URL 可能包含平台凭据。
		}
		return download, fmt.Errorf("download media: %w", err)
	}
	defer resp.Body.Close()
	download.HTTPStatus = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		download.ErrorBody, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
		download.Result.Status = operationresult.Failed
		download.Result.Message = "download media: " + string(download.ErrorBody)
		return download, nil
	}
	if resp.ContentLength <= maxBytes {
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return download, fmt.Errorf("read media: %w", err)
		}
		if int64(len(data)) <= maxBytes {
			download.Result.Status = operationresult.Success
			download.Result.Data = delivery.Source{Data: data, MIMEType: resp.Header.Get("Content-Type")}
			return download, nil
		}
	}
	download.Result.Status = operationresult.Rejected
	download.Result.Message = fmt.Sprintf("media exceeds import limit of %d bytes", maxBytes)
	return download, nil
}
