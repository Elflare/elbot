// Package httpx 执行需要完整读取响应的 HTTP 请求。客户端策略和协议处理归调用方。
package httpx

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"elbot/internal/operationresult"
)

// Response 不持有连接，URL 是重定向后的地址。
type Response struct {
	StatusCode int         // 服务端返回的 HTTP 状态。
	Header     http.Header // 响应头。
	URL        *url.URL    // 最终请求地址，可能含凭据。
	Body       []byte      // 按调用方限额读取的正文。
}

func send(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	if urlErr, ok := err.(*url.Error); ok {
		err = urlErr.Err // 请求 URL 可能包含凭据。
	}
	return resp, err
}

func read(req *http.Request, resp *http.Response, limit int64) (Response, error) {
	defer resp.Body.Close()
	var reader io.Reader = resp.Body
	if limit > 0 {
		reader = io.LimitReader(reader, limit)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return Response{}, fmt.Errorf("read HTTP response: %w", err)
	}
	result := Response{StatusCode: resp.StatusCode, Header: resp.Header, URL: req.URL, Body: body}
	if resp.Request != nil {
		result.URL = resp.Request.URL
	}
	return result, nil
}

// Do 保留所有 HTTP 状态供调用方解析。limit 为正时只读前 limit 字节。
func Do(client *http.Client, req *http.Request, limit int64) (Response, error) {
	resp, err := send(client, req)
	if err != nil {
		return Response{}, err
	}
	return read(req, resp, limit)
}

// Get 下载完整内容，超限拒绝而非截断。失败正文仅供调用方判断协议错误。
func Get(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) (operationresult.Result[Response], error) {
	var result operationresult.Result[Response]
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(rawURL), nil)
	if err != nil || req.URL.Host == "" || (req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		result.Status, result.Message = operationresult.InvalidArguments, "invalid HTTP URL"
		return result, nil
	}
	resp, err := send(client, req)
	if err != nil {
		return result, fmt.Errorf("download: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		result.Status = operationresult.Failed
		result.Message = fmt.Sprintf("download: HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
		result.Data, err = read(req, resp, 4096)
		return result, err
	}
	if resp.ContentLength > maxBytes {
		resp.Body.Close()
	} else {
		data, err := read(req, resp, maxBytes+1)
		if err != nil {
			return result, err
		}
		if int64(len(data.Body)) <= maxBytes {
			result.Status, result.Data = operationresult.Success, data
			return result, nil
		}
	}
	result.Status = operationresult.Rejected
	result.Message = fmt.Sprintf("download exceeds limit of %d bytes", maxBytes)
	return result, nil
}
