package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
)

type inputCommittedDuringList struct{ *fakeRunStore }

func (s *inputCommittedDuringList) ListMessages(ctx context.Context, id string) ([]*model.RunMessage, error) {
	next := *s.run
	next.Status = model.RunStatusRunning
	next.WaitingMessageID = ""
	s.run = &next
	return s.fakeRunStore.ListMessages(ctx, id)
}

func TestSubmitInputReadsStatusAfterIdempotencyHit(t *testing.T) {
	store, _, q := waitingRunFixture()
	store.messages = append(store.messages, &model.RunMessage{ID: "a", SessionID: q.SessionID, RunID: q.RunID, ReplyToMessageID: q.ID, Role: model.RoleUser, Content: "paid", IdempotencyKey: "retry"})
	res, err := NewRunService(&inputCommittedDuringList{store}).SubmitInput(t.Context(), q.RunID, SubmitInputRequest{Content: "paid", IdempotencyKey: "retry", ReplyToMessageID: q.ID})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("already_applied=%v start=%v returned=%s actual=%s", res.AlreadyApplied, res.StartExecution, res.Run.Status, store.run.Status)
	if !res.AlreadyApplied || res.StartExecution || res.Run.Status != store.run.Status {
		t.Error("response used obsolete status")
	}
}

type cancelBeforeReturningResult struct{ cancel context.CancelFunc }

func (r cancelBeforeReturningResult) Execute(ctx context.Context, in RunExecutionInput) (RunExecutionResult, error) {
	r.cancel()
	after := in.Snapshot.Clone()
	after.Budget.TotalTokens += 900
	after.Budget.LLMCalls++
	after.PlanID = "未提交的计划"
	return RunExecutionResult{Kind: RunExecutionSucceeded, Text: "迟到的正文", Snapshot: after}, nil
}

func TestCancelledEngineKeepsSpendOnly(t *testing.T) {
	for _, tc := range []struct {
		cause error
		kind  RunExecutionKind
	}{
		{context.Canceled, RunExecutionCancelled}, {errExecutorShutdown, RunExecutionInterrupted},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			e := NewRunExecutor(&executorStoreStub{}, &executorToolProviderStub{}, cancelBeforeReturningResult{func() { cancel(tc.cause) }})
			in := RunExecutionInput{Snapshot: model.RunExecutionSnapshot{PlanID: "保留原计划", Budget: model.RunExecutionBudget{TotalTokens: 100}}}
			out, err := e.executeEngine(ctx, in)
			if err != nil || out.Kind != tc.kind || out.Text != "" || out.Snapshot.PlanID != in.Snapshot.PlanID || out.Snapshot.Budget.TotalTokens != 1000 || out.Snapshot.Budget.LLMCalls != 1 {
				t.Fatalf("result=%+v err=%v", out, err)
			}
		})
	}
}

// 模拟上一轮的领取正在等数据库，这时新回答已提交到下一轮。
// 用已取消的上下文检查新请求是否进入等待，避免依赖 sleep 凑时序。
type roundLeaseStore struct {
	executorLeaseStoreStub
	entered, release chan struct{}
}

func (s *roundLeaseStore) ClaimExecution(ctx context.Context, target model.ExecutionTarget, owner string, ttl time.Duration) (*model.Run, bool, error) {
	if target.Status == model.RunStatusPending {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		return nil, false, nil
	}
	run, ok, err := s.executorLeaseStoreStub.ClaimExecution(ctx, target, owner, ttl)
	if ok {
		run.SnapshotRevision = target.SnapshotRevision
		run.ExecutionSnapshot.SnapshotRevision = target.SnapshotRevision
	}
	return run, ok, err
}

func TestResumeDoesNotReusePendingClaim(t *testing.T) {
	store := &roundLeaseStore{entered: make(chan struct{}), release: make(chan struct{})}
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, engine)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	first := make(chan error, 1)
	go func() { _, err := executor.Start(ctx, pendingTarget("run-1"), nil); first <- err }()
	select {
	case <-store.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	target := model.ExecutionTarget{RunID: "run-1", Status: model.RunStatusRunning, SnapshotRevision: 1, Fence: 1}
	// 已取消的请求只会退出等待，不能拿到旧句柄。
	stopped, stop := context.WithCancel(ctx)
	stop()
	if h, err := executor.Start(stopped, target, nil); err != context.Canceled || h != nil {
		t.Fatalf("reused stale claim: handle=%p err=%v", h, err)
	}
	close(store.release)
	handle, err := executor.Start(ctx, target, []llmcore.Message{{Role: model.RoleUser, ContentText: "只看已支付订单"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, handle)
	if engine.seen.Snapshot.SnapshotRevision != 1 || len(engine.seen.Messages) != 1 || engine.seen.Messages[0].ContentText != "只看已支付订单" {
		t.Fatalf("wrong round: %+v", engine.seen)
	}
}

func TestFinishDistinguishesRunBudgetFromProviderTimeout(t *testing.T) {
	store := newFakeRunStore()
	store.run = &model.Run{ID: "run-1", SessionID: "s", Status: model.RunStatusRunning}
	if err := NewRunService(store).Finish(t.Context(), store.run.ID, RunExecutionResult{
		Kind: RunExecutionFailed, Error: fmt.Errorf("%w: execution duration exceeded", ErrRunBudgetExceeded),
	}); err != nil {
		t.Fatal(err)
	}
	if store.run.ErrorCode != "run_budget_exceeded" {
		t.Fatalf("error code=%q", store.run.ErrorCode)
	}
}
