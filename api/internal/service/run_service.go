package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Huang131/go-manus/api/internal/apperr"
	"github.com/Huang131/go-manus/api/internal/llm"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/repository"
	"github.com/Huang131/go-manus/api/internal/settings"
	"github.com/google/uuid"
)

// runStore 是 RunService 需要的最小持久化边界。
// 具体 Repository 接口可以包含更多查询能力，但服务只依赖这些状态和消息操作。
type runStore interface {
	CreateWithInitialMessage(ctx context.Context, run *model.Run, initial *model.RunMessage) (*model.Run, bool, error)
	GetByID(ctx context.Context, id string) (*model.Run, error)
	FindBySessionAndIdempotencyKey(ctx context.Context, sessionID, idempotencyKey string) (*model.Run, error)
	GetActiveBySessionID(ctx context.Context, sessionID string) (*model.Run, error)
	ListBySessionID(ctx context.Context, sessionID string, limit, offset int) ([]*model.Run, int, error)
	ListMessages(ctx context.Context, runID string) ([]*model.RunMessage, error)
	ListMessagesByRunIDs(ctx context.Context, runIDs []string) (map[string][]*model.RunMessage, error)
	TransitionStatus(ctx context.Context, id string, from []model.RunStatus, to model.RunStatus) (bool, error)
	RecoverStaleRuns(ctx context.Context) (repository.RunRecoveryStats, error)
	EnterWaitingInput(ctx context.Context, runID string, expectedRevision int, snapshot model.RunExecutionSnapshot, question *model.RunMessage) (bool, error)
	ResumeWaitingInput(ctx context.Context, runID string, expectedRevision int, answer *model.RunMessage) (repository.ResumeWaitingInputResult, error)
	FinishTerminal(ctx context.Context, runID string, terminal repository.TerminalTransition, final *model.RunMessage) (bool, error)
}

// ErrRunBudgetExceeded 区分整个 Run 的资源耗尽与单次模型请求超时。
var ErrRunBudgetExceeded = errors.New("run execution budget exceeded")

// ErrExecutionLeaseUnsupported 表示底层仓储尚未提供跨实例执行租约能力。
// 仅用于兼容内存测试替身，生产 PostgreSQL 仓储必须实现该能力。
var ErrExecutionLeaseUnsupported = errors.New("execution lease is unsupported")

// ErrExecutionLeaseLost 表示执行器已失去数据库中的 owner/fence 执行权。
var ErrExecutionLeaseLost = repository.ErrExecutionLeaseLost

// ErrExecutionCancelRequested 表示当前租约 owner 观察到跨实例持久化的取消请求。
var ErrExecutionCancelRequested = repository.ErrExecutionCancelRequested

type executionLeaseStore interface {
	repository.ExecutionLeaseRepository
}

type expiredRunRecoveryStore interface {
	repository.ExpiredRunRecoveryRepository
}

// ExpiredRunRecoverer 是周期回收调度器需要的最小服务能力。
type ExpiredRunRecoverer interface {
	RecoverExpiredExecutions(ctx context.Context) (repository.RunRecoveryStats, error)
}

// RunService 是 Run 聚合的唯一业务入口。
//
// 3C 只负责持久化用例和状态约束，不启动 Engine、不管理进程内 cancel 句柄，也不发布事件。
type RunService interface {
	Create(ctx context.Context, input CreateRunInput) (*model.Run, error)
	Get(ctx context.Context, id string) (*model.Run, error)
	FindBySessionAndIdempotencyKey(ctx context.Context, sessionID, idempotencyKey string) (*model.Run, error)
	GetActiveBySessionID(ctx context.Context, sessionID string) (*model.Run, error)
	ListBySessionID(ctx context.Context, sessionID string, limit, offset int) ([]*model.Run, int, error)
	ListMessages(ctx context.Context, runID string) ([]*model.RunMessage, error)
	ListMessagesByRunIDs(ctx context.Context, runIDs []string) (map[string][]*model.RunMessage, error)
	Start(ctx context.Context, id string) (*model.Run, error)
	RecoverAfterRestart(ctx context.Context) (repository.RunRecoveryStats, error)
	EnterWaitingInput(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage) (*model.Run, error)
	SubmitInput(ctx context.Context, runID string, input SubmitInputRequest) (*RunResume, error)
	RequestCancel(ctx context.Context, id string) (*model.Run, error)
	ReconcileCancelling(ctx context.Context, id string) (*model.Run, error)
	SaveWaitingInput(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage) error
	Finish(ctx context.Context, runID string, result RunExecutionResult) error
	ClaimExecution(ctx context.Context, target model.ExecutionTarget, owner string, leaseTTL time.Duration) (*model.Run, bool, error)
	RenewExecution(ctx context.Context, runID, owner string, fence int64, leaseTTL time.Duration) (bool, error)
	ReleaseExecution(ctx context.Context, runID, owner string, fence int64) (bool, error)
	SaveWaitingInputWithLease(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage, owner string, fence int64) error
	FinishWithLease(ctx context.Context, runID string, result RunExecutionResult, owner string, fence int64) error
}

// MaxIdempotencyKeyLength 与数据库 VARCHAR(255) 保持一致，避免超长键进入事务后才失败。
const MaxIdempotencyKeyLength = 255

// CreateRunInput 是创建一次顶层用户请求所需的冻结输入。
type CreateRunInput struct {
	SessionID        string
	IdempotencyKey   string
	SettingsSnapshot settings.AgentSettings
	PromptHash       string
	Content          string
	Attachments      []string
}

// SubmitInputRequest 是 waiting_input Run 的一次用户恢复输入。
type SubmitInputRequest struct {
	IdempotencyKey   string
	ReplyToMessageID string
	Content          string
	Attachments      []string
}

// RunResume 包含恢复后的 Run 和确定性的 Engine 上下文。
type RunResume struct {
	Run            *model.Run
	Messages       []llmcore.Message
	StartExecution bool
	AlreadyApplied bool
}

type defaultRunService struct {
	store runStore
}

// NewRunService 创建纯 Run 用例服务。
func NewRunService(store runStore) RunService {
	return &defaultRunService{store: store}
}

// Create 原子创建 Run 和首条用户消息；幂等重试由 Repository 返回原聚合。
func (s *defaultRunService) Create(ctx context.Context, input CreateRunInput) (*model.Run, error) {
	if err := validateCreateInput(input); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	run := &model.Run{
		ID:               uuid.NewString(),
		SessionID:        input.SessionID,
		Status:           model.RunStatusPending,
		IdempotencyKey:   input.IdempotencyKey,
		SettingsSnapshot: input.SettingsSnapshot,
		PromptHash:       input.PromptHash,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	initial := &model.RunMessage{
		RequestedModelID: llm.ModelIDFromContext(ctx),
		ID:               uuid.NewString(),
		SessionID:        run.SessionID,
		RunID:            run.ID,
		IdempotencyKey:   run.IdempotencyKey,
		Role:             model.RoleUser,
		Content:          input.Content,
		Attachments:      append([]string(nil), input.Attachments...),
		CreatedAt:        now,
	}
	created, inserted, err := s.store.CreateWithInitialMessage(ctx, run, initial)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	if !inserted {
		messages, err := s.store.ListMessages(ctx, created.ID)
		if err != nil {
			return nil, normalizeRunError(err)
		}
		storedInput := findMessageByIdempotency(messages, input.IdempotencyKey)
		if storedInput == nil || storedInput.RequestedModelID != initial.RequestedModelID || !sameInitialInput(storedInput, created, input) {
			return nil, apperr.Conflict("idempotency key is already bound to different input")
		}
	}
	return created, nil
}

func sameInitialInput(message *model.RunMessage, run *model.Run, input CreateRunInput) bool {
	return message.RunID == run.ID && message.SessionID == run.SessionID && message.Role == model.RoleUser &&
		message.ReplyToMessageID == "" && message.Content == input.Content && sameStrings(message.Attachments, input.Attachments)
}

func validateCreateInput(input CreateRunInput) error {
	if strings.TrimSpace(input.SessionID) == "" || strings.TrimSpace(input.IdempotencyKey) == "" {
		return apperr.BadRequest("session id and idempotency key are required")
	}
	if len([]rune(input.IdempotencyKey)) > MaxIdempotencyKeyLength {
		return apperr.BadRequest("idempotency key is too long")
	}
	if strings.TrimSpace(input.PromptHash) == "" {
		return apperr.BadRequest("prompt hash is required")
	}
	if strings.TrimSpace(input.Content) == "" {
		return apperr.BadRequest("content is required")
	}
	if err := input.SettingsSnapshot.Validate(); err != nil {
		return apperr.BadRequest(fmt.Sprintf("invalid settings snapshot: %v", err))
	}
	return nil
}

// Get 获取 Run；不存在统一返回 404 业务错误。
func (s *defaultRunService) Get(ctx context.Context, id string) (*model.Run, error) {
	if strings.TrimSpace(id) == "" {
		return nil, apperr.BadRequest("run id is required")
	}
	run, err := s.store.GetByID(ctx, id)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	if run == nil {
		return nil, apperr.NotFound("run not found")
	}
	return run, nil
}

// FindBySessionAndIdempotencyKey 查找客户端创建请求已持久化的 Run；未找到时返回 nil。
func (s *defaultRunService) FindBySessionAndIdempotencyKey(ctx context.Context, sessionID, idempotencyKey string) (*model.Run, error) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(idempotencyKey) == "" {
		return nil, apperr.BadRequest("session id and idempotency key are required")
	}
	run, err := s.store.FindBySessionAndIdempotencyKey(ctx, sessionID, idempotencyKey)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	return run, nil
}

// GetActiveBySessionID 查询会话当前活跃 Run，不把旧 Session 状态字段当作执行事实。
func (s *defaultRunService) GetActiveBySessionID(ctx context.Context, sessionID string) (*model.Run, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, apperr.BadRequest("session id is required")
	}
	run, err := s.store.GetActiveBySessionID(ctx, sessionID)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	return run, nil
}

// ListBySessionID 读取会话历史 Run；分页边界由 Repository 统一执行。
func (s *defaultRunService) ListBySessionID(ctx context.Context, sessionID string, limit, offset int) ([]*model.Run, int, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, 0, apperr.BadRequest("session id is required")
	}
	runs, total, err := s.store.ListBySessionID(ctx, sessionID, limit, offset)
	if err != nil {
		return nil, 0, normalizeRunError(err)
	}
	return runs, total, nil
}

// ListMessages 暴露 Run 聚合的持久化消息读取，供应用层组装 UI 历史视图。
func (s *defaultRunService) ListMessages(ctx context.Context, runID string) ([]*model.RunMessage, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, apperr.BadRequest("run id is required")
	}
	messages, err := s.store.ListMessages(ctx, runID)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	return messages, nil
}

// ListMessagesByRunIDs 批量读取历史消息，供应用层组装分页视图。
func (s *defaultRunService) ListMessagesByRunIDs(ctx context.Context, runIDs []string) (map[string][]*model.RunMessage, error) {
	if len(runIDs) == 0 {
		return map[string][]*model.RunMessage{}, nil
	}
	messages, err := s.store.ListMessagesByRunIDs(ctx, runIDs)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	return messages, nil
}

// Start 负责幂等启动 Run：pending 迁移到 running，已是 running 的恢复 Run 直接复用。
func (s *defaultRunService) Start(ctx context.Context, id string) (*model.Run, error) {
	run, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if run.Status == model.RunStatusRunning {
		return run, nil
	}
	changed, err := s.store.TransitionStatus(ctx, id, []model.RunStatus{model.RunStatusPending}, model.RunStatusRunning)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	if !changed {
		return nil, s.statusConflict(ctx, id, "run cannot start")
	}
	started := *run
	started.Status = model.RunStatusRunning
	refreshed, err := s.Get(ctx, id)
	if err != nil {
		// 状态迁移已经成功；保留部分结果供上层执行器触发取消补偿，
		// 避免刷新失败把已占用 active 槽位的 Run 伪装成未启动。
		return &started, err
	}
	return refreshed, nil
}

// RecoverAfterRestart 在应用启动时收敛没有进程内执行句柄的遗留 Run。
func (s *defaultRunService) RecoverAfterRestart(ctx context.Context) (repository.RunRecoveryStats, error) {
	stats, err := s.store.RecoverStaleRuns(ctx)
	if err != nil {
		return repository.RunRecoveryStats{}, normalizeRunError(err)
	}
	return stats, nil
}

// RecoverExpiredExecutions 周期收敛过期执行租约，不扫描等待用户回答的 Run。
func (s *defaultRunService) RecoverExpiredExecutions(ctx context.Context) (repository.RunRecoveryStats, error) {
	store, ok := s.store.(expiredRunRecoveryStore)
	if !ok {
		// 兼容未实现轻量恢复接口的测试替身。
		return s.RecoverAfterRestart(ctx)
	}
	stats, err := store.RecoverExpiredRuns(ctx)
	if err != nil {
		return repository.RunRecoveryStats{}, normalizeRunError(err)
	}
	return stats, nil
}

// EnterWaitingInput 将 running Run 原子保存为可恢复等待状态。
func (s *defaultRunService) EnterWaitingInput(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage) (*model.Run, error) {
	if err := snapshot.ValidateWaitingInput(); err != nil {
		return nil, apperr.FailedPrecondition(fmt.Sprintf("invalid waiting input snapshot: %v", err))
	}
	run, err := s.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.Status != model.RunStatusRunning {
		return nil, runStatusConflict(run, "run is not running")
	}
	if snapshot.SnapshotRevision != run.SnapshotRevision+1 {
		return nil, apperr.Conflict("waiting input snapshot revision is stale")
	}
	if question == nil || question.ID != snapshot.WaitingCheckpoint.QuestionMessageID ||
		question.RunID != run.ID || question.SessionID != run.SessionID || question.Role != model.RoleAssistant {
		return nil, apperr.BadRequest("waiting question must belong to this run and match the snapshot")
	}
	if strings.TrimSpace(question.Content) == "" {
		return nil, apperr.BadRequest("waiting question content is required")
	}
	changed, err := s.store.EnterWaitingInput(ctx, runID, run.SnapshotRevision, snapshot, question)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	if !changed {
		return nil, s.statusConflict(ctx, runID, "waiting input checkpoint is stale")
	}
	// EnterWaitingInput 已原子写入快照和问题消息；刷新失败不能让执行器把
	// 已提交的可恢复检查点误判为持久化失败并取消 Run。
	waiting := *run
	waiting.Status = model.RunStatusWaitingInput
	waiting.ExecutionSnapshot = snapshot.Clone()
	waiting.SnapshotRevision = snapshot.SnapshotRevision
	waiting.WaitingMessageID = question.ID
	return &waiting, nil
}

// SaveWaitingInput 适配 RunExecutor，并保留领域服务对等待快照的完整校验。
func (s *defaultRunService) SaveWaitingInput(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage) error {
	_, err := s.EnterWaitingInput(ctx, runID, snapshot, question)
	return err
}

// ClaimExecution 原子领取跨实例执行权；生产仓储缺少租约能力时明确返回兼容错误。
func (s *defaultRunService) ClaimExecution(ctx context.Context, target model.ExecutionTarget, owner string, leaseTTL time.Duration) (*model.Run, bool, error) {
	leaseStore, ok := s.store.(executionLeaseStore)
	if !ok {
		return nil, false, ErrExecutionLeaseUnsupported
	}
	return leaseStore.ClaimExecution(ctx, target, owner, leaseTTL)
}

func (s *defaultRunService) RenewExecution(ctx context.Context, runID, owner string, fence int64, leaseTTL time.Duration) (bool, error) {
	leaseStore, ok := s.store.(executionLeaseStore)
	if !ok {
		return false, ErrExecutionLeaseUnsupported
	}
	return leaseStore.RenewExecution(ctx, runID, owner, fence, leaseTTL)
}

func (s *defaultRunService) ReleaseExecution(ctx context.Context, runID, owner string, fence int64) (bool, error) {
	leaseStore, ok := s.store.(executionLeaseStore)
	if !ok {
		return false, ErrExecutionLeaseUnsupported
	}
	return leaseStore.ReleaseExecution(ctx, runID, owner, fence)
}

func (s *defaultRunService) SaveWaitingInputWithLease(ctx context.Context, runID string, snapshot model.RunExecutionSnapshot, question *model.RunMessage, owner string, fence int64) error {
	leaseStore, ok := s.store.(executionLeaseStore)
	if !ok {
		return ErrExecutionLeaseUnsupported
	}
	changed, err := leaseStore.EnterWaitingInputWithLease(ctx, runID, snapshot.SnapshotRevision-1, snapshot, question, owner, fence)
	if err != nil {
		return normalizeRunError(err)
	}
	if !changed {
		return s.leaseWriteConflict(ctx, runID, owner, fence)
	}
	return nil
}

// leaseWriteConflict 区分另一个实例已接管和用户先一步取消。最终写入仍需数据库校验租约。
func (s *defaultRunService) leaseWriteConflict(ctx context.Context, runID, owner string, fence int64) error {
	run, err := s.Get(ctx, runID)
	if err != nil {
		return err
	}
	if run.Status == model.RunStatusCancelling && run.ExecutionOwner == owner && run.ExecutionFence == fence {
		return ErrExecutionCancelRequested
	}
	return ErrExecutionLeaseLost
}

// Finish 原子持久化终态、执行快照和可选的最终助手消息。
func (s *defaultRunService) Finish(ctx context.Context, runID string, result RunExecutionResult) error {
	return s.finish(ctx, runID, result, "", 0, false)
}

// FinishWithLease 仅允许当前 owner/fence 写入终态，防止旧实例迟到覆盖新执行器。
func (s *defaultRunService) FinishWithLease(ctx context.Context, runID string, result RunExecutionResult, owner string, fence int64) error {
	return s.finish(ctx, runID, result, owner, fence, true)
}

func (s *defaultRunService) finish(ctx context.Context, runID string, result RunExecutionResult, owner string, fence int64, requireLease bool) error {
	run, err := s.Get(ctx, runID)
	if err != nil {
		return err
	}
	var terminal repository.TerminalTransition
	switch result.Kind {
	case RunExecutionSucceeded:
		terminal = repository.TerminalTransition{Status: model.RunStatusSucceeded, Snapshot: result.Snapshot}
	case RunExecutionFailed:
		terminal = repository.TerminalTransition{Status: model.RunStatusFailed, Snapshot: result.Snapshot, ErrorCode: "execution_failed", ErrorMessage: errorMessage(result.Error)}
		switch {
		case errors.Is(result.Error, ErrRunBudgetExceeded):
			terminal.ErrorCode = "run_budget_exceeded"
		case llmcore.IsKind(result.Error, llmcore.KindTimeout), errors.Is(result.Error, context.DeadlineExceeded):
			terminal.ErrorCode = "llm_timeout"
		case errors.Is(result.Error, llmcore.ErrIncompleteStream):
			terminal.ErrorCode = "llm_stream_incomplete"
		case llmcore.IsKind(result.Error, llmcore.KindRateLimit):
			terminal.ErrorCode = "llm_rate_limited"
		case errors.Is(result.Error, ErrRunPersistence):
			terminal.ErrorCode = "persistence_failed"
		}
	case RunExecutionInterrupted:
		terminal = repository.TerminalTransition{Status: model.RunStatusInterrupted, Snapshot: result.Snapshot, ErrorCode: "executor_shutdown", ErrorMessage: errorMessage(result.Error)}
	case RunExecutionCancelled:
		terminal = repository.TerminalTransition{Status: model.RunStatusCancelled, Snapshot: result.Snapshot, ErrorCode: "cancelled", ErrorMessage: errorMessage(result.Error)}
	default:
		return apperr.BadRequest(fmt.Sprintf("unsupported terminal execution result %q", result.Kind))
	}
	if !run.Status.CanTransitionTo(terminal.Status) {
		if requireLease {
			if run.Status == model.RunStatusCancelling && run.ExecutionOwner == owner && run.ExecutionFence == fence {
				return ErrExecutionCancelRequested
			}
			return ErrExecutionLeaseLost
		}
		return runStatusConflict(run, "run cannot finish")
	}

	final := result.Message
	if final == nil && result.Text != "" {
		final = &model.RunMessage{
			ID: uuid.NewString(), SessionID: run.SessionID, RunID: run.ID,
			Role: model.RoleAssistant, Content: result.Text, CreatedAt: time.Now().UTC(),
		}
	}
	if final != nil {
		final = cloneRunMessage(final)
		if final.ID == "" {
			final.ID = uuid.NewString()
		}
		if final.SessionID == "" {
			final.SessionID = run.SessionID
		}
		if final.RunID == "" {
			final.RunID = run.ID
		}
		if final.Role == "" {
			final.Role = model.RoleAssistant
		}
		if final.CreatedAt.IsZero() {
			final.CreatedAt = time.Now().UTC()
		}
		if final.SessionID != run.SessionID || final.RunID != run.ID || final.Role != model.RoleAssistant {
			return apperr.BadRequest("final message must be an assistant message for this run")
		}
	}
	var changed bool
	if requireLease {
		leaseStore, ok := s.store.(executionLeaseStore)
		if !ok {
			return ErrExecutionLeaseUnsupported
		}
		changed, err = leaseStore.FinishTerminalWithLease(ctx, runID, terminal, final, owner, fence)
	} else {
		changed, err = s.store.FinishTerminal(ctx, runID, terminal, final)
	}
	if err != nil {
		if errors.Is(err, repository.ErrExecutionLeaseLost) {
			return err
		}
		return normalizeRunError(err)
	}
	if !changed {
		if requireLease && result.Kind != RunExecutionCancelled {
			return s.leaseWriteConflict(ctx, runID, owner, fence)
		}
		if requireLease {
			return ErrExecutionLeaseLost
		}
		return s.statusConflict(ctx, runID, "run terminal transition is stale")
	}
	return nil
}

func cloneRunMessage(message *model.RunMessage) *model.RunMessage {
	if message == nil {
		return nil
	}
	cloned := *message
	cloned.Attachments = append([]string(nil), message.Attachments...)
	return &cloned
}

func errorMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// SubmitInput 幂等提交回答，并返回重建后的稳定上下文。
func (s *defaultRunService) SubmitInput(ctx context.Context, runID string, input SubmitInputRequest) (*RunResume, error) {
	if strings.TrimSpace(input.IdempotencyKey) == "" || strings.TrimSpace(input.ReplyToMessageID) == "" {
		return nil, apperr.BadRequest("idempotency key and reply message id are required")
	}
	if len([]rune(input.IdempotencyKey)) > MaxIdempotencyKeyLength {
		return nil, apperr.BadRequest("idempotency key is too long")
	}
	if strings.TrimSpace(input.Content) == "" {
		return nil, apperr.BadRequest("content is required")
	}
	run, err := s.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	messages, err := s.store.ListMessages(ctx, runID)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	if existing := findMessageByIdempotency(messages, input.IdempotencyKey); existing != nil {
		if existing.RequestedModelID != llm.ModelIDFromContext(ctx) || !sameInputMessage(existing, run, input) {
			return nil, apperr.Conflict("idempotency key is already bound to different input")
		}
		// 回答可能在首次读取 Run 和查询消息之间提交，不能返回提交前的等待状态。
		current, err := s.Get(ctx, runID)
		if err != nil {
			return nil, err
		}
		return &RunResume{Run: current, AlreadyApplied: true}, nil
	}
	if run.Status != model.RunStatusWaitingInput {
		return nil, runStatusConflict(run, "run is not waiting for input")
	}
	if run.WaitingMessageID != input.ReplyToMessageID {
		return nil, apperr.Conflict("reply does not match the current waiting question")
	}
	initial, question, err := findResumeMessages(messages, run.WaitingMessageID)
	if err != nil {
		return nil, apperr.FailedPrecondition(err.Error())
	}
	answer := &model.RunMessage{
		RequestedModelID: llm.ModelIDFromContext(ctx),
		ID:               uuid.NewString(),
		SessionID:        run.SessionID,
		RunID:            run.ID,
		IdempotencyKey:   input.IdempotencyKey,
		ReplyToMessageID: input.ReplyToMessageID,
		Role:             model.RoleUser,
		Content:          input.Content,
		Attachments:      append([]string(nil), input.Attachments...),
		CreatedAt:        time.Now().UTC(),
	}
	contextMessages, err := BuildResumeMessages(*initial, run.ExecutionSnapshot, *question, *answer, messages...)
	if err != nil {
		return nil, apperr.FailedPrecondition(fmt.Sprintf("cannot rebuild run context: %v", err))
	}
	resumeResult, err := s.store.ResumeWaitingInput(ctx, runID, run.SnapshotRevision, answer)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	if resumeResult.Outcome == repository.ResumeWaitingInputNoChange {
		return nil, s.statusConflict(ctx, runID, "waiting input revision is stale")
	}
	if resumeResult.Outcome == repository.ResumeWaitingInputAlreadyApplied {
		if resumeResult.Run == nil {
			return nil, apperr.ToInternal(apperr.Internal("idempotent input result is missing run"))
		}
		return &RunResume{Run: resumeResult.Run, AlreadyApplied: true}, nil
	}
	// ResumeWaitingInput 已在同一事务内将 waiting_input 变为 running；再次查询
	// 只会引入一个“提交成功但刷新失败”的孤儿运行窗口，迁移结果本身已足够构造响应。
	resumed := *run
	resumed.Status = model.RunStatusRunning
	resumed.WaitingMessageID = ""
	resumed.ExecutionSnapshot = run.ExecutionSnapshot.Clone()
	return &RunResume{Run: &resumed, Messages: contextMessages, StartExecution: true}, nil
}

func findMessageByIdempotency(messages []*model.RunMessage, key string) *model.RunMessage {
	for _, message := range messages {
		if message != nil && message.IdempotencyKey == key {
			return message
		}
	}
	return nil
}

func sameInputMessage(existing *model.RunMessage, run *model.Run, input SubmitInputRequest) bool {
	return existing.RunID == run.ID && existing.SessionID == run.SessionID &&
		existing.Role == model.RoleUser && existing.ReplyToMessageID == input.ReplyToMessageID &&
		existing.Content == input.Content && sameStrings(existing.Attachments, input.Attachments)
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func findResumeMessages(messages []*model.RunMessage, questionID string) (*model.RunMessage, *model.RunMessage, error) {
	var initial, question *model.RunMessage
	for _, message := range messages {
		if message == nil {
			continue
		}
		if initial == nil && message.Role == model.RoleUser && message.ReplyToMessageID == "" {
			initial = message
		}
		if message.ID == questionID {
			question = message
		}
	}
	if initial == nil || question == nil || question.Role != model.RoleAssistant {
		return nil, nil, fmt.Errorf("waiting input messages are incomplete")
	}
	return initial, question, nil
}

// RequestCancel 将可取消状态先迁移为 cancelling；4A 才负责通知进程内执行句柄。
func (s *defaultRunService) RequestCancel(ctx context.Context, id string) (*model.Run, error) {
	run, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	changed, err := s.store.TransitionStatus(ctx, id, []model.RunStatus{
		model.RunStatusPending, model.RunStatusRunning, model.RunStatusWaitingInput,
	}, model.RunStatusCancelling)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	if changed {
		// 条件更新已提交 cancelling。此时再读一次数据库，拿到可能在迁移前
		// 刚被其他实例领取的 owner/lease，避免当前实例把远端正在执行的 Run
		// 过早收敛成 cancelled。刷新失败时仍返回本地已知状态，不能阻止取消
		// 请求继续通知本地句柄。
		if current, refreshErr := s.Get(ctx, id); refreshErr == nil && current != nil {
			return current, nil
		}
		cancelling := *run
		cancelling.Status = model.RunStatusCancelling
		cancelling.ExecutionSnapshot = run.ExecutionSnapshot.Clone()
		return &cancelling, nil
	}
	current, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.Status == model.RunStatusCancelling || current.Status == model.RunStatusCancelled {
		return current, nil
	}
	return nil, runStatusConflict(current, "run cannot be cancelled")
}

// ReconcileCancelling 在没有执行句柄或进程重启后幂等收敛取消状态。
func (s *defaultRunService) ReconcileCancelling(ctx context.Context, id string) (*model.Run, error) {
	run, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if run.Status == model.RunStatusCancelled {
		return run, nil
	}
	if run.Status != model.RunStatusCancelling {
		return nil, runStatusConflict(run, "run is not cancelling")
	}
	changed, err := s.store.TransitionStatus(ctx, id, []model.RunStatus{model.RunStatusCancelling}, model.RunStatusCancelled)
	if err != nil {
		return nil, normalizeRunError(err)
	}
	if !changed {
		current, getErr := s.Get(ctx, id)
		if getErr != nil {
			return nil, getErr
		}
		// 当前租约仍有效时，保留 cancelling，等待持有者带 fence 写入终态。
		if current.Status == model.RunStatusCancelled || current.Status == model.RunStatusCancelling {
			return current, nil
		}
		return nil, runStatusConflict(current, "cancelling reconciliation lost the state race")
	}
	// 条件更新已提交 cancelled；避免将成功收敛误报为一次刷新读取失败。
	cancelled := *run
	cancelled.Status = model.RunStatusCancelled
	cancelled.ExecutionOwner = ""
	cancelled.ExecutionLeaseUntil = nil
	cancelled.ExecutionSnapshot = run.ExecutionSnapshot.Clone()
	return &cancelled, nil
}

func (s *defaultRunService) statusConflict(ctx context.Context, id, message string) error {
	run, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	return runStatusConflict(run, message)
}

func runStatusConflict(run *model.Run, message string) *apperr.Error {
	return apperr.Conflict(fmt.Sprintf("%s: status=%s", message, run.Status))
}

func normalizeRunError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, repository.ErrActiveRunExists) {
		return apperr.Conflict("session already has an active run")
	}
	var appError *apperr.Error
	if errors.As(err, &appError) {
		return err
	}
	return apperr.ToInternal(err)
}
