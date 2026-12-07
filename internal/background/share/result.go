package share

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"elbot/internal/delivery"
	"elbot/internal/llm"
	"elbot/internal/media"
	"elbot/internal/workspace"
)

type reportJSON struct {
	Completed      bool            `json:"completed"`
	NeedReport     bool            `json:"need_report"`
	Report         string          `json:"report"`
	ReportSegments []reportSegment `json:"report_segments,omitempty"`
}

type reportSegment struct {
	Type     llm.MessageSegmentType `json:"type"`
	URL      string                 `json:"url,omitempty"`
	Path     string                 `json:"path,omitempty"`
	MediaID  string                 `json:"media,omitempty"`
	Name     string                 `json:"name,omitempty"`
	MIMEType string                 `json:"mime_type,omitempty"`
}

func ParseJSONResult(text string) (JSONResult, error) {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end < start {
		return JSONResult{}, fmt.Errorf("json object not found")
	}
	var raw reportJSON
	if err := json.Unmarshal([]byte(text[start:end+1]), &raw); err != nil {
		return JSONResult{}, err
	}
	result := JSONResult{Completed: raw.Completed, NeedReport: raw.NeedReport, Report: raw.Report}
	for i, segment := range raw.ReportSegments {
		var kind delivery.Kind
		switch segment.Type {
		case llm.SegmentImage:
			kind = delivery.KindImage
		case llm.SegmentFile:
			kind = delivery.KindFile
		default:
			return JSONResult{}, fmt.Errorf("report segment %d: unsupported type %q", i, segment.Type)
		}
		out := delivery.Output{Kind: kind, Name: segment.Name, Source: delivery.Source{MIMEType: segment.MIMEType}}
		path, address := strings.TrimSpace(segment.Path), strings.TrimSpace(segment.URL)
		count := 0
		for _, v := range []string{segment.MediaID, path, address} {
			if v != "" {
				count++
			}
		}
		if count != 1 {
			return JSONResult{}, fmt.Errorf("report segment %d: exactly one of media, path or url is required", i)
		}
		switch {
		case segment.MediaID != "":
			if !media.ValidID(segment.MediaID) {
				return JSONResult{}, fmt.Errorf("report segment %d: invalid media ID: %q", i, segment.MediaID)
			}
			out.Source.MediaID = segment.MediaID
		case path != "":
			path, err := workspace.NormalizeRestrictedPath(path)
			if err != nil {
				return JSONResult{}, fmt.Errorf("report segment %d: invalid local path: %w", i, err)
			}
			out.Source.Path = path
		case address != "":
			u, err := url.Parse(address)
			if err != nil || u.Host == "" {
				return JSONResult{}, fmt.Errorf("report segment %d: url must be an absolute HTTP(S) URL", i)
			}
			u.Scheme = strings.ToLower(u.Scheme)
			if u.Scheme != "http" && u.Scheme != "https" {
				return JSONResult{}, fmt.Errorf("report segment %d: url must be an absolute HTTP(S) URL", i)
			}
			out.Source.URL = u.String()
		}
		result.ReportSegments = append(result.ReportSegments, out)
	}
	return result, nil
}

// MarshalJSON 保留来源字段，不暴露内部发送结构。
func (r JSONResult) MarshalJSON() ([]byte, error) {
	segments := make([]reportSegment, 0, len(r.ReportSegments))
	for _, out := range r.ReportSegments {
		segments = append(segments, reportSegment{Type: llm.MessageSegmentType(out.Kind), Name: out.Name, MIMEType: out.Source.MIMEType, MediaID: out.Source.MediaID, Path: out.Source.Path, URL: out.Source.URL})
	}
	return json.Marshal(reportJSON{
		Completed: r.Completed, NeedReport: r.NeedReport, Report: r.Report, ReportSegments: segments,
	})
}

func DefaultJSONRetryPrompt() string {
	return "格式错误。只输出严格 JSON：{\"completed\":true,\"need_report\":false,\"report\":\"\",\"report_segments\":[]}。need_report 表示是否需要向目标平台汇报；成功、失败或阻塞都可以请求汇报。report_segments 可选，path（相对路径）、url（HTTP(S) URL）、media（已有媒体 ID）三选一；远程 URL 不会下载。后台任务的本地附件路径必须基于任务工作目录，使用相对路径；不得使用绝对路径、~、冒号或 .. 路径段。"
}
