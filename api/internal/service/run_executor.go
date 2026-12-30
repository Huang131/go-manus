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

// ErrRunPersistence 是写回失败时可安全展示给用户的通用原因，具体错误留在日志和句柄中。
var ErrRunPersistence = errors.New("执行结果保存失败")
var errExecutorShutdown = errors.New("服务关闭，执行已中断")

var errExecutionLeaseNotAcquired = errors.New("run execution lease not acquired")

// RunExecutionKind 是 Engine adapter 返回给 RunExecutor 的有限结果集合。
type RunExecutionKind string

const (
	RunExecutionSucceeded    RunExecutionKind = "succeeded"
	RunExecutionWaitingInput RunExecutionKind = "waiting_input"
	RunExecutionFailed       RunExecutionKind = "failed"
	RunExecutionCancelled    RunExecutionKind = "cancelled"
	RunExecutionInterrupted  RunExecutionKind = "interrupted"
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
	// ExecutionOwner 和 ExecutionFence 绑定工具登记与当前执行租约。
	ExecutionOwner string
	ExecutionFence int64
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
	ClaimExecution(ctx context.Context, target model.ExecutionTarget, owner string, leaseTTL time.Duration) (*model.Run, bool, error)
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
	// 重复请求可以在首次 Start 领取成功前看到本句柄，不能据此推断已进入 running。
	claimPending bool
}

// startedLocally 只有当前进程完成执行入场后才能确认 running。
func (h *RunExecutionHandle) startedLocally() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.claimPending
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
	artifactFiles    FileService
	// persistenceTimeout 限制每次独立持久化或收敛尝试的最长时间。
	persistenceTimeout time.Duration
	leaseTTL           time.Duration
	ownerID            string

	mu      sync.Mutex
	control map[string]*runControl
	closed  bool
}

type runControlPhase uint8

const (
	runControlRunning runControlPhase = iota
	runControlWaitingPersisting
	runControlWaitingPersisted
)

type runControl struct {
	target          model.ExecutionTarget
	handle          *RunExecutionHandle
	cancel          context.CancelFunc
	interrupt       context.CancelCauseFunc
	admission       sync.Mutex
	cancelPersisted bool
	owner           string
	fence           int64
	leaseMu         sync.Mutex
	leaseLost       bool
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
func (e *RunExecutor) Start(ctx context.Context, target model.ExecutionTarget, messages []llmcore.Message, attachmentContexts ...[]attachment.FileContext) (*RunExecutionHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if e.store == nil || e.provider == nil || e.engine == nil {
		return nil, errors.New("run executor dependencies are incomplete")
	}

	var cancel context.CancelFunc
	runID := target.RunID
	var control *runControl
	var handle *RunExecutionHandle
	for {
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return nil, errors.New("run executor is closed")
		}
		if existing, exists := e.control[runID]; exists {
			phase := existing.currentPhase()
			handle := existing.handle
			e.mu.Unlock()
			// 更早的调用不能等当前轮执行完，也不能把当前轮的句柄当成本轮已启动。
			if target.Fence < existing.target.Fence || target.SnapshotRevision < existing.target.SnapshotRevision {
				missed := &RunExecutionHandle{done: make(chan struct{}), claimPending: true}
				missed.setResult(nil)
				return missed, nil
			}
			if target == existing.target && phase != runControlWaitingPersisting && phase != runControlWaitingPersisted {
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

		runContext, interrupt := context.WithCancelCause(ctx)
		cancel = func() { interrupt(context.Canceled) }
		ctx = runContext
		handle = &RunExecutionHandle{done: make(chan struct{}), claimPending: true}
		control = &runControl{target: target, handle: handle, cancel: cancel, interrupt: interrupt, phase: runControlRunning}
		e.control[runID] = control
		e.mu.Unlock()
		break
	}

	run, leaseManaged, err := e.claimExecution(ctx, target, control)
	if errors.Is(err, errExecutionLeaseNotAcquired) {
		// 未领取也可能意味着任务已被取消。应用层会读取数据库状态。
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
		ctx, control.stopLease = e.startLeaseHeartbeat(ctx, run.ID, control)
	}
	// Claim 可能在关闭信号之后成功返回，此时仍需用刚取得的租约写回中断。
	if errors.Is(context.Cause(ctx), errExecutorShutdown) {
		e.completeExecution(ctx, run, interruptedResult(run.ExecutionSnapshot), nil, control)
		return handle, nil
	}
	toolSet, err := e.provider.Acquire(run.SettingsSnapshot)
	if errors.Is(context.Cause(ctx), errExecutorShutdown) {
		if toolSet != nil {
			toolSet.Release()
		}
		e.completeExecution(ctx, run, interruptedResult(run.ExecutionSnapshot), nil, control)
		return handle, nil
	}
	if err == nil && toolSet == nil {
		err = errors.New("acquire run tools returned nil tool set")
	}
	if err != nil {
		if toolSet != nil {
			toolSet.Release()
		}
		if leaseManaged {
			// 不能先释放租约再请求取消，否则可能误伤接管任务的新实例。
			defer cancel()
			e.completeExecution(ctx, run, RunExecutionResult{
				Kind: RunExecutionFailed, Snapshot: run.ExecutionSnapshot, Error: errors.New("执行工具初始化失败"),
			}, nil, control)
		} else {
			e.abortStart(ctx, runID, control)
			control.handle.setResult(err)
		}
		return nil, fmt.Errorf("acquire run tools: %w", err)
	}
	var contexts []attachment.FileContext
	if len(attachmentContexts) > 0 {
		contexts = append([]attachment.FileContext(nil), attachmentContexts[0]...)
	}

	// 句柄在工具装配期间已可被 Cancel 观察；持有 admission 完成最后检查和
	// Engine 入场，防止取消已落库但 context 尚未取消时插入执行。
	// 取消请求可能正在等数据库；等待 admission 时不能挡住其他任务或 Shutdown。
	control.admission.Lock()
	defer control.admission.Unlock()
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
	if ctx.Err() != nil {
		cancelPersisted := control.cancelPersisted
		e.mu.Unlock()
		toolSet.Release()
		if errors.Is(context.Cause(ctx), errExecutorShutdown) {
			e.completeExecution(ctx, run, interruptedResult(run.ExecutionSnapshot), nil, control)
			return handle, nil
		}
		if leaseManaged {
			defer cancel()
			e.completeExecution(ctx, run, RunExecutionResult{
				Kind: RunExecutionCancelled, Snapshot: run.ExecutionSnapshot, Error: context.Canceled,
			}, nil, control)
			return handle, nil
		}
		e.reconcileCancelledStart(ctx, runID, control, !cancelPersisted)
		return handle, nil
	}
	e.mu.Unlock()
	handle.mu.Lock()
	handle.claimPending = false
	handle.mu.Unlock()
	go e.execute(ctx, cancel, run, messages, contexts, toolSet, control)
	return handle, nil
}

func (e *RunExecutor) claimExecution(ctx context.Context, target model.ExecutionTarget, control *runControl) (*model.Run, bool, error) {
	leaseStore, ok := e.store.(RunExecutionLeaseStore)
	if !ok {
		return nil, false, nil
	}
	run, claimed, err := leaseStore.ClaimExecution(ctx, target, e.ownerID, e.leaseTTL)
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
	defer e.removeControl(runID, control)
	control.cancel()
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
	defer e.removeControl(runID, control)
	control.cancel()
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
	publisher := e.publisher
	if publisher != nil && e.artifactFiles != nil {
		publisher = &artifactPublisher{sessionID: run.SessionID, files: e.artifactFiles, next: publisher}
	}
	result, err := e.executeEngine(ctx, RunExecutionInput{
		RunID: run.ID, SessionID: run.SessionID, Settings: run.SettingsSnapshot, Snapshot: run.ExecutionSnapshot,
		Messages: append([]llmcore.Message(nil), messages...), Tools: tools, AttachmentContexts: attachmentContexts, EventPublisher: publisher,
		ExecutionOwner: control.owner, ExecutionFence: control.fence,
	})
	// Engine 已经退出后才释放外部工具连接，避免 in-flight 调用使用已关闭资源。
	toolSet.Release()
	e.completeExecution(ctx, run, result, err, control)
}

func interruptedResult(snapshot model.RunExecutionSnapshot) RunExecutionResult {
	return RunExecutionResult{Kind: RunExecutionInterrupted, Error: errExecutorShutdown, Snapshot: snapshot}
}

// completeExecution 在通知句柄和释放控制权前完成全部数据库写入、事件投递和续租清理。
func (e *RunExecutor) completeExecution(ctx context.Context, run *model.Run, result RunExecutionResult, err error, control *runControl) {
	var persistErr error
	defer func() {
		e.stopLease(control)
		e.removeControl(run.ID, control)
		control.handle.setResult(persistErr)
	}()
	if control.isLeaseLost() {
		persistErr = ErrExecutionLeaseLost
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
	persistErr = e.persistResult(persistenceCtx, run, result, err, control)
	if errors.Is(persistErr, ErrExecutionCancelRequested) {
		// 取消在 Engine 返回后抢先落库，仍由当前租约持有者带 fence 写回取消。
		result = RunExecutionResult{Kind: RunExecutionCancelled, Snapshot: snapshotWithSpend(run.ExecutionSnapshot, result.Snapshot.Budget), Error: context.Canceled}
		persistErr = e.finishExecution(persistenceCtx, run.ID, result, control)
	}
	if persistErr != nil {
		if !errors.Is(persistErr, ErrExecutionLeaseLost) {
			logger.Warn("执行结果写入失败", logger.String("run_id", run.ID), logger.Err(persistErr))
			persistenceCancel()
			e.reconcileAfterPersistenceFailure(ctx, run, control, result.Snapshot.Budget)
		}
		return
	}
	if err == nil && result.Kind == RunExecutionWaitingInput {
		control.setPhase(runControlWaitingPersisted)
		// 页面收到 wait 就能立即回答，必须在问题和检查点提交后才发布。
		if e.publisher != nil {
			if publishErr := e.publisher.Publish(persistenceCtx, run.ID, model.NewWaitEvent()); publishErr != nil {
				logger.Warn("发布等待输入事件失败", logger.String("run_id", run.ID), logger.Err(publishErr))
			}
		}
		return
	}
	if marker, ok := e.publisher.(completedRunEventMarker); ok && isTerminalExecution(result, err) {
		if markErr := marker.MarkCompleted(persistenceCtx, run.ID); markErr != nil {
			logger.Warn("完成事件流保留时间设置失败", logger.String("run_id", run.ID), logger.Err(markErr))
		}
	}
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
	// 用户取消后仍要续租到工具和终态写入完成；收尾时单独中止并等待在途续租。
	heartbeatCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	interval := e.leaseTTL / 3
	if interval <= 0 {
		interval = time.Second
	}
	// 首次续租已过去 TTL 的三分之一，单次请求至多再占三分之一。
	renewTimeout := interval
	if e.persistenceTimeout > 0 {
		renewTimeout = min(renewTimeout, e.persistenceTimeout)
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				renewCtx, renewCancel := context.WithTimeout(heartbeatCtx, renewTimeout)
				ok, err := leaseStore.RenewExecution(renewCtx, runID, control.owner, control.fence, e.leaseTTL)
				renewCancel()
				if heartbeatCtx.Err() != nil {
					return
				}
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
			case <-heartbeatCtx.Done():
				return
			}
		}
	}()
	return leaseCtx, func() {
		stop()
		cancel()
		<-done
	}
}

func (e *RunExecutor) newPersistenceContext(parent context.Context) (context.Context, context.CancelFunc) {
	timeout := e.persistenceTimeout
	if timeout <= 0 {
		timeout = runPersistenceTimeout
	}
	return context.WithTimeout(context.WithoutCancel(parent), timeout)
}

// reconcileAfterPersistenceFailure 用独立超时写入最小失败结果，避免把数据库故障伪装成用户取消。
func (e *RunExecutor) reconcileAfterPersistenceFailure(parent context.Context, run *model.Run, control *runControl, spend model.RunExecutionBudget) {
	ctx, cancel := e.newPersistenceContext(parent)
	defer cancel()
	if control.owner == "" && errors.Is(context.Cause(parent), context.Canceled) {
		// 无租约的兼容存储依靠状态条件更新，只收敛已落库的取消。
		if _, err := e.reconcileCancellation(ctx, run.ID); err == nil {
			return
		}
	}
	failed := RunExecutionResult{Kind: RunExecutionFailed, Error: ErrRunPersistence, Snapshot: snapshotWithSpend(run.ExecutionSnapshot, spend)}
	err := e.finishExecution(ctx, run.ID, failed, control)
	if errors.Is(err, ErrExecutionCancelRequested) {
		err = e.finishExecution(ctx, run.ID, RunExecutionResult{Kind: RunExecutionCancelled, Snapshot: failed.Snapshot, Error: context.Canceled}, control)
	}
	if err != nil && !errors.Is(err, ErrExecutionLeaseLost) {
		logger.Warn("执行失败状态写入失败", logger.String("run_id", run.ID), logger.Err(err))
		e.releaseExecution(parent, run.ID, control)
	}
}

func isTerminalExecution(result RunExecutionResult, engineErr error) bool {
	if engineErr != nil {
		return true
	}
	switch result.Kind {
	case RunExecutionSucceeded, RunExecutionFailed, RunExecutionCancelled, RunExecutionInterrupted:
		return true
	default:
		return false
	}
}

// 终止执行时只接收累计消耗。迟到的正文与计划不再生效，旧轮次用量也不能重复相加。
func snapshotWithSpend(base model.RunExecutionSnapshot, spent model.RunExecutionBudget) model.RunExecutionSnapshot {
	b := &base.Budget
	b.LLMCalls = max(b.LLMCalls, spent.LLMCalls)
	b.ToolCalls = max(b.ToolCalls, spent.ToolCalls)
	b.TotalTokens = max(b.TotalTokens, spent.TotalTokens)
	b.ElapsedMilliseconds = max(b.ElapsedMilliseconds, spent.ElapsedMilliseconds)
	if spent.StartedAt != nil {
		b.StartedAt = spent.StartedAt
	}
	return base
}

func (e *RunExecutor) executeEngine(ctx context.Context, input RunExecutionInput) (result RunExecutionResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = RunExecutionResult{Kind: RunExecutionFailed, Error: fmt.Errorf("engine panic: %v", recovered)}
			err = fmt.Errorf("engine panic: %v\n%s", recovered, debug.Stack())
		}
	}()
	result, err = e.engine.Execute(ctx, input)
	if errors.Is(context.Cause(ctx), errExecutorShutdown) {
		return interruptedResult(snapshotWithSpend(input.Snapshot, result.Snapshot.Budget)), nil
	}
	if ctx.Err() != nil {
		return RunExecutionResult{Kind: RunExecutionCancelled, Error: ctx.Err(), Snapshot: snapshotWithSpend(input.Snapshot, result.Snapshot.Budget)}, nil
	}
	if err != nil {
		return RunExecutionResult{Kind: RunExecutionFailed, Error: err, Snapshot: snapshotWithSpend(input.Snapshot, result.Snapshot.Budget)}, nil
	}
	if result.Kind == "" {
		return RunExecutionResult{Kind: RunExecutionFailed, Error: errors.New("engine returned empty result kind"), Snapshot: snapshotWithSpend(input.Snapshot, result.Snapshot.Budget)}, nil
	}
	return result, nil
}

func (e *RunExecutor) persistResult(ctx context.Context, run *model.Run, result RunExecutionResult, engineErr error, control *runControl) error {
	if engineErr != nil {
		result = RunExecutionResult{Kind: RunExecutionFailed, Error: engineErr, Snapshot: snapshotWithSpend(run.ExecutionSnapshot, result.Snapshot.Budget)}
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
	case RunExecutionCancelled, RunExecutionInterrupted, RunExecutionFailed, RunExecutionSucceeded:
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

// Shutdown 拒绝新执行并中断本机任务，等待持久化和工具清理；不伪造用户取消。
func (e *RunExecutor) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	e.closed = true
	controls := make([]*runControl, 0, len(e.control))
	for _, control := range e.control {
		controls = append(controls, control)
		control.interrupt(errExecutorShutdown)
	}
	e.mu.Unlock()

	var firstErr error
	for _, control := range controls {
		if err := control.handle.Wait(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Cancel 先持久化 cancelling，再通知句柄；句柄缺失或已退出时立即收敛。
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
	if handleEnded(control.handle) || control.currentPhase() == runControlWaitingPersisted {
		// 旧句柄结束的同时，另一实例可能已恢复同一个 Run 并领取新租约。
		if executionLeaseActive(run, time.Now().UTC()) {
			return run, nil
		}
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
