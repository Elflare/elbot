package object

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"elbot/internal/events"
	"elbot/internal/httpx"
	"elbot/internal/operationresult"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"elbot/internal/media/share"
	"elbot/internal/storage"
)

// ImportBytes 直接归档现有字节，不再经 Reader 复制。
func (m *Manager) ImportBytes(ctx context.Context, data []byte, input share.Input, limits share.ImportLimits) (operationresult.Result[share.MediaInfo], error) {
	return m.importData(ctx, data, input, m.importLimit(limits))
}

func (m *Manager) importLimit(limits share.ImportLimits) int64 {
	if limits.MaxImportBytes > 0 {
		return min(limits.MaxImportBytes, m.options.MaxImportBytes)
	}
	return m.options.MaxImportBytes
}

// ImportURL 只给下载阶段设置超时，归档仍使用调用方的上下文。
func (m *Manager) ImportURL(ctx context.Context, rawURL string, input share.Input, limits share.ImportLimits) (operationresult.Result[share.MediaInfo], error) {
	if limits.DownloadTimeout <= 0 {
		limits.DownloadTimeout = m.options.DownloadTimeout
	}
	maxBytes := m.importLimit(limits)
	client := &http.Client{Timeout: limits.DownloadTimeout}
	download, err := httpx.Get(ctx, client, rawURL, maxBytes)
	if err != nil || download.Status != operationresult.Success {
		return operationresult.Result[share.MediaInfo]{Status: download.Status, Message: download.Message}, err
	}
	rawURL = strings.TrimSpace(rawURL)
	input.Source.URL = cmp.Or(input.Source.URL, rawURL)
	input.MIMEType = cmp.Or(input.MIMEType, download.Data.Header.Get("Content-Type"))
	input.Name = cmp.Or(input.Name, rawURL)
	return m.importData(ctx, download.Data.Body, input, maxBytes)
}

// ImportFile 打开普通文件并归档，调用方负责其业务路径范围。
func (m *Manager) ImportFile(ctx context.Context, path string, input share.Input, limits share.ImportLimits) (operationresult.Result[share.MediaInfo], error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return operationresult.Result[share.MediaInfo]{Status: operationresult.NotFound, Message: fmt.Sprintf("media source %q not found", path)}, nil
	}
	if err != nil {
		return operationresult.Result[share.MediaInfo]{}, fmt.Errorf("open media source: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return operationresult.Result[share.MediaInfo]{}, fmt.Errorf("stat media source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return operationresult.Result[share.MediaInfo]{Status: operationresult.InvalidTarget, Message: "media source is not a regular file"}, nil
	}
	if input.Name == "" {
		input.Name = filepath.Base(path)
	}
	return m.ImportReader(ctx, file, info.Size(), input, limits)
}

// ImportReader 在限制内读取、识别类型、按需压缩、生成内容 ID 并归档。
// 输入由调用方关闭；同步读取在开始及进入对象提交阶段检查取消。
func (m *Manager) ImportReader(ctx context.Context, input io.Reader, size int64, spec share.Input, limits share.ImportLimits) (operationresult.Result[share.MediaInfo], error) {
	if err := ctx.Err(); err != nil {
		return operationresult.Result[share.MediaInfo]{}, err
	}
	maxBytes := m.importLimit(limits)
	if size > maxBytes {
		return operationresult.Result[share.MediaInfo]{Status: operationresult.Rejected, Message: fmt.Sprintf("media exceeds import limit of %d bytes", maxBytes)}, nil
	}
	data, err := io.ReadAll(io.LimitReader(input, maxBytes+1))
	if err != nil {
		return operationresult.Result[share.MediaInfo]{}, fmt.Errorf("read media: %w", err)
	}
	return m.importData(ctx, data, spec, maxBytes)
}

func (m *Manager) importData(ctx context.Context, data []byte, spec share.Input, maxBytes int64) (operationresult.Result[share.MediaInfo], error) {
	if err := ctx.Err(); err != nil {
		return operationresult.Result[share.MediaInfo]{}, err
	}
	size := int64(len(data))
	if size > maxBytes {
		return operationresult.Result[share.MediaInfo]{Status: operationresult.Rejected, Message: fmt.Sprintf("media exceeds import limit of %d bytes", maxBytes)}, nil
	}
	spec = sanitizeInput(spec)
	detected := http.DetectContentType(data)
	if strings.HasPrefix(detected, "image/") {
		spec.MIMEType = detected
	}
	if spec.MIMEType == "" || spec.MIMEType == "application/octet-stream" {
		spec.MIMEType = mime.TypeByExtension(filepath.Ext(spec.Name))
	}
	if spec.MIMEType == "" {
		spec.MIMEType = detected
	}
	var err error
	spec.MIMEType, _, err = mime.ParseMediaType(spec.MIMEType)
	if err != nil {
		return operationresult.Result[share.MediaInfo]{Status: operationresult.InvalidArguments, Message: fmt.Sprintf("invalid media MIME type: %v", err)}, nil
	}
	if strings.HasPrefix(spec.MIMEType, "image/") && shouldCompressImage(data, m.options.Media) {
		compressed, err := compressImage(data, m.options.Media.LLMImageCompressionThresholdBytes, m.options.Media.LLMImageMaxLength)
		if err != nil {
			return operationresult.Result[share.MediaInfo]{}, fmt.Errorf("compress imported image: %w", err)
		}
		if compressed.Status != operationresult.Success {
			return operationresult.Result[share.MediaInfo]{Status: compressed.Status, Message: compressed.Message}, nil
		}
		data = compressed.Data
		size = int64(len(data))
		if size > maxBytes {
			return operationresult.Result[share.MediaInfo]{Status: operationresult.Rejected, Message: fmt.Sprintf("compressed media exceeds import limit of %d bytes", maxBytes)}, nil
		}
		spec.Name = compressedName(spec.Name)
		spec.MIMEType = "image/jpeg"
	}
	sum := sha256.Sum256(data)
	id := fmt.Sprintf("%s%x", share.IDPrefix, sum)
	unlock, err := m.objects.acquire(ctx, id)
	if err != nil {
		return operationresult.Result[share.MediaInfo]{}, err
	}
	defer unlock()
	if existing, err := m.media.GetMedia(ctx, id); err == nil {
		if err := m.media.Touch(ctx, id, m.options.Now()); err != nil {
			return operationresult.Result[share.MediaInfo]{}, err
		}
		return operationresult.Result[share.MediaInfo]{Status: operationresult.Success, Data: mediaInfo(existing)}, nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return operationresult.Result[share.MediaInfo]{}, err
	}
	now := m.options.Now()
	item := &storage.Media{ID: id, Name: spec.Name, MIMEType: spec.MIMEType, Size: size, Backend: m.options.Backend,
		SourcePlatform: spec.Source.Platform, SourceURL: spec.Source.URL, SourceFileID: spec.Source.FileID, CreatedAt: now, LastAccessedAt: now}
	backend, err := m.backendForStoredMedia(item)
	if err != nil {
		return operationresult.Result[share.MediaInfo]{}, err
	}
	location, err := backend.Put(ctx, id, bytes.NewReader(data), size, item.MIMEType)
	if err != nil {
		return operationresult.Result[share.MediaInfo]{}, err
	}
	if item.Backend == "s3" {
		item.ObjectKey = location
	} else {
		item.LocalPath = location
	}
	if err := m.media.CreateMedia(ctx, item); err != nil {
		removeUnrecordedObject(backend, location)
		return operationresult.Result[share.MediaInfo]{}, err
	}
	return operationresult.Result[share.MediaInfo]{Status: operationresult.Success, Data: mediaInfo(item)}, nil
}

func removeUnrecordedObject(backend share.Backend, location string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := backend.Remove(ctx, location); err != nil {
		events.Log(ctx, events.LogRecord{Category: events.LogCategoryLog, Level: slog.LevelWarn, EventName: "media_cleanup_failed", Module: "media", Content: err.Error(), Identity: events.LogIdentityFromContext(ctx), ResultStatus: events.LogStatus(err)})
	}
}

// sanitizeInput 是展示名称与来源事实的唯一清理入口。
func sanitizeInput(input share.Input) share.Input {
	input.Name = share.SanitizeName(input.Name)
	input.MIMEType = strings.TrimSpace(input.MIMEType)
	input.Source.URL = sanitizeSourceURL(input.Source.URL)
	input.Source.FileID = sanitizeSourceFileID(input.Source.FileID)
	return input
}

// sanitizeSourceURL 仅保留不含凭据、查询及片段的 HTTP 地址。
func sanitizeSourceURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
		return ""
	}
	for _, component := range strings.Split(parsed.Path, "/") {
		if strings.HasPrefix(strings.ToLower(component), "bot") && strings.Contains(component, ":") {
			return ""
		}
	}
	return parsed.String()
}

// sanitizeSourceFileID 保留平台标识，不持久化 URL、内联内容或本地路径。
func sanitizeSourceFileID(id string) string {
	id = strings.TrimSpace(id)
	lower := strings.ToLower(id)
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "base64:") || strings.ContainsAny(id, "/\\") {
		return ""
	}
	if parsed, err := url.Parse(id); err == nil {
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https", "file":
			return ""
		}
	}
	if len(id) >= 2 && id[1] == ':' && ((id[0] >= 'a' && id[0] <= 'z') || (id[0] >= 'A' && id[0] <= 'Z')) {
		return ""
	}
	return id
}
