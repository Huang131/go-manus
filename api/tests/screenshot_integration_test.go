//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"testing"

	"github.com/Huang131/go-manus/api/internal/agent/tools"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/mq"
	"github.com/Huang131/go-manus/api/internal/repository"
	"github.com/Huang131/go-manus/api/internal/service"
	"github.com/Huang131/go-manus/api/internal/settings"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// 仅替换浏览器执行和模型，验证实际存储、回放、事件流和 HTTP 下载使用同一个文件。
type screenshotEngine struct{ data []byte }

func (s screenshotEngine) Acquire(settings.AgentSettings) (service.RunToolSet, error) {
	return &tools.ToolSet{}, nil
}
func (s screenshotEngine) Execute(ctx context.Context, input service.RunExecutionInput) (service.RunExecutionResult, error) {
	result := model.NewToolResult(map[string]any{"bytes": len(s.data)}).WithArtifact(tools.BrowserScreenshotArtifact, model.ToolArtifact{
		Filename: tools.BrowserScreenshotFilename, MimeType: tools.BrowserScreenshotMimeType, Data: s.data,
	})
	event := model.NewToolCalledEvent("c1", "browser", map[string]any{"action": "screenshot"}, result)
	err := input.EventPublisher.Publish(ctx, input.RunID, event)
	return service.RunExecutionResult{Kind: service.RunExecutionSucceeded, Text: "done"}, err
}

func TestScreenshotDeliveredThroughStreamAndHistory(t *testing.T) {
	ctx, cancel := NewTestContext()
	defer cancel()
	sessionID := createSessionForTest(t)
	defer CleanupSession(t, sessionID)
	repo := testRunRepository(t)
	run := newRunForTest(sessionID, uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	engine := screenshotEngine{data.Bytes()}
	trace := repository.NewRunTraceRepository(testDB)
	queue := mq.NewRedisStreamMessageQueue(testApp.Redis.Client)
	stream := service.RunEventStreamName(run.ID)
	defer queue.Clear(ctx, stream)
	publisher := service.NewRunTraceEventPublisher(trace, service.NewRedisRunEventPublisher(queue))
	executor := service.NewRunExecutorWithEventPublisher(service.NewRunService(repo), engine, engine, publisher)
	executor.SetArtifactFiles(testApp.FileService)
	handle, err := executor.Start(ctx, run.ExecutionTarget(), nil)
	require.NoError(t, err)
	require.NoError(t, handle.Wait(ctx))
	events, err := trace.ListByRunIDs(ctx, []string{run.ID})
	require.NoError(t, err)
	require.Len(t, events[run.ID], 1)
	var history model.ToolCalledEvent
	require.NoError(t, json.Unmarshal(events[run.ID][0].Data, &history))
	require.NotNil(t, history.Result)
	ref, ok := history.Result.Display["screenshot"].(map[string]any)
	require.True(t, ok)
	id, ok := ref["file_id"].(string)
	require.True(t, ok)
	require.NotEmpty(t, id)
	defer testApp.FileService.DeleteFile(ctx, id)
	_, live, err := queue.GetBlocking(ctx, stream, "0-0")
	require.NoError(t, err)
	raw, err := json.Marshal(live)
	require.NoError(t, err)
	var envelope model.Event
	require.NoError(t, json.Unmarshal(raw, &envelope))
	var liveEvent model.ToolCalledEvent
	require.NoError(t, json.Unmarshal(envelope.Data, &liveEvent))
	require.Equal(t, history.Result.Display, liveEvent.Result.Display)
	response := getJSON(t, "/api/files/"+id+"/download?session_id="+sessionID)
	assertOK(t, response)
	require.Equal(t, data.Bytes(), response.Body.Bytes())
}
