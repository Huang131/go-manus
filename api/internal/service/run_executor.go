package service

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/Huang131/go-manus/api/internal/agent/attachment"
	toolspkg "github.com/Huang131/go-manus/api/internal/agent/tools"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/settings"
	"github.com/Huang131/go-manus/api/pkg/logger"
	"github.com/google/uuid"
)

const runPersistenceTimeout = 30 * time.Second
const runExecutionLeaseTTL = 30 * time.Second

var errExecutionLeaseNotAcquired = errors.New("run execution lease not acquired")

// RunExecutionKind 是 Engine adapter 返回给 RunExecutor 的有限结果集合。
type RunExecutionKind string

const (
	RunExecutionSucceeded    RunExecutionKind = "succeeded"
	RunExecutionWaitingInput RunExecutionKind = "waiting_input"
	RunExecutionFailed       RunExecutionKind = "failed"
	RunExecutionCancelled    RunExecutionKind = "cancelled"
)

// RunExecutionInput 是一次 Engine 调用的不可变输入快照。
type RunExecutionInput struct {
	RunID     string
	SessionID string
	Settings  settings.AgentSettings
	Snapshot  model.RunExecutionSnapshot
	Messages  []llmcore.Message
	Tools     []toolspkg.Tool
	// AttachmentContexts 是本轮输入已加载的文件正文，只存在于执行期，不写入 Run 快照。
	AttachmentContexts []attachment.FileContext
	// EventPublisher 只承载短期实时事件；发布失败不能改变 Run 持久化结果。
	EventPublisher RunEventPublisher
}

// RunEventPublisher 发布一次执行的实时事件。PostgreSQL 中的 Run/Message 仍是事实来源。
type RunEventPublisher interface {
	Publish(ctx context.Context, runID string, event model.BaseEvent) error
}

type completedRunEventMarker interface {
	MarkCompleted(ctx context.Context, runID string) error
}

// RunExecutionResult 是 Engine adapter 返回的领域结果，不包含持久化副作用。
type RunExecutionResult struct {
	Kind     RunExecutionKind
	Snapshot model.RunExecutionSnapshot
	Question *model.RunMessage
	Message  *model.RunMessage
	Text     string
	Error    error
}

// RunExecutionEngine 是 Planner/ReAct Engine 的稳定适配边界。
type RunExecutionEngine interface {
	Execute(ctx context.Context, input RunExecutionInput) (RunExecutionResult, error)
}

// RunToolSet 是一次执行独占的工具快照。
type RunToolSet interface {
	Tools() []toolspkg.Tool
	Release()
}

// RunToolProvider 为 RunExecutor 提供冻结的工具集合。
type RunToolProvider interface {
	Acquire(settings.AgentSettings) (RunToolSet, error)
}

// AgentToolProviderAdapter 将 AgentService 暴露的窄工具快照能力适配到 Run 边界。
type AgentToolProviderAdapter struct {
	Provider interface {
		AcquireTools(settings.AgentSettings) *toolspkg.ToolSet
	}
}

func (a AgentToolProviderAdapter) Acquire(agentSettings settings.AgentSettings) (RunToolSet, error) {
	if a.Provider == nil {
		return nil, errors.New("agent tool provider is nil")
	}
	set := a.Provider.AcquireTools(agentSettings)
	if set == nil {
		return nil, errors.New("agent tool provider returned nil tool set")
	}
	return set, nil
}

// RunExecutionStore 是 RunExecutor 需要的最小持久化边界。
type RunExecutionStore interface {
	Start(ctx context.Context, runID string) (*model.Run, error)
	SaveWaitingInput(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage) error
	Finish(ctx context.Context, runID string, result RunExecutionResult) error
	RequestCancel(ctx context.Context, runID string) (*model.Run, error)
	ReconcileCancelling(ctx context.Context, runID string) (*model.Run, error)
}

// RunExecutionLeaseStore 是 PostgreSQL 执行租约的可选扩展。
// 保留可选边界，便于纯生命周期单测继续使用轻量存储替身。
type RunExecutionLeaseStore interface {
	ClaimExecution(ctx context.Context, runID, owner string, leaseTTL time.Duration) (*model.Run, bool, error)
	RenewExecution(ctx context.Context, runID, owner string, fence int64, leaseTTL time.Duration) (bool, error)
	ReleaseExecution(ctx context.Context, runID, owner string, fence int64) (bool, error)
	SaveWaitingInputWithLease(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage, owner string, fence int64) error
	FinishWithLease(ctx context.Context, runID string, result RunExecutionResult, owner string, fence int64) error
}

// RunExecutionHandle 表示一次执行的进程内控制句柄。
// 业务状态在数据库中，句柄只负责取消、等待和错误观察。
type RunExecutionHandle struct {
	done chan struct{}

	mu    sync.Mutex
	err   error
	ended bool
}

func (h *RunExecutionHandle) Done() <-chan struct{} { return h.done }

func (h *RunExecutionHandle) Wait(ctx context.Context) error {
	select {
	case <-h.done:
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *RunExecutionHandle) setResult(err error) {
	h.mu.Lock()
	h.err = err
	h.ended = true
	h.mu.Unlock()
	close(h.done)
}

// RunExecutor 负责一次 Run 的 Engine 生命周期和 ToolSet 释放顺序。
type RunExecutor struct {
	store            RunExecutionStore
	provider         RunToolProvider
	engine           RunExecutionEngine
	publisher        RunEventPublisher
	attachmentReader toolspkg.AttachmentReader
	// persistenceTimeout 限制每次独立持久化或收敛尝试的最长时间。
	persistenceTimeout time.Duration
	leaseTTL           time.Duration
	ownerID            string

	mu      sync.Mutex
	control map[string]*runControl
}

type runControlPhase uint8

const (
	runControlRunning runControlPhase = iota
	runControlWaitingPersisting
	runControlWaitingPersisted
)

type runControl struct {
	handle          *RunExecutionHandle
	cancel          context.CancelFunc
	admission       sync.Mutex
	cancelPersisted bool
	owner           string
	fence           int64
	leaseMu         sync.Mutex
	leaseLost       bool
	leaseCtx        context.Context
	stopLease       func()

	phaseMu sync.Mutex
	phase   runControlPhase
}

func (c *runControl) markLeaseLost() {
	c.leaseMu.Lock()
	c.leaseLost = true
	c.leaseMu.Unlock()
}

func (c *runControl) isLeaseLost() bool {
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	return c.leaseLost
}

func (c *runControl) setPhase(phase runControlPhase) {
	c.phaseMu.Lock()
	c.phase = phase
	c.phaseMu.Unlock()
}

func (c *runControl) currentPhase() runControlPhase {
	c.phaseMu.Lock()
	defer c.phaseMu.Unlock()
	return c.phase
}

// NewRunExecutor 创建不带实时事件发布器的执行器，供局部装配和测试使用。
func NewRunExecutor(store RunExecutionStore, provider RunToolProvider, engine RunExecutionEngine) *RunExecutor {
	return NewRunExecutorWithEventPublisher(store, provider, engine, nil)
}

// NewRunExecutorWithEventPublisher 创建带实时事件发布器的执行器。
// 发布器是可选旁路；未配置时 Run 仍可独立完成持久化。
func NewRunExecutorWithEventPublisher(store RunExecutionStore, provider RunToolProvider, engine RunExecutionEngine, publisher RunEventPublisher) *RunExecutor {
	return &RunExecutor{
		store:              store,
		provider:           provider,
		engine:             engine,
		publisher:          publisher,
		persistenceTimeout: runPersistenceTimeout,
		leaseTTL:           runExecutionLeaseTTL,
		ownerID:            "run-executor-" + uuid.NewString(),
		control:            make(map[string]*runControl),
	}
}

// SetAttachmentReader 配置执行期附件读取能力；读取范围由 Start 传入的本轮上下文决定。
func (e *RunExecutor) SetAttachmentReader(reader toolspkg.AttachmentReader) {
	e.attachmentReader = reader
}

// Start 先登记控制句柄，再启动 Run；同一进程内同一 Run 不重复执行。
func (e *RunExecutor) Start(ctx context.Context, runID string, messages []llmcore.Message, attachmentContexts ...[]attachment.FileContext) (*RunExecutionHandle, error) {
	if e.store == nil || e.provider == nil || e.engine == nil {
		return nil, errors.New("run executor dependencies are incomplete")
	}

	var cancel context.CancelFunc
	var control *runControl
	var handle *RunExecutionHandle
	for {
		e.mu.Lock()
		if existing, exists := e.control[runID]; exists {
			phase := existing.currentPhase()
			handle := existing.handle
			e.mu.Unlock()
			if phase != runControlWaitingPersisting && phase != runControlWaitingPersisted {
				// 同一 Run 的普通创建/恢复请求可能因客户端重试并发到达；
				// 首个执行负责状态迁移和工具装配，后续请求复用其句柄。
				return handle, nil
			}
			// waiting_input 已经落库或正在落库时，旧句柄不能作为恢复执行
			// 的句柄返回。等它完成清理后重新尝试领取，避免数据库已 running
			// 但新 Engine 没有启动的窗口。
			select {
			case <-handle.Done():
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		var runContext context.Context
		runContext, cancel = context.WithCancel(ctx)
		ctx = runContext
		handle = &RunExecutionHandle{done: make(chan struct{})}
		control = &runControl{handle: handle, cancel: cancel, phase: runControlRunning}
		e.control[runID] = control
		e.mu.Unlock()
		break
	}

	run, leaseManaged, err := e.claimExecution(ctx, runID, control)
	if errors.Is(err, errExecutionLeaseNotAcquired) {
		// 另一实例已持有有效租约。当前请求仍可返回数据库中的 running
		// Run，但不能在本进程创建第二个 Engine。
		e.removeControl(runID, control)
		cancel()
		control.handle.setResult(nil)
		return control.handle, nil
	}
	if err == nil && !leaseManaged {
		run, err = e.store.Start(ctx, runID)
	}
	if err != nil {
		// 非 nil Run 表示状态迁移已经完成，只是启动调用未能返回最新事实；
		// 此时必须走与工具装配失败相同的补偿，否则会留下没有执行句柄的 active Run。
		if run != nil {
			e.abortStart(ctx, runID, control)
		} else {
			e.removeControl(runID, control)
			cancel()
		}
		control.handle.setResult(err)
		return nil, fmt.Errorf("start run: %w", err)
	}
	if run == nil {
		e.removeControl(runID, control)
		cancel()
		err := errors.New("execution claim returned nil run")
		control.handle.setResult(err)
		return nil, err
	}
	if leaseManaged {
		// 工具初始化可能启动 MCP、发现工具或连接远端服务，不能等到
		// Engine goroutine 启动后才续租。否则初始化超过 TTL 时，另一实例
		// 可能接管同一 Run。
		control.leaseCtx, control.stopLease = e.startLeaseHeartbeat(ctx, run.ID, control)
		ctx = control.leaseCtx
	}
	toolSet, err := e.provider.Acquire(run.SettingsSnapshot)
	if err != nil {
		// Run 已经进入 running，工具无法装配时必须立即收敛，不能遗留 active Run。
		if control.isLeaseLost() {
			e.removeControl(runID, control)
			e.stopLease(control)
			control.handle.setResult(ErrExecutionLeaseLost)
			return nil, ErrExecutionLeaseLost
		}
		e.abortStart(ctx, runID, control)
		control.handle.setResult(err)
		return nil, fmt.Errorf("acquire run tools: %w", err)
	}
	if toolSet == nil {
		err := errors.New("acquire run tools returned nil tool set")
		if control.isLeaseLost() {
			e.removeControl(runID, control)
			e.stopLease(control)
			control.handle.setResult(ErrExecutionLeaseLost)
			return nil, ErrExecutionLeaseLost
		}
		e.abortStart(ctx, runID, control)
		control.handle.setResult(err)
		return nil, err
	}
	var contexts []attachment.FileContext
	if len(attachmentContexts) > 0 {
		contexts = append([]attachment.FileContext(nil), attachmentContexts[0]...)
	}

	// 句柄在工具装配期间已可被 Cancel 观察；持有 admission 完成最后检查和
	// Engine 入场，防止取消已落库但 context 尚未取消时插入执行。
	e.mu.Lock()
	current := e.control[runID]
	if current != control {
		e.mu.Unlock()
		toolSet.Release()
		e.stopLease(control)
		cancel()
		err := fmt.Errorf("run %q execution handle was replaced", runID)
		control.handle.setResult(err)
		return nil, err
	}
	control.admission.Lock()
	defer control.admission.Unlock()
	if ctx.Err() != nil {
		cancelPersisted := control.cancelPersisted
		e.mu.Unlock()
		toolSet.Release()
		if control.isLeaseLost() {
			e.removeControl(runID, control)
			e.stopLease(control)
			control.handle.setResult(ErrExecutionLeaseLost)
			return handle, nil
		}
		e.reconcileCancelledStart(ctx, runID, control, !cancelPersisted)
		return handle, nil
	}
	e.mu.Unlock()
	go e.execute(ctx, cancel, run, messages, contexts, toolSet, control)
	return handle, nil
}

func (e *RunExecutor) claimExecution(ctx context.Context, runID string, control *runControl) (*model.Run, bool, error) {
	leaseStore, ok := e.store.(RunExecutionLeaseStore)
	if !ok {
		return nil, false, nil
	}
	run, claimed, err := leaseStore.ClaimExecution(ctx, runID, e.ownerID, e.leaseTTL)
	if errors.Is(err, ErrExecutionLeaseUnsupported) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if !claimed || run == nil {
		return nil, true, errExecutionLeaseNotAcquired
	}
	control.owner = e.ownerID
	control.fence = run.ExecutionFence
	return run, true, nil
}

func (e *RunExecutor) abortStart(ctx context.Context, runID string, control *runControl) {
	e.removeControl(runID, control)
	control.cancel()
	e.stopLease(control)
	e.releaseExecution(ctx, runID, control)
	reconcileCtx, reconcileCancel := e.newPersistenceContext(ctx)
	defer reconcileCancel()
	if err := e.requestStartCancellation(reconcileCtx, runID); err != nil {
		logger.Warn("Run 启动失败后无法请求取消", logger.String("run_id", runID), logger.Err(err))
		return
	}
	if _, err := e.reconcileCancellation(reconcileCtx, runID); err != nil {
		logger.Warn("Run 启动失败后无法收敛取消", logger.String("run_id", runID), logger.Err(err))
	}
}

func (e *RunExecutor) requestStartCancellation(ctx context.Context, runID string) error {
	if _, err := e.store.RequestCancel(ctx, runID); err == nil {
		return nil
	}
	// RequestCancel 是幂等状态迁移；启动补偿不能因一次瞬时存储故障
	// 放弃收敛，否则进程内已无句柄的 Run 会永久占用 active 槽位。
	_, err := e.store.RequestCancel(ctx, runID)
	return err
}

// reconcileCancellation 以有限重试收敛已提交的 cancelling 状态。
// 进程内句柄已释放时不能将一次瞬时存储失败留给后续重启处理，否则会长期占用 active Run 槽位。
func (e *RunExecutor) reconcileCancellation(ctx context.Context, runID string) (*model.Run, error) {
	if run, err := e.store.ReconcileCancelling(ctx, runID); err == nil {
		return run, nil
	}
	return e.store.ReconcileCancelling(ctx, runID)
}

func (e *RunExecutor) reconcileCancelledStart(ctx context.Context, runID string, control *runControl, requestCancel bool) {
	e.removeControl(runID, control)
	control.cancel()
	e.stopLease(control)
	e.releaseExecution(ctx, runID, control)
	reconcileCtx, reconcileCancel := e.newPersistenceContext(ctx)
	defer reconcileCancel()
	if requestCancel {
		if err := e.requestStartCancellation(reconcileCtx, runID); err != nil {
			logger.Warn("Run 在启动前被取消后无法请求取消", logger.String("run_id", runID), logger.Err(err))
			control.handle.setResult(err)
			return
		}
	}
	if _, err := e.reconcileCancellation(reconcileCtx, runID); err != nil {
		logger.Warn("Run 在启动前被取消后无法收敛", logger.String("run_id", runID), logger.Err(err))
		control.handle.setResult(err)
		return
	}
	control.handle.setResult(nil)
}

func (e *RunExecutor) releaseExecution(ctx context.Context, runID string, control *runControl) {
	if control == nil || control.owner == "" {
		return
	}
	leaseStore, ok := e.store.(RunExecutionLeaseStore)
	if !ok {
		return
	}
	releaseCtx, releaseCancel := e.newPersistenceContext(ctx)
	defer releaseCancel()
	if _, err := leaseStore.ReleaseExecution(releaseCtx, runID, control.owner, control.fence); err != nil {
		logger.Warn("释放 Run 执行租约失败", logger.String("run_id", runID), logger.Err(err))
	}
}

func (e *RunExecutor) execute(ctx context.Context, cancel context.CancelFunc, run *model.Run, messages []llmcore.Message, attachmentContexts []attachment.FileContext, toolSet RunToolSet, control *runControl) {
	defer cancel()
	if control.leaseCtx != nil {
		ctx = control.leaseCtx
		defer e.stopLease(control)
	} else if control.owner != "" {
		leaseCtx, stopLease := e.startLeaseHeartbeat(ctx, run.ID, control)
		defer stopLease()
		ctx = leaseCtx
	}
	tools := append([]toolspkg.Tool(nil), toolSet.Tools()...)
	if e.attachmentReader != nil {
		ids := make([]string, 0, len(attachmentContexts))
		for _, c := range attachmentContexts {
			if c.FileID != "" {
				ids = append(ids, c.FileID)
			}
		}
		if len(ids) > 0 {
			tools = append(tools, toolspkg.NewAttachmentTool(e.attachmentReader, run.SessionID, ids))
		}
	}
	result, err := e.executeEngine(ctx, RunExecutionInput{
		RunID: run.ID, SessionID: run.SessionID, Settings: run.SettingsSnapshot, Snapshot: run.ExecutionSnapshot,
		Messages: append([]llmcore.Message(nil), messages...), Tools: tools, AttachmentContexts: attachmentContexts, EventPublisher: e.publisher,
	})
	// Engine 已经退出后才释放外部工具连接，避免 in-flight 调用使用已关闭资源。
	toolSet.Release()
	if control.isLeaseLost() {
		e.removeControl(run.ID, control)
		control.handle.setResult(ErrExecutionLeaseLost)
		return
	}
	if err == nil && result.Kind == RunExecutionWaitingInput {
		// 在写入 waiting_input 前先标记句柄不可复用，避免回答请求在
		// 持久化窗口内把旧句柄当成新的恢复执行。
		control.setPhase(runControlWaitingPersisting)
	}

	// 取消只停止 Engine；状态收尾继续使用独立且有界的持久化上下文。
	// WithoutCancel 保留“取消后仍写终态”的语义，WithTimeout 防止存储异常时执行 goroutine 无限滞留。
	persistenceCtx, persistenceCancel := e.newPersistenceContext(ctx)
	defer persistenceCancel()
	persistErr := e.persistResult(persistenceCtx, run, result, err, control)
	if persistErr == nil && err == nil && result.Kind == RunExecutionWaitingInput {
		control.setPhase(runControlWaitingPersisted)
	}
	if persistErr != nil && !errors.Is(persistErr, ErrExecutionLeaseLost) {
		persistenceCancel()
		reconcileCtx, reconcileCancel := e.newPersistenceContext(ctx)
		e.reconcileAfterPersistenceFailure(reconcileCtx, run.ID)
		reconcileCancel()
		e.releaseExecution(ctx, run.ID, control)
	}
	if errors.Is(persistErr, ErrExecutionLeaseLost) {
		e.removeControl(run.ID, control)
		control.handle.setResult(persistErr)
		return
	}
	if persistErr == nil && e.publisher != nil && isTerminalExecution(result, err) {
		if marker, ok := e.publisher.(completedRunEventMarker); ok {
			if markErr := marker.MarkCompleted(persistenceCtx, run.ID); markErr != nil {
				// 事件流只是实时旁路，TTL 失败不能回滚已提交的 Run 终态。
				logger.Warn("完成事件流保留时间设置失败", logger.String("run_id", run.ID), logger.Err(markErr))
			}
		}
	}
	// Engine 和 ToolSet 已退出，控制句柄不能因持久化失败滞留在进程内。
	// 先删除再通知 Wait，保证后续 Cancel 立即走数据库 reconciliation。
	e.removeControl(run.ID, control)
	control.handle.setResult(persistErr)
}

func (e *RunExecutor) stopLease(control *runControl) {
	if control == nil || control.stopLease == nil {
		return
	}
	control.stopLease()
}

func (e *RunExecutor) startLeaseHeartbeat(ctx context.Context, runID string, control *runControl) (context.Context, func()) {
	leaseStore, ok := e.store.(RunExecutionLeaseStore)
	if !ok || control.owner == "" {
		return ctx, func() {}
	}
	leaseCtx, cancel := context.WithCancel(ctx)
	stop := make(chan struct{})
	var stopOnce sync.Once
	interval := e.leaseTTL / 3
	if interval <= 0 {
		interval = time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				renewCtx, renewCancel := context.WithTimeout(context.WithoutCancel(ctx), e.persistenceTimeout)
				ok, err := leaseStore.RenewExecution(renewCtx, runID, control.owner, control.fence, e.leaseTTL)
				renewCancel()
				if errors.Is(err, ErrExecutionCancelRequested) {
					// 取消状态已经由另一实例持久化，当前 owner 停止 Engine，
					// 同时继续续租，直到 Engine 和工具完成收尾，再用自己的 fence
					// 收敛 cancelled。否则慢取消可能在收尾期间失去写回权。
					cancel()
					continue
				}
				if err != nil || !ok {
					control.markLeaseLost()
					cancel()
					return
				}
			case <-stop:
				return
			}
		}
	}()
	return leaseCtx, func() {
		stopOnce.Do(func() {
			close(stop)
			cancel()
		})
	}
}

func (e *RunExecutor) newPersistenceContext(parent context.Context) (context.Context, context.CancelFunc) {
	timeout := e.persistenceTimeout
	if timeout <= 0 {
		timeout = runPersistenceTimeout
	}
	return context.WithTimeout(context.WithoutCancel(parent), timeout)
}

// reconcileAfterPersistenceFailure 避免结果写入失败后留下没有进程句柄的活跃 Run。
// 先处理已经进入 cancelling 的竞争窗口；仍处于活跃状态时再请求取消并收敛。
func (e *RunExecutor) reconcileAfterPersistenceFailure(ctx context.Context, runID string) {
	if _, err := e.reconcileCancellation(ctx, runID); err == nil {
		return
	}
	if _, err := e.store.RequestCancel(ctx, runID); err != nil {
		logger.Warn("执行结果持久化失败后无法请求取消 Run", logger.String("run_id", runID), logger.Err(err))
		return
	}
	if _, err := e.reconcileCancellation(ctx, runID); err != nil {
		logger.Warn("执行结果持久化失败后无法收敛 Run", logger.String("run_id", runID), logger.Err(err))
	}
}

func isTerminalExecution(result RunExecutionResult, engineErr error) bool {
	if engineErr != nil {
		return true
	}
	switch result.Kind {
	case RunExecutionSucceeded, RunExecutionFailed, RunExecutionCancelled:
		return true
	default:
		return false
	}
}

func (e *RunExecutor) executeEngine(ctx context.Context, input RunExecutionInput) (result RunExecutionResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = RunExecutionResult{Kind: RunExecutionFailed, Error: fmt.Errorf("engine panic: %v", recovered)}
			err = fmt.Errorf("engine panic: %v\n%s", recovered, debug.Stack())
		}
	}()
	result, err = e.engine.Execute(ctx, input)
	if ctx.Err() != nil {
		return RunExecutionResult{Kind: RunExecutionCancelled, Error: ctx.Err()}, nil
	}
	if err != nil {
		return RunExecutionResult{Kind: RunExecutionFailed, Error: err}, nil
	}
	if result.Kind == "" {
		return RunExecutionResult{Kind: RunExecutionFailed, Error: errors.New("engine returned empty result kind")}, nil
	}
	return result, nil
}

func (e *RunExecutor) persistResult(ctx context.Context, run *model.Run, result RunExecutionResult, engineErr error, control *runControl) error {
	if engineErr != nil {
		result = RunExecutionResult{Kind: RunExecutionFailed, Error: engineErr}
	}
	switch result.Kind {
	case RunExecutionWaitingInput:
		if result.Question == nil {
			return errors.New("waiting input result has no question")
		}
		if err := e.saveWaitingInput(ctx, run.ID, result.Snapshot, result.Question, control); err != nil {
			return fmt.Errorf("persist waiting input: %w", err)
		}
		return nil
	case RunExecutionCancelled:
		return e.finishExecution(ctx, run.ID, result, control)
	case RunExecutionFailed:
		return e.finishExecution(ctx, run.ID, result, control)
	case RunExecutionSucceeded:
		return e.finishExecution(ctx, run.ID, result, control)
	default:
		result.Kind = RunExecutionFailed
		result.Error = errors.New("unknown engine result kind")
		return e.finishExecution(ctx, run.ID, result, control)
	}
}

func (e *RunExecutor) saveWaitingInput(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage, control *runControl) error {
	if control != nil && control.owner != "" {
		leaseStore, ok := e.store.(RunExecutionLeaseStore)
		if !ok {
			return ErrExecutionLeaseUnsupported
		}
		return leaseStore.SaveWaitingInputWithLease(ctx, runID, snapshot, question, control.owner, control.fence)
	}
	return e.store.SaveWaitingInput(ctx, runID, snapshot, question)
}

func (e *RunExecutor) finishExecution(ctx context.Context, runID string, result RunExecutionResult, control *runControl) error {
	if control != nil && control.owner != "" {
		leaseStore, ok := e.store.(RunExecutionLeaseStore)
		if !ok {
			return ErrExecutionLeaseUnsupported
		}
		return leaseStore.FinishWithLease(ctx, runID, result, control.owner, control.fence)
	}
	return e.store.Finish(ctx, runID, result)
}

// Cancel 先持久化 cancelling，再通知句柄；句柄缺失或已退出时立即 reconciliation。
func (e *RunExecutor) Cancel(ctx context.Context, runID string) (*model.Run, error) {
	e.mu.Lock()
	control := e.control[runID]
	e.mu.Unlock()
	if control == nil {
		run, err := e.store.RequestCancel(ctx, runID)
		if err != nil {
			return nil, fmt.Errorf("request run cancel: %w", err)
		}
		// 另一个实例仍持有有效租约时，只记录 cancelling，不能由当前实例
		// 直接改成 cancelled。持有者还可能正在执行外部动作，需要它自己
		// 收到取消信号并完成收尾。
		if executionLeaseActive(run, time.Now().UTC()) {
			return run, nil
		}
		return e.reconcileCancellation(ctx, runID)
	}
	control.admission.Lock()
	defer control.admission.Unlock()
	run, err := e.store.RequestCancel(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("request run cancel: %w", err)
	}
	control.cancelPersisted = true
	if handleEnded(control.handle) {
		return e.reconcileCancellation(ctx, runID)
	}
	control.cancel()
	return run, nil
}

func handleEnded(handle *RunExecutionHandle) bool {
	handle.mu.Lock()
	defer handle.mu.Unlock()
	return handle.ended
}

func executionLeaseActive(run *model.Run, now time.Time) bool {
	return run != nil && run.ExecutionOwner != "" && run.ExecutionLeaseUntil != nil && run.ExecutionLeaseUntil.After(now)
}

func (e *RunExecutor) removeControl(runID string, control *runControl) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if current, ok := e.control[runID]; ok && current == control {
		delete(e.control, runID)
	}
}
