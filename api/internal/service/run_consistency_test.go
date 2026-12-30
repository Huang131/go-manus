package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Huang131/go-manus/api/internal/llm"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/settings"
)

func TestIdempotencyIncludesChosenModel(t *testing.T) {
	a, b := llm.WithModelID(context.Background(), "model-a"), llm.WithModelID(context.Background(), "model-b")
	store := newFakeRunStore()
	svc := NewRunService(store)
	req := CreateRunInput{SessionID: "s", IdempotencyKey: "k", SettingsSnapshot: settings.DefaultAgentSettings(), PromptHash: "p", Content: "report"}
	if _, err := svc.Create(a, req); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(a, req); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(b, req); err == nil {
		t.Error("same create key accepted another model")
	}
	store, _, q := waitingRunFixture()
	svc = NewRunService(store)
	reply := SubmitInputRequest{ReplyToMessageID: q.ID, Content: "yes", IdempotencyKey: "reply"}
	if _, err := svc.SubmitInput(a, q.RunID, reply); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SubmitInput(b, q.RunID, reply); err == nil {
		t.Error("same answer key accepted another model")
	}
}

func TestPersistProviderFailureCode(t *testing.T) {
	for code, cause := range map[string]error{"llm_stream_incomplete": llmcore.ErrIncompleteStream, "llm_timeout": &llmcore.ProviderError{Kind: llmcore.KindTimeout, Cause: context.DeadlineExceeded}, "llm_rate_limited": &llmcore.ProviderError{Kind: llmcore.KindRateLimit}} {
		s := newFakeRunStore()
		s.run = &model.Run{ID: "r", SessionID: "s", Status: model.RunStatusRunning}
		if err := NewRunService(s).Finish(context.Background(), "r", RunExecutionResult{Kind: RunExecutionFailed, Error: cause}); err != nil {
			t.Fatal(err)
		}
		if s.run.ErrorCode != code {
			t.Errorf("got %s want %s", s.run.ErrorCode, code)
		}
	}
}

type sequenceStore struct{}

func (sequenceStore) Append(_ context.Context, _ string, trace *model.RunTraceEvent) error {
	trace.Sequence = 7
	return nil
}
func TestTraceIdentityFlowsIntoRedis(t *testing.T) {
	queue := &runEventQueueStub{}
	pub := NewRunTraceEventPublisher(sequenceStore{}, NewRedisRunEventPublisher(queue))
	if err := pub.Publish(context.Background(), "run-1", model.NewWaitEvent()); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(queue.value.(model.Event).Data, &body); err != nil {
		t.Fatal(err)
	}
	if body["run_id"] != "run-1" || body["trace_sequence"] != float64(7) {
		t.Fatalf("missing persisted identity %v", body)
	}
}
