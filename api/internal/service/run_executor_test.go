package service

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Huang131/go-manus/api/internal/agent/attachment"
	toolspkg "github.com/Huang131/go-manus/api/internal/agent/tools"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/settings"
)

type executorStoreStub struct {
	mu         sync.Mutex
	status     model.RunStatus
	steps      []string
	finishErr  error
	waitingErr error
	finished   chan struct{}
}

type executorLeaseStoreStub struct {
	executorStoreStub
	mu            sync.Mutex
	claimed       bool
	claimOwner    string
	claimFence    int64
	renewed       chan struct{}
	renewOnce     sync.Once
	finishedOwner string
	finishedFence int64
}

func (s *executorLeaseStoreStub) ClaimExecution(_ context.Context, target model.ExecutionTarget, owner string, _ time.Duration) (*model.Run, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimed {
		return nil, false, nil
	}
	s.claimed = true
	s.claimOwner = owner
	s.claimFence = 1
	return &model.Run{ID: target.RunID, SessionID: "session-1", Status: model.RunStatusRunning, ExecutionOwner: owner, ExecutionFence: s.claimFence, SettingsSnapshot: settings.AgentSettings{MaxIterations: 10, MaxRetries: 3, MaxSearchResults: 10}}, true, nil
}

func (s *executorLeaseStoreStub) RenewExecution(_ context.Context, runID, owner string, fence int64, _ time.Duration) (bool, error) {
	s.mu.Lock()
	valid := s.claimed && s.claimOwner == owner && s.claimFence == fence && runID == "run-1"
	s.mu.Unlock()
	if valid && s.renewed != nil {
		s.renewOnce.Do(func() { close(s.renewed) })
	}
	return valid, nil
}

func (s *executorLeaseStoreStub) ReleaseExecution(_ context.Context, _ string, owner string, fence int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claimed && s.claimOwner == owner && s.claimFence == fence, nil
}

func (s *executorLeaseStoreStub) SaveWaitingInputWithLease(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage, owner string, fence int64) error {
	s.mu.Lock()
	valid := s.claimed && s.claimOwner == owner && s.claimFence == fence
	s.mu.Unlock()
	if !valid {
		return ErrExecutionLeaseLost
	}
	return s.executorStoreStub.SaveWaitingInput(ctx, runID, snapshot, question)
}

func (s *executorLeaseStoreStub) FinishWithLease(ctx context.Context, runID string, result RunExecutionResult, owner string, fence int64) error {
	s.mu.Lock()
	valid := s.claimed && s.claimOwner == owner && s.claimFence == fence
	if valid {
		s.finishedOwner = owner
		s.finishedFence = fence
	}
	s.mu.Unlock()
	if !valid {
		return ErrExecutionLeaseLost
	}
	return s.executorStoreStub.Finish(ctx, runID, result)
}

func (s *executorStoreStub) Start(_ context.Context, _ string) (*model.Run, error) {
	s.record("start")
	return &model.Run{
		ID: "run-1", SessionID: "session-1", Status: model.RunStatusRunning,
		SettingsSnapshot: settings.AgentSettings{MaxIterations: 10, MaxRetries: 3, MaxSearchResults: 10},
	}, nil
}

func (s *executorStoreStub) SaveWaitingInput(_ context.Context, _ string, _ model.RunExecutionSnapshot, _ *model.RunMessage) error {
	s.record("waiting")
	if s.waitingErr != nil {
		return s.waitingErr
	}
	s.status = model.RunStatusWaitingInput
	return nil
}

func (s *executorStoreStub) Finish(_ context.Context, _ string, result RunExecutionResult) error {
	s.record("finish:" + string(result.Kind))
	if s.finishErr != nil {
		return s.finishErr
	}
	s.status = runStatusForResult(result.Kind)
	if s.finished != nil {
		close(s.finished)
	}
	return nil
}

func runStatusForResult(kind RunExecutionKind) model.RunStatus {
	switch kind {
	case RunExecutionSucceeded:
		return model.RunStatusSucceeded
	case RunExecutionCancelled:
		return model.RunStatusCancelled
	case RunExecutionInterrupted:
		return model.RunStatusInterrupted
	default:
		return model.RunStatusFailed
	}
}

func (s *executorStoreStub) RequestCancel(_ context.Context, _ string) (*model.Run, error) {
	s.record("request_cancel")
	s.status = model.RunStatusCancelling
	return &model.Run{ID: "run-1", Status: model.RunStatusCancelling}, nil
}

func (s *executorStoreStub) ReconcileCancelling(_ context.Context, _ string) (*model.Run, error) {
	s.record("reconcile")
	s.status = model.RunStatusCancelled
	return &model.Run{ID: "run-1", Status: model.RunStatusCancelled}, nil
}

func (s *executorStoreStub) record(step string) {
	s.mu.Lock()
	s.steps = append(s.steps, step)
	s.mu.Unlock()
}

func (s *executorStoreStub) events() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.steps...)
}

type executorToolSetStub struct {
	released chan struct{}
	once     sync.Once
}

func (s *executorToolSetStub) Tools() []toolspkg.Tool { return nil }

func (s *executorToolSetStub) Release() {
	s.once.Do(func() { close(s.released) })
}

type executorToolProviderStub struct {
	set *executorToolSetStub
	err error
}

func (p *executorToolProviderStub) Acquire(_ settings.AgentSettings) (RunToolSet, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.set == nil {
		return nil, nil
	}
	return p.set, nil
}

type blockingToolProvider struct {
	set     *executorToolSetStub
	started chan struct{}
	release chan struct{}
}

func (p *blockingToolProvider) Acquire(settings.AgentSettings) (RunToolSet, error) {
	close(p.started)
	<-p.release
	return p.set, nil
}

type cancelBarrierStore struct {
	executorStoreStub
	requestStarted chan struct{}
	releaseRequest chan struct{}
}

func (s *cancelBarrierStore) RequestCancel(ctx context.Context, runID string) (*model.Run, error) {
	close(s.requestStarted)
	<-s.releaseRequest
	return s.executorStoreStub.RequestCancel(ctx, runID)
}

type strictStartCancellationStore struct {
	executorStoreStub
}

type activeLeaseCancelStore struct {
	executorStoreStub
	reconciled bool
}

func (s *activeLeaseCancelStore) RequestCancel(ctx context.Context, runID string) (*model.Run, error) {
	s.executorStoreStub.RequestCancel(ctx, runID)
	leaseUntil := time.Now().UTC().Add(time.Minute)
	return &model.Run{ID: runID, Status: model.RunStatusCancelling, ExecutionOwner: "other-instance", ExecutionLeaseUntil: &leaseUntil}, nil
}

func (s *activeLeaseCancelStore) ReconcileCancelling(ctx context.Context, runID string) (*model.Run, error) {
	s.reconciled = true
	return s.executorStoreStub.ReconcileCancelling(ctx, runID)
}

type blockingStartStore struct {
	executorStoreStub
	started chan struct{}
	release chan struct{}
	err     error
}

func (s *blockingStartStore) Start(ctx context.Context, runID string) (*model.Run, error) {
	close(s.started)
	<-s.release
	if s.err != nil {
		return nil, s.err
	}
	return s.executorStoreStub.Start(ctx, runID)
}

func (s *strictStartCancellationStore) ReconcileCancelling(ctx context.Context, runID string) (*model.Run, error) {
	if s.status != model.RunStatusCancelling {
		return nil, errors.New("run is not cancelling")
	}
	return s.executorStoreStub.ReconcileCancelling(ctx, runID)
}

// retryStartCancellationStore 模拟启动已置为 running 后，首次取消写入遇到瞬时存储故障。
type retryStartCancellationStore struct {
	executorStoreStub
	requestAttempts int
}

func (s *retryStartCancellationStore) Start(ctx context.Context, runID string) (*model.Run, error) {
	run, err := s.executorStoreStub.Start(ctx, runID)
	if err == nil {
		s.status = model.RunStatusRunning
	}
	return run, err
}

func (s *retryStartCancellationStore) RequestCancel(ctx context.Context, runID string) (*model.Run, error) {
	s.requestAttempts++
	s.record("request_cancel")
	if s.requestAttempts == 1 {
		return nil, errors.New("temporary write failure")
	}
	s.status = model.RunStatusCancelling
	return &model.Run{ID: runID, Status: model.RunStatusCancelling}, nil
}

// retryStartReconciliationStore 模拟启动补偿已持久化 cancelling，
// 但首次收敛 cancelled 时遇到瞬时存储错误。
type retryStartReconciliationStore struct {
	executorStoreStub
	reconcileAttempts int
}

func (s *retryStartReconciliationStore) ReconcileCancelling(ctx context.Context, runID string) (*model.Run, error) {
	s.reconcileAttempts++
	s.record("reconcile")
	if s.reconcileAttempts == 1 {
		return nil, errors.New("temporary reconciliation failure")
	}
	s.status = model.RunStatusCancelled
	return &model.Run{ID: runID, Status: model.RunStatusCancelled}, nil
}

// startErrorAfterTransitionStore 模拟状态迁移已成功，但读取最新 Run 时返回错误。
type startErrorAfterTransitionStore struct {
	strictStartCancellationStore
}

func (s *startErrorAfterTransitionStore) Start(ctx context.Context, runID string) (*model.Run, error) {
	run, err := s.executorStoreStub.Start(ctx, runID)
	if err != nil {
		return run, err
	}
	return run, errors.New("refresh started run failed")
}

// persistenceContextStore 记录终态写入收到的上下文，用于守护取消后持久化仍有时间上限的契约。
type persistenceContextStore struct {
	executorStoreStub
	persistenceCtx context.Context
	persistenceErr error
}

func (s *persistenceContextStore) Finish(ctx context.Context, runID string, result RunExecutionResult) error {
	s.persistenceCtx = ctx
	s.persistenceErr = ctx.Err()
	return s.executorStoreStub.Finish(ctx, runID, result)
}

type persistenceTimeoutStore struct {
	executorStoreStub
	finishCtx     context.Context
	finishErr     error
	failureCtxErr error
	failure       RunExecutionResult
}

func (s *persistenceTimeoutStore) Finish(ctx context.Context, _ string, result RunExecutionResult) error {
	if result.Kind == RunExecutionFailed {
		s.failureCtxErr, s.failure = ctx.Err(), result
		return nil
	}
	s.finishCtx = ctx
	<-ctx.Done()
	s.finishErr = ctx.Err()
	return ctx.Err()
}

type executorEngineStub struct {
	result        RunExecutionResult
	err           error
	panic         bool
	seen          RunExecutionInput
	started       chan struct{}
	waitForCancel bool
	startedOnce   sync.Once
}

type leaseHeartbeatEngine struct {
	renewed <-chan struct{}
}

func (e leaseHeartbeatEngine) Execute(ctx context.Context, _ RunExecutionInput) (RunExecutionResult, error) {
	select {
	case <-e.renewed:
		return RunExecutionResult{Kind: RunExecutionSucceeded}, nil
	case <-ctx.Done():
		return RunExecutionResult{Kind: RunExecutionCancelled, Error: ctx.Err()}, nil
	}
}

// waitingPersistenceBarrierStore 固定 waiting_input 已进入持久化、但尚未提交的窗口。
// 这个窗口正是回答请求可能误复用旧执行句柄的竞态位置。
type waitingPersistenceBarrierStore struct {
	executorStoreStub
	waitingStarted chan struct{}
	releaseWaiting chan struct{}
}

func (s *waitingPersistenceBarrierStore) SaveWaitingInput(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage) error {
	close(s.waitingStarted)
	select {
	case <-s.releaseWaiting:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.executorStoreStub.SaveWaitingInput(ctx, runID, snapshot, question)
}

type waitingThenSuccessEngine struct {
	mu            sync.Mutex
	calls         int
	firstStarted  chan struct{}
	secondStarted chan struct{}
}

func (e *waitingThenSuccessEngine) Execute(context.Context, RunExecutionInput) (RunExecutionResult, error) {
	e.mu.Lock()
	e.calls++
	call := e.calls
	e.mu.Unlock()
	switch call {
	case 1:
		close(e.firstStarted)
		return RunExecutionResult{
			Kind: RunExecutionWaitingInput,
			Snapshot: model.RunExecutionSnapshot{
				SnapshotRevision: 1,
				PlanID:           "plan-1",
				CurrentStepID:    "step-1",
				Steps:            []model.RunStepSnapshot{{ID: "step-1", Status: model.RunStepStatusRunning}},
				WaitingCheckpoint: &model.WaitingCheckpoint{
					QuestionMessageID: "question-1",
					StepID:            "step-1",
					ResumeMode:        model.ResumeModeContinueStep,
				},
			},
			Question: &model.RunMessage{ID: "question-1", RunID: "run-1", SessionID: "session-1", Role: model.RoleAssistant, Content: "confirm"},
		}, nil
	case 2:
		close(e.secondStarted)
		return RunExecutionResult{Kind: RunExecutionSucceeded}, nil
	default:
		return RunExecutionResult{Kind: RunExecutionFailed, Error: errors.New("unexpected engine invocation")}, nil
	}
}

func (e *waitingThenSuccessEngine) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

type cancellationRaceStore struct {
	mu            sync.Mutex
	status        model.RunStatus
	events        []string
	finishStarted chan struct{}
	releaseFinish chan struct{}
}

func (s *cancellationRaceStore) Start(context.Context, string) (*model.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "start")
	s.status = model.RunStatusRunning
	return &model.Run{ID: "run-1", SessionID: "session-1", Status: s.status}, nil
}

func (s *cancellationRaceStore) SaveWaitingInput(context.Context, string, model.RunExecutionSnapshot, *model.RunMessage) error {
	return nil
}

func (s *cancellationRaceStore) Finish(_ context.Context, _ string, result RunExecutionResult) error {
	s.mu.Lock()
	s.events = append(s.events, "finish:"+string(result.Kind))
	s.mu.Unlock()
	close(s.finishStarted)
	<-s.releaseFinish
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == model.RunStatusCancelling {
		return errors.New("run cannot finish after cancellation")
	}
	s.status = runStatusForResult(result.Kind)
	return nil
}

func (s *cancellationRaceStore) RequestCancel(context.Context, string) (*model.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "request_cancel")
	s.status = model.RunStatusCancelling
	return &model.Run{ID: "run-1", Status: s.status}, nil
}

func (s *cancellationRaceStore) ReconcileCancelling(context.Context, string) (*model.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "reconcile")
	s.status = model.RunStatusCancelled
	return &model.Run{ID: "run-1", Status: s.status}, nil
}

func (s *cancellationRaceStore) snapshot() (model.RunStatus, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, append([]string(nil), s.events...)
}

func (e *executorEngineStub) Execute(ctx context.Context, input RunExecutionInput) (RunExecutionResult, error) {
	e.seen = input
	if e.started != nil {
		e.startedOnce.Do(func() { close(e.started) })
	}
	if e.waitForCancel {
		<-ctx.Done()
	}
	if e.panic {
		panic("engine panic")
	}
	return e.result, e.err
}

func TestRunExecutorPassesAttachmentContextsToEngine(t *testing.T) {
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	executor := NewRunExecutor(
		&executorStoreStub{},
		&executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}},
		engine,
	)
	contexts := []attachment.FileContext{{Filename: "report.txt", Content: "正文"}}
	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil, contexts)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := handle.Wait(context.Background()); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if len(engine.seen.AttachmentContexts) != 1 || engine.seen.AttachmentContexts[0].Content != "正文" {
		t.Fatalf("Engine attachment contexts = %+v, want loaded attachment body", engine.seen.AttachmentContexts)
	}
}

type attachmentReaderForRunStub struct{}

func (attachmentReaderForRunStub) DownloadAttachment(context.Context, string, string) (toolspkg.AttachmentInfo, io.ReadCloser, error) {
	return toolspkg.AttachmentInfo{}, io.NopCloser(strings.NewReader("正文")), nil
}

func TestRunExecutorScopesAttachmentToolToCurrentContexts(t *testing.T) {
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	executor := NewRunExecutor(&executorStoreStub{}, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, engine)
	executor.SetAttachmentReader(attachmentReaderForRunStub{})
	contexts := []attachment.FileContext{{FileID: "selected-file", Filename: "selected.txt"}}
	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil, contexts)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := handle.Wait(context.Background()); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	var attachmentTool toolspkg.Tool
	for _, tool := range engine.seen.Tools {
		if tool.Name() == toolspkg.ToolNameAttachment {
			attachmentTool = tool
		}
	}
	if attachmentTool == nil {
		t.Fatal("attachment tool missing for explicitly selected file")
	}
	result, err := attachmentTool.Invoke(context.Background(), map[string]interface{}{"file_id": "unselected-file"})
	if err != nil || result.Success {
		t.Fatalf("unselected file result=%+v err=%v", result, err)
	}
}

func TestRunExecutorDuplicateStartReusesInFlightHandle(t *testing.T) {
	store := &blockingStartStore{started: make(chan struct{}), release: make(chan struct{})}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}})

	firstResult := make(chan struct {
		handle *RunExecutionHandle
		err    error
	}, 1)
	go func() {
		handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
		firstResult <- struct {
			handle *RunExecutionHandle
			err    error
		}{handle: handle, err: err}
	}()
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("first Start() did not reach persistence")
	}

	second, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatalf("duplicate Start() error = %v, want shared handle", err)
	}
	if second == nil {
		t.Fatal("duplicate Start() handle = nil")
	}
	close(store.release)
	first := <-firstResult
	if first.err != nil {
		t.Fatalf("first Start() error = %v", first.err)
	}
	if first.handle != second {
		t.Fatal("duplicate Start() did not return the in-flight handle")
	}
	waitExecutorDone(t, second)
	if got, want := store.events(), []string{"start", "finish:succeeded"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorDuplicateStartCompletesSharedHandleWhenInitialStartFails(t *testing.T) {
	store := &blockingStartStore{started: make(chan struct{}), release: make(chan struct{}), err: errors.New("database unavailable")}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, &executorEngineStub{})

	firstResult := make(chan error, 1)
	go func() {
		_, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
		firstResult <- err
	}()
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("first Start() did not reach persistence")
	}

	shared, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil || shared == nil {
		t.Fatalf("duplicate Start() = %#v, %v, want shared handle", shared, err)
	}
	close(store.release)
	if err := <-firstResult; err == nil {
		t.Fatal("first Start() error = nil, want startup failure")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := shared.Wait(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shared handle Wait() error = %v, want startup failure", err)
	}
}

func newExecutorTestRun() *RunExecutor {
	return NewRunExecutor(&executorStoreStub{}, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, &executorEngineStub{
		result: RunExecutionResult{Kind: RunExecutionSucceeded},
	})
}

func waitExecutorDone(t *testing.T, handle *RunExecutionHandle) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := handle.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRunExecutorSuccessReleasesToolsBeforePersistingTerminal(t *testing.T) {
	store := &executorStoreStub{}
	toolSet := &executorToolSetStub{released: make(chan struct{})}
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: toolSet}, engine)

	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), []llmcore.Message{{Role: model.RoleUser, ContentText: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, handle)

	if got, want := store.events(), []string{"start", "finish:succeeded"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
	select {
	case <-toolSet.released:
	default:
		t.Fatal("tool set was not released")
	}
	if len(engine.seen.Messages) != 1 || engine.seen.Messages[0].ContentText != "hello" {
		t.Fatalf("engine input messages = %+v", engine.seen.Messages)
	}
}

func TestRunExecutorClaimsAndRenewsExecutionLease(t *testing.T) {
	store := &executorLeaseStoreStub{renewed: make(chan struct{})}
	toolSet := &executorToolSetStub{released: make(chan struct{})}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: toolSet}, leaseHeartbeatEngine{renewed: store.renewed})
	executor.leaseTTL = 30 * time.Millisecond
	executor.persistenceTimeout = time.Second

	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitExecutorDone(t, handle)

	store.mu.Lock()
	defer store.mu.Unlock()
	if !store.claimed || store.claimOwner == "" || store.claimFence != 1 {
		t.Fatalf("lease claim = claimed:%v owner:%q fence:%d, want a claimed lease", store.claimed, store.claimOwner, store.claimFence)
	}
	if store.finishedOwner != store.claimOwner || store.finishedFence != store.claimFence {
		t.Fatalf("fenced finish = owner:%q fence:%d, want owner:%q fence:%d", store.finishedOwner, store.finishedFence, store.claimOwner, store.claimFence)
	}
}

func TestRunExecutorBoundsTerminalPersistenceAfterCancelledExecution(t *testing.T) {
	store := &persistenceContextStore{}
	parentCtx, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	engine := &executorEngineStub{
		result:  RunExecutionResult{Kind: RunExecutionSucceeded},
		started: make(chan struct{}), waitForCancel: true,
	}
	executor := NewRunExecutor(
		store,
		&executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}},
		engine,
	)

	handle, err := executor.Start(parentCtx, pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-engine.started:
	case <-time.After(time.Second):
		t.Fatal("Engine did not start")
	}
	cancelParent()
	waitExecutorDone(t, handle)

	if store.persistenceCtx == nil {
		t.Fatal("terminal persistence did not receive a context")
	}
	if err := store.persistenceErr; err != nil {
		t.Fatalf("terminal persistence context err = %v, want nil during persistence", err)
	}
	deadline, ok := store.persistenceCtx.Deadline()
	if !ok {
		t.Fatal("terminal persistence context has no deadline")
	}
	if remaining := time.Until(deadline); remaining <= 0 || remaining > runPersistenceTimeout {
		t.Fatalf("terminal persistence deadline remaining = %s, want within (0, %s]", remaining, runPersistenceTimeout)
	}
}

func TestRunExecutorUsesFreshContextToReconcilePersistenceTimeout(t *testing.T) {
	store := &persistenceTimeoutStore{}
	executor := NewRunExecutor(
		store,
		&executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}},
		&executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}},
	)
	executor.persistenceTimeout = 5 * time.Millisecond

	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Wait(context.Background()); err == nil {
		t.Fatal("Wait() error = nil, want persistence timeout")
	}
	if store.finishCtx == nil || store.finishErr == nil {
		t.Fatal("terminal persistence did not reach its timeout")
	}
	if store.failureCtxErr != nil || !errors.Is(store.failure.Error, ErrRunPersistence) {
		t.Fatalf("failure context error = %v, result = %+v, want an active context and persistence failure", store.failureCtxErr, store.failure)
	}
}

func TestRunExecutorCancelDuringToolAcquisitionDoesNotStartEngine(t *testing.T) {
	store := &executorStoreStub{}
	toolSet := &executorToolSetStub{released: make(chan struct{})}
	provider := &blockingToolProvider{
		set: toolSet, started: make(chan struct{}), release: make(chan struct{}),
	}
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	executor := NewRunExecutor(store, provider, engine)

	startResult := make(chan struct {
		handle *RunExecutionHandle
		err    error
	}, 1)
	go func() {
		handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
		startResult <- struct {
			handle *RunExecutionHandle
			err    error
		}{handle: handle, err: err}
	}()

	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("tool acquisition did not start")
	}
	if _, err := executor.Cancel(context.Background(), "run-1"); err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
	close(provider.release)

	var result struct {
		handle *RunExecutionHandle
		err    error
	}
	select {
	case result = <-startResult:
	case <-time.After(time.Second):
		t.Fatal("Start() did not return")
	}
	if result.err != nil {
		t.Fatalf("Start() error = %v, want cancelled start to return a handle", result.err)
	}
	if result.handle == nil {
		t.Fatal("Start() handle = nil")
	}
	waitExecutorDone(t, result.handle)
	if engine.seen.RunID != "" {
		t.Fatalf("Engine started for cancelled Run: %+v", engine.seen)
	}
	select {
	case <-toolSet.released:
	default:
		t.Fatal("tool set was not released after cancelled acquisition")
	}
	if store.status != model.RunStatusCancelled {
		t.Fatalf("Run status = %s, want cancelled", store.status)
	}
}

func TestRunExecutorDoesNotAdmitEngineWhileCancellationIsPersisting(t *testing.T) {
	store := &cancelBarrierStore{
		requestStarted: make(chan struct{}), releaseRequest: make(chan struct{}),
	}
	toolSet := &executorToolSetStub{released: make(chan struct{})}
	provider := &blockingToolProvider{
		set: toolSet, started: make(chan struct{}), release: make(chan struct{}),
	}
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	executor := NewRunExecutor(store, provider, engine)

	startResult := make(chan struct {
		handle *RunExecutionHandle
		err    error
	}, 1)
	go func() {
		handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
		startResult <- struct {
			handle *RunExecutionHandle
			err    error
		}{handle: handle, err: err}
	}()
	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("tool acquisition did not start")
	}

	cancelResult := make(chan error, 1)
	go func() {
		_, err := executor.Cancel(context.Background(), "run-1")
		cancelResult <- err
	}()
	select {
	case <-store.requestStarted:
	case <-time.After(time.Second):
		t.Fatal("cancel request did not reach persistence")
	}
	close(provider.release)
	close(store.releaseRequest)
	if err := <-cancelResult; err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
	result := <-startResult
	if result.err != nil {
		t.Fatalf("Start() error = %v", result.err)
	}
	waitExecutorDone(t, result.handle)
	if engine.seen.RunID != "" {
		t.Fatalf("Engine started while cancellation was persisting: %+v", engine.seen)
	}
	if store.status != model.RunStatusCancelled {
		t.Fatalf("Run status = %s, want cancelled", store.status)
	}
}

func TestRunExecutorParentCancellationDuringToolAcquisitionReconcilesRun(t *testing.T) {
	store := &strictStartCancellationStore{}
	toolSet := &executorToolSetStub{released: make(chan struct{})}
	provider := &blockingToolProvider{
		set: toolSet, started: make(chan struct{}), release: make(chan struct{}),
	}
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	executor := NewRunExecutor(store, provider, engine)
	parentCtx, cancelParent := context.WithCancel(context.Background())

	startResult := make(chan struct {
		handle *RunExecutionHandle
		err    error
	}, 1)
	go func() {
		handle, err := executor.Start(parentCtx, pendingTarget("run-1"), nil)
		startResult <- struct {
			handle *RunExecutionHandle
			err    error
		}{handle: handle, err: err}
	}()
	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("tool acquisition did not start")
	}
	cancelParent()
	close(provider.release)

	result := <-startResult
	if result.err != nil {
		t.Fatalf("Start() error = %v", result.err)
	}
	waitExecutorDone(t, result.handle)
	if engine.seen.RunID != "" {
		t.Fatalf("Engine started after parent cancellation: %+v", engine.seen)
	}
	select {
	case <-toolSet.released:
	default:
		t.Fatal("tool set was not released after parent cancellation")
	}
	if store.status != model.RunStatusCancelled {
		t.Fatalf("Run status = %s, want cancelled", store.status)
	}
}

func TestRunExecutorRetriesParentCancellationCompensation(t *testing.T) {
	store := &retryStartCancellationStore{}
	toolSet := &executorToolSetStub{released: make(chan struct{})}
	provider := &blockingToolProvider{
		set: toolSet, started: make(chan struct{}), release: make(chan struct{}),
	}
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	executor := NewRunExecutor(store, provider, engine)
	parentCtx, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()

	startResult := make(chan struct {
		handle *RunExecutionHandle
		err    error
	}, 1)
	go func() {
		handle, err := executor.Start(parentCtx, pendingTarget("run-1"), nil)
		startResult <- struct {
			handle *RunExecutionHandle
			err    error
		}{handle: handle, err: err}
	}()
	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("tool acquisition did not start")
	}
	cancelParent()
	close(provider.release)

	result := <-startResult
	if result.err != nil {
		t.Fatalf("Start() error = %v, want reconciled cancellation", result.err)
	}
	waitExecutorDone(t, result.handle)
	if store.status != model.RunStatusCancelled {
		t.Fatalf("Run status = %s, want cancelled after compensation retry", store.status)
	}
	if got, want := store.events(), []string{"start", "request_cancel", "request_cancel", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

type executorEventPublisherStub struct{}

func (executorEventPublisherStub) Publish(context.Context, string, model.BaseEvent) error { return nil }

type executorRetentionPublisherStub struct {
	marked chan string
}

func (p *executorRetentionPublisherStub) Publish(context.Context, string, model.BaseEvent) error {
	return nil
}

func (p *executorRetentionPublisherStub) MarkCompleted(_ context.Context, runID string) error {
	p.marked <- runID
	return nil
}

func TestRunExecutorPassesEventPublisherToEngine(t *testing.T) {
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	publisher := executorEventPublisherStub{}
	executor := NewRunExecutorWithEventPublisher(
		&executorStoreStub{},
		&executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}},
		engine,
		publisher,
	)

	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, handle)
	if engine.seen.EventPublisher == nil {
		t.Fatal("engine input EventPublisher = nil")
	}
}

func TestRunExecutorMarksOnlyTerminalStreamsCompleted(t *testing.T) {
	tests := []struct {
		name       string
		result     RunExecutionResult
		wantMarked bool
	}{
		{name: "terminal", result: RunExecutionResult{Kind: RunExecutionSucceeded}, wantMarked: true},
		{name: "waiting input", result: RunExecutionResult{Kind: RunExecutionWaitingInput, Question: &model.RunMessage{ID: "question-1", RunID: "run-1", SessionID: "session-1", Role: model.RoleAssistant, Content: "confirm"}, Snapshot: model.RunExecutionSnapshot{SnapshotRevision: 1, PlanID: "plan-1", CurrentStepID: "step-1", Steps: []model.RunStepSnapshot{{ID: "step-1", Status: model.RunStepStatusRunning}}, WaitingCheckpoint: &model.WaitingCheckpoint{QuestionMessageID: "question-1", StepID: "step-1", ResumeMode: model.ResumeModeContinueStep}}}, wantMarked: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			publisher := &executorRetentionPublisherStub{marked: make(chan string, 1)}
			executor := NewRunExecutorWithEventPublisher(&executorStoreStub{}, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, &executorEngineStub{result: tt.result}, publisher)
			handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
			if err != nil {
				t.Fatal(err)
			}
			waitExecutorDone(t, handle)
			select {
			case runID := <-publisher.marked:
				if !tt.wantMarked || runID != "run-1" {
					t.Fatalf("marked run id = %q, want marked=%v", runID, tt.wantMarked)
				}
			default:
				if tt.wantMarked {
					t.Fatal("terminal stream was not marked completed")
				}
			}
		})
	}
}

func TestRunExecutorWaitingPersistsCheckpointAfterEngineExit(t *testing.T) {
	store := &executorStoreStub{}
	toolSet := &executorToolSetStub{released: make(chan struct{})}
	question := &model.RunMessage{ID: "question-1", RunID: "run-1", SessionID: "session-1", Role: model.RoleAssistant, Content: "confirm?"}
	engine := &executorEngineStub{result: RunExecutionResult{
		Kind:     RunExecutionWaitingInput,
		Snapshot: model.RunExecutionSnapshot{SnapshotRevision: 1, PlanID: "plan-1", CurrentStepID: "step-1", Steps: []model.RunStepSnapshot{{ID: "step-1", Description: "执行并请求用户确认", Status: model.RunStepStatusRunning}}, WaitingCheckpoint: &model.WaitingCheckpoint{QuestionMessageID: question.ID, StepID: "step-1", ResumeMode: model.ResumeModeContinueStep}},
		Question: question,
	}}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: toolSet}, engine)

	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, handle)

	if got, want := store.events(), []string{"start", "waiting"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
	if store.status != model.RunStatusWaitingInput {
		t.Fatalf("status = %s, want waiting_input", store.status)
	}
}

func TestRunExecutorDoesNotReuseHandleDuringWaitingPersistence(t *testing.T) {
	store := &waitingPersistenceBarrierStore{
		waitingStarted: make(chan struct{}),
		releaseWaiting: make(chan struct{}),
	}
	engine := &waitingThenSuccessEngine{
		firstStarted:  make(chan struct{}),
		secondStarted: make(chan struct{}),
	}
	toolSet := &executorToolSetStub{released: make(chan struct{})}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: toolSet}, engine)

	first, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatalf("first Start() error = %v", err)
	}
	select {
	case <-store.waitingStarted:
	case <-time.After(time.Second):
		t.Fatal("first execution did not reach waiting persistence")
	}

	secondResult := make(chan struct {
		handle *RunExecutionHandle
		err    error
	}, 1)
	go func() {
		handle, startErr := executor.Start(context.Background(), pendingTarget("run-1"), nil)
		secondResult <- struct {
			handle *RunExecutionHandle
			err    error
		}{handle: handle, err: startErr}
	}()
	select {
	case result := <-secondResult:
		close(store.releaseWaiting)
		t.Fatalf("second Start() returned before waiting persistence completed, handle=%p err=%v", result.handle, result.err)
	case <-time.After(100 * time.Millisecond):
		// 第二次启动必须等旧句柄完成清理，不能直接复用旧句柄。
	}

	close(store.releaseWaiting)
	waitExecutorDone(t, first)

	var second struct {
		handle *RunExecutionHandle
		err    error
	}
	select {
	case second = <-secondResult:
	case <-time.After(time.Second):
		t.Fatal("second Start() did not retry after waiting handle exited")
	}
	if second.err != nil {
		t.Fatalf("second Start() error = %v", second.err)
	}
	if second.handle == nil || second.handle == first {
		t.Fatalf("second Start() handle = %p, want a new handle", second.handle)
	}
	select {
	case <-engine.secondStarted:
	case <-time.After(time.Second):
		t.Fatal("second Engine execution did not start")
	}
	waitExecutorDone(t, second.handle)
	if got := engine.callCount(); got != 2 {
		t.Fatalf("Engine invocation count = %d, want 2", got)
	}
}

func TestRunExecutorReconcilesWaitingPersistenceFailure(t *testing.T) {
	store := &executorStoreStub{waitingErr: errors.New("database unavailable")}
	question := &model.RunMessage{ID: "question-1", RunID: "run-1", SessionID: "session-1", Role: model.RoleAssistant, Content: "confirm?"}
	engine := &executorEngineStub{result: RunExecutionResult{
		Kind:     RunExecutionWaitingInput,
		Snapshot: model.RunExecutionSnapshot{SnapshotRevision: 1, PlanID: "plan-1", CurrentStepID: "step-1", Steps: []model.RunStepSnapshot{{ID: "step-1", Description: "执行并请求用户确认", Status: model.RunStepStatusRunning}}, WaitingCheckpoint: &model.WaitingCheckpoint{QuestionMessageID: question.ID, StepID: "step-1", ResumeMode: model.ResumeModeContinueStep}},
		Question: question,
	}}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, engine)

	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Wait(context.Background()); err == nil {
		t.Fatal("Wait() error = nil, want waiting persistence error")
	}

	if store.status != model.RunStatusFailed {
		t.Fatalf("status = %s, want failed after waiting persistence failure", store.status)
	}
	if got, want := store.events(), []string{"start", "waiting", "finish:failed"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorPanicBecomesFailedAndReleasesTools(t *testing.T) {
	store := &executorStoreStub{}
	toolSet := &executorToolSetStub{released: make(chan struct{})}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: toolSet}, &executorEngineStub{panic: true})

	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, handle)

	if got, want := store.events(), []string{"start", "finish:failed"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
	select {
	case <-toolSet.released:
	default:
		t.Fatal("tool set was not released after panic")
	}
}

func TestRunExecutorCancelWithoutHandleReconcilesImmediately(t *testing.T) {
	store := &executorStoreStub{}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, &executorEngineStub{})

	if _, err := executor.Cancel(context.Background(), "run-1"); err != nil {
		t.Fatal(err)
	}
	if got, want := store.events(), []string{"request_cancel", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorCancelWithoutHandleKeepsCancellingForActiveRemoteLease(t *testing.T) {
	store := &activeLeaseCancelStore{}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, &executorEngineStub{})

	run, err := executor.Cancel(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
	if run == nil || run.Status != model.RunStatusCancelling {
		t.Fatalf("Cancel() run = %+v, want cancelling", run)
	}
	if store.reconciled {
		t.Fatal("Cancel() reconciled cancelling while another instance held an active lease")
	}
}

func TestRunExecutorCancelWithoutHandleRetriesTransientReconciliationFailure(t *testing.T) {
	store := &retryStartReconciliationStore{}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, &executorEngineStub{})

	run, err := executor.Cancel(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
	if run == nil || run.Status != model.RunStatusCancelled {
		t.Fatalf("Cancel() run = %#v, want cancelled", run)
	}
	if got, want := store.events(), []string{"request_cancel", "reconcile", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorReconcilesCancellationAfterLateEngineResult(t *testing.T) {
	store := &cancellationRaceStore{finishStarted: make(chan struct{}), releaseFinish: make(chan struct{})}
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, engine)

	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-store.finishStarted:
	case <-time.After(time.Second):
		t.Fatal("terminal persistence did not start")
	}
	if _, err := executor.Cancel(context.Background(), "run-1"); err != nil {
		t.Fatal(err)
	}
	close(store.releaseFinish)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := handle.Wait(ctx); err == nil {
		t.Fatal("Wait() error = nil, want late terminal persistence error")
	}
	status, events := store.snapshot()
	if status != model.RunStatusCancelled {
		t.Fatalf("status = %s, want cancelled", status)
	}
	if got, want := events, []string{"start", "finish:succeeded", "request_cancel", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorToolAcquisitionFailureReconcilesStartedRun(t *testing.T) {
	store := &executorStoreStub{}
	executor := NewRunExecutor(
		store,
		&executorToolProviderStub{err: errors.New("mcp unavailable")},
		&executorEngineStub{},
	)

	if _, err := executor.Start(context.Background(), pendingTarget("run-1"), nil); err == nil {
		t.Fatal("Start() error = nil, want tool acquisition error")
	}
	if got, want := store.events(), []string{"start", "request_cancel", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorRetriesStartCompensationAfterTransientCancelFailure(t *testing.T) {
	store := &retryStartCancellationStore{}
	executor := NewRunExecutor(
		store,
		&executorToolProviderStub{err: errors.New("mcp unavailable")},
		&executorEngineStub{},
	)

	if _, err := executor.Start(context.Background(), pendingTarget("run-1"), nil); err == nil {
		t.Fatal("Start() error = nil, want tool acquisition error")
	}

	if store.status != model.RunStatusCancelled {
		t.Fatalf("Run status = %s, want cancelled after compensation retry", store.status)
	}
	if got, want := store.events(), []string{"start", "request_cancel", "request_cancel", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorRetriesStartCompensationAfterTransientReconciliationFailure(t *testing.T) {
	store := &retryStartReconciliationStore{}
	executor := NewRunExecutor(
		store,
		&executorToolProviderStub{err: errors.New("mcp unavailable")},
		&executorEngineStub{},
	)

	if _, err := executor.Start(context.Background(), pendingTarget("run-1"), nil); err == nil {
		t.Fatal("Start() error = nil, want tool acquisition error")
	}

	if store.status != model.RunStatusCancelled {
		t.Fatalf("Run status = %s, want cancelled after reconciliation retry", store.status)
	}
	if got, want := store.events(), []string{"start", "request_cancel", "reconcile", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorReconcilesRunWhenStartReportsPostTransitionError(t *testing.T) {
	store := &startErrorAfterTransitionStore{}
	executor := NewRunExecutor(
		store,
		&executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}},
		&executorEngineStub{},
	)

	if _, err := executor.Start(context.Background(), pendingTarget("run-1"), nil); err == nil {
		t.Fatal("Start() error = nil, want post-transition store error")
	}
	if store.status != model.RunStatusCancelled {
		t.Fatalf("Run status = %s, want cancelled after start compensation", store.status)
	}
	if got, want := store.events(), []string{"start", "request_cancel", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorNilToolSetReconcilesStartedRun(t *testing.T) {
	store := &executorStoreStub{}
	executor := NewRunExecutor(
		store,
		&executorToolProviderStub{},
		&executorEngineStub{},
	)

	if _, err := executor.Start(context.Background(), pendingTarget("run-1"), nil); err == nil {
		t.Fatal("Start() error = nil, want nil tool set error")
	}
	if got, want := store.events(), []string{"start", "request_cancel", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("store events = %v, want %v", got, want)
	}
}

func TestRunExecutorRemovesControlWhenTerminalPersistenceFails(t *testing.T) {
	store := &executorStoreStub{finishErr: errors.New("database unavailable")}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded}})

	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-handle.Done():
	case <-time.After(time.Second):
		t.Fatal("executor did not finish")
	}
	if err := handle.Wait(context.Background()); err == nil {
		t.Fatal("Wait() error = nil, want terminal persistence error")
	}
	executor.mu.Lock()
	_, found := executor.control["run-1"]
	executor.mu.Unlock()
	if found {
		t.Fatal("execution control remains after terminal persistence failure")
	}
	if store.status == model.RunStatusCancelled {
		t.Fatal("persistent database failure must not be reported as user cancellation")
	}
	events := store.events()
	if !reflect.DeepEqual(events, []string{"start", "finish:succeeded", "finish:failed"}) {
		t.Fatalf("store events = %v", events)
	}
}

func TestRunExecutorShutdownCancelsAndWaitsForActiveRun(t *testing.T) {
	store := &strictShutdownStore{executorStoreStub: executorStoreStub{status: model.RunStatusRunning}}
	engine := &executorEngineStub{waitForCancel: true, started: make(chan struct{})}
	executor := NewRunExecutor(
		store,
		&executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}},
		engine,
	)
	if _, err := executor.Start(context.Background(), pendingTarget("run-1"), nil); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	select {
	case <-engine.started:
	case <-time.After(time.Second):
		t.Fatal("engine did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := executor.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if got := store.status; got != model.RunStatusInterrupted {
		t.Fatalf("run status after Shutdown = %q, want %q", got, model.RunStatusInterrupted)
	}
	if _, err := executor.Start(context.Background(), pendingTarget("run-2"), nil); err == nil {
		t.Fatal("Start() after Shutdown should fail")
	}
}

// strictShutdownStore 按真实状态机拒绝跳过 cancelling 的取消写入。
type strictShutdownStore struct {
	executorStoreStub
}

func (s *strictShutdownStore) Finish(ctx context.Context, id string, result RunExecutionResult) error {
	if result.Kind == RunExecutionCancelled && s.status != model.RunStatusCancelling {
		return errors.New("cancelled requires cancelling")
	}
	return s.executorStoreStub.Finish(ctx, id, result)
}

func TestRunExecutorShutdownDuringToolAcquisitionPersistsInterrupted(t *testing.T) {
	store := &strictShutdownStore{executorStoreStub: executorStoreStub{status: model.RunStatusRunning}}
	provider := &blockingToolProvider{set: &executorToolSetStub{released: make(chan struct{})}, started: make(chan struct{}), release: make(chan struct{})}
	executor := NewRunExecutor(store, provider, &executorEngineStub{})
	startDone := make(chan error, 1)
	go func() {
		handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
		if err == nil {
			err = handle.Wait(context.Background())
		}
		startDone <- err
	}()
	<-provider.started
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- executor.Shutdown(context.Background()) }()
	for {
		executor.mu.Lock()
		closed := executor.closed
		executor.mu.Unlock()
		if closed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(provider.release)
	if err := <-startDone; err != nil {
		t.Fatal(err)
	}
	if err := <-shutdownDone; err != nil {
		t.Fatal(err)
	}
	if store.status != model.RunStatusInterrupted {
		t.Fatalf("shutdown during acquisition status = %s, want interrupted", store.status)
	}
}

type timeoutRenewStore struct {
	executorLeaseStoreStub
	remaining chan time.Duration
}

func (s *timeoutRenewStore) RenewExecution(ctx context.Context, _, _ string, _ int64, _ time.Duration) (bool, error) {
	deadline, _ := ctx.Deadline()
	s.remaining <- time.Until(deadline)
	<-ctx.Done()
	return false, ctx.Err()
}

func TestRunExecutorRenewalTimeoutFitsBeforeLeaseExpiry(t *testing.T) {
	store := &timeoutRenewStore{remaining: make(chan time.Duration, 1)}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, &executorEngineStub{waitForCancel: true})
	executor.leaseTTL = 90 * time.Millisecond
	executor.persistenceTimeout = time.Second
	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	remaining := <-store.remaining
	if remaining <= 0 || remaining > executor.leaseTTL/3 {
		t.Fatalf("renewal deadline remaining = %s, want at most %s", remaining, executor.leaseTTL/3)
	}
	if err := handle.Wait(context.Background()); !errors.Is(err, ErrExecutionLeaseLost) {
		t.Fatalf("lease timeout error = %v", err)
	}
}

// checkpointPublisher 在与存储相同的日志中记录事件，验证前端收到 wait 时问题已经提交。
type checkpointPublisher struct{ store *executorStoreStub }

func (p checkpointPublisher) Publish(_ context.Context, _ string, event model.BaseEvent) error {
	p.store.record("publish:" + string(event.GetType()))
	return nil
}

func TestRunExecutorPublishesWaitOnlyAfterCheckpointCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{"提交成功", nil, []string{"start", "waiting", "publish:wait"}},
		{"写入失败", errors.New("write failure"), []string{"start", "waiting", "finish:failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &executorStoreStub{waitingErr: tc.err}
			engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionWaitingInput, Question: &model.RunMessage{ID: "question"}}}
			executor := NewRunExecutorWithEventPublisher(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, engine, checkpointPublisher{store})
			handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := handle.Wait(context.Background()); !errors.Is(err, tc.err) {
				t.Fatalf("Wait() error = %v, want %v", err, tc.err)
			}
			if got := store.events(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("events = %v, want %v", got, tc.want)
			}
		})
	}
}

type cancelledDuringFinishStore struct {
	executorLeaseStoreStub
	saved RunExecutionResult
}

func (s *cancelledDuringFinishStore) FinishWithLease(ctx context.Context, runID string, result RunExecutionResult, owner string, fence int64) error {
	if result.Kind == RunExecutionSucceeded {
		return ErrExecutionCancelRequested
	}
	s.saved = result
	return s.executorLeaseStoreStub.FinishWithLease(ctx, runID, result, owner, fence)
}

func TestRunExecutorConvergesRemoteCancelWithOriginalFence(t *testing.T) {
	store := &cancelledDuringFinishStore{}
	engine := &executorEngineStub{result: RunExecutionResult{Kind: RunExecutionSucceeded, Text: "过期结果", Snapshot: model.RunExecutionSnapshot{Budget: model.RunExecutionBudget{TotalTokens: 3200}}}}
	executor := NewRunExecutor(store, &executorToolProviderStub{set: &executorToolSetStub{released: make(chan struct{})}}, engine)
	handle, err := executor.Start(context.Background(), pendingTarget("run-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, handle)
	if store.saved.Snapshot.Budget.TotalTokens != 3200 || store.saved.Text != "" {
		t.Fatalf("saved=%+v", store.saved)
	}
	if store.status != model.RunStatusCancelled || store.finishedOwner != executor.ownerID || store.finishedFence != store.claimFence {
		t.Fatalf("status = %s, owner = %s, fence = %d", store.status, store.finishedOwner, store.finishedFence)
	}
	if got := store.events(); !reflect.DeepEqual(got, []string{"finish:cancelled"}) {
		t.Fatalf("events = %v", got)
	}
}

func TestRunExecutorFencesToolAcquisitionFailure(t *testing.T) {
	store := &executorLeaseStoreStub{}
	acquireErr := errors.New("tool provider unavailable")
	executor := NewRunExecutor(store, &executorToolProviderStub{err: acquireErr}, &executorEngineStub{})
	if _, err := executor.Start(context.Background(), pendingTarget("run-1"), nil); !errors.Is(err, acquireErr) {
		t.Fatalf("Start() error = %v, want %v", err, acquireErr)
	}
	if got := store.events(); !reflect.DeepEqual(got, []string{"finish:failed"}) || store.finishedOwner != executor.ownerID || store.finishedFence != store.claimFence {
		t.Fatalf("events = %v, owner = %s, fence = %d", got, store.finishedOwner, store.finishedFence)
	}
}

func TestRunExecutorCancelDoesNotReconcileNewLeaseAfterOldHandleEnded(t *testing.T) {
	store := &activeLeaseCancelStore{}
	exec := NewRunExecutor(store, nil, nil)
	handle := &RunExecutionHandle{done: make(chan struct{})}
	handle.setResult(nil)
	// Cancel 取得旧句柄后，等待中的 Run 在另一个实例恢复并领取了新租约。
	exec.control["run-1"] = &runControl{handle: handle, phase: runControlWaitingPersisted}
	run, err := exec.Cancel(context.Background(), "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != model.RunStatusCancelling || store.reconciled {
		t.Fatalf("old handle ended, but remote lease is active: status=%s reconciled=%v", run.Status, store.reconciled)
	}
}

func TestRunExecutorCancelWhilePublishingCommittedWait(t *testing.T) {
	store := &executorStoreStub{}
	exec := NewRunExecutor(store, nil, nil)
	// waiting_input 写入后已释放执行权，旧句柄仅剩通知工作，不再执行终态写回。
	exec.control["run-1"] = &runControl{
		handle: &RunExecutionHandle{done: make(chan struct{})},
		phase:  runControlWaitingPersisted, cancel: func() {},
	}
	run, err := exec.Cancel(context.Background(), "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != model.RunStatusCancelled {
		t.Fatalf("cancelling committed wait returned %s, want cancelled", run.Status)
	}
}

func pendingTarget(id string) model.ExecutionTarget {
	return model.ExecutionTarget{RunID: id, Status: model.RunStatusPending}
}
