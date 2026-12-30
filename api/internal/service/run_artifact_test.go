package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Huang131/go-manus/api/internal/model"
)

type screenshotStore struct {
	FileService
	session, name, mime, data string
	err                       error
}

func (s *screenshotStore) UploadFile(_ context.Context, session, name string, r io.Reader, size int64, mime string) (*model.File, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	s.session, s.name, s.mime, s.data = session, name, mime, string(data)
	if s.err != nil {
		return nil, s.err
	}
	return &model.File{ID: "file-1", SessionID: session, Filename: name, Size: size, MimeType: mime}, nil
}

type screenshotTrace struct{ payload []byte }

func (s *screenshotTrace) Append(_ context.Context, _ string, trace *model.RunTraceEvent) error {
	s.payload = trace.Data
	trace.Sequence = 1
	return nil
}

func TestRunScreenshotReferenceInTraceAndStream(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"stored", nil}, {"offline", errors.New("storage offline")}} {
		t.Run(tc.name, func(t *testing.T) {
			files := &screenshotStore{err: tc.err}
			queue := &runEventQueueStub{}
			trace := &screenshotTrace{}
			publisher := NewRunTraceEventPublisher(trace, NewRedisRunEventPublisher(queue))
			engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
			executor := NewRunExecutorWithEventPublisher(&executorStoreStub{}, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, engine, publisher)
			executor.SetArtifactFiles(files)
			h, err := executor.Start(t.Context(), pendingTarget("run-1"), nil)
			if err != nil {
				t.Fatal(err)
			}
			waitExecutorDone(t, h)
			const png = "private-png-content"
			result := model.NewToolResult(map[string]any{"bytes": len(png)}).WithDisplay("title", "orders").WithArtifact("screenshot", model.ToolArtifact{Filename: "screenshot.png", MimeType: "image/png", Data: []byte(png)})
			event := model.NewToolCalledEvent("c1", "browser", map[string]any{"action": "screenshot"}, result)
			if err := engine.seen.EventPublisher.Publish(t.Context(), "run-1", event); err != nil {
				t.Fatal(err)
			}
			if files.session != "session-1" || files.data != png || files.mime != "image/png" || files.name != "screenshot.png" {
				t.Fatalf("wrong artifact upload: %+v", files)
			}
			if len(result.Display) != 1 || len(result.Artifacts) != 1 || strings.Contains(result.LLMJSON(), "file-1") {
				t.Fatal("publisher mutated shared result")
			}
			for _, payload := range [][]byte{trace.payload, queue.value.(model.Event).Data} {
				var ev model.ToolCalledEvent
				if err := json.Unmarshal(payload, &ev); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(payload), png) || strings.Contains(string(payload), base64.StdEncoding.EncodeToString([]byte(png))) || ev.Result.Display["title"] != "orders" {
					t.Fatalf("bad payload %s", payload)
				}
				ref, ok := ev.Result.Display["screenshot"].(map[string]interface{})
				if tc.err == nil {
					if !ok || ref["file_id"] != "file-1" || ref["size"] != float64(len(png)) {
						t.Fatalf("missing reference %s", payload)
					}
				} else if ok || ev.Result.Display["screenshot_error"] == nil || strings.Contains(string(payload), tc.err.Error()) {
					t.Fatalf("invalid failure %s", payload)
				}
			}
		})
	}
}
