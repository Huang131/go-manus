package service

import (
	"bytes"
	"context"
	"maps"

	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/pkg/logger"
)

// SetArtifactFiles 在启动执行器前配置工具产物的存储。
func (e *RunExecutor) SetArtifactFiles(files FileService) { e.artifactFiles = files }

type artifactPublisher struct {
	sessionID string
	files     FileService
	next      RunEventPublisher
}

func (p *artifactPublisher) Publish(ctx context.Context, runID string, event model.BaseEvent) error {
	called, ok := event.(*model.ToolCalledEvent)
	if !ok || called.Result == nil || len(called.Result.Artifacts) == 0 {
		return p.next.Publish(ctx, runID, event)
	}
	// Agent 同时用原始结果构造下一轮模型消息，只改发给 trace 和 SSE 的副本。
	out, result := *called, *called.Result
	out.Result = &result
	result.Artifacts = nil
	result.Display = maps.Clone(result.Display)
	for name, artifact := range called.Result.Artifacts {
		delete(result.Display, name)
		file, err := p.files.UploadFile(ctx, p.sessionID, artifact.Filename, bytes.NewReader(artifact.Data), int64(len(artifact.Data)), artifact.MimeType)
		if err != nil || file == nil || file.SessionID != p.sessionID || file.ID == "" {
			logger.WarnContext(ctx, "工具产物保存失败", logger.String("run_id", runID), logger.String("artifact", name), logger.Err(err))
			result.WithDisplay(name+"_error", "文件保存失败，暂时无法预览")
			continue
		}
		result.WithDisplay(name, map[string]any{"file_id": file.ID, "filename": file.Filename, "mime_type": file.MimeType, "size": file.Size})
	}
	return p.next.Publish(ctx, runID, &out)
}
