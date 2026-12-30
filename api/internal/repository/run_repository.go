package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/Huang131/go-manus/api/internal/apperr"
	"github.com/Huang131/go-manus/api/internal/infrastructure"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/bytedance/sonic"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrActiveRunExists 表示该 Session 已有 pending/running/waiting_input/cancelling Run。
var ErrActiveRunExists = errors.New("session already has an active run")

// RunRecoveryStats 记录进程重启时收敛的遗留 Run 数量。
type RunRecoveryStats struct {
	Interrupted         int
	Cancelled           int
	InvalidWaitingInput int
}

// ErrExecutionLeaseLost 表示执行器已不再持有该 Run 的有效租约。
var ErrExecutionLeaseLost = errors.New("run execution lease lost")

// ErrExecutionCancelRequested 表示当前 lease owner 仍有效，但另一个实例已持久化取消请求。
var ErrExecutionCancelRequested = errors.New("run execution cancellation requested")

// ResumeWaitingInputOutcome 区分本次恢复、幂等重复和未发生状态迁移。
//
// 仅 ResumeWaitingInputResumed 可以触发新的执行协程；AlreadyApplied 说明
// 相同回答已由并发请求持久化，调用方只能返回已应用结果。
type ResumeWaitingInputOutcome uint8

const (
	ResumeWaitingInputNoChange ResumeWaitingInputOutcome = iota
	ResumeWaitingInputResumed
	ResumeWaitingInputAlreadyApplied
)

// ResumeWaitingInputResult 是恢复事务的提交结果。
//
// 幂等命中时 Run 是事务内读取到的当前事实，避免调用方在并发推进后向客户端
// 返回过期的 waiting_input 状态。首次恢复不需要重复读取，Run 保持 nil。
type ResumeWaitingInputResult struct {
	Outcome ResumeWaitingInputOutcome
	Run     *model.Run
}

// RunRepository 按 Run 聚合持久化执行事实与长期消息。
//
// 它只负责事务、约束和条件更新；不启动 Engine、不发布 Redis 事件，也不维护 Session 摘要。
type RunRepository interface {
	CreateWithInitialMessage(ctx context.Context, run *model.Run, initial *model.RunMessage) (created *model.Run, inserted bool, err error)
	GetByID(ctx context.Context, id string) (*model.Run, error)
	FindBySessionAndIdempotencyKey(ctx context.Context, sessionID, idempotencyKey string) (*model.Run, error)
	GetActiveBySessionID(ctx context.Context, sessionID string) (*model.Run, error)
	ListBySessionID(ctx context.Context, sessionID string, limit, offset int) ([]*model.Run, int, error)
	ListMessages(ctx context.Context, runID string) ([]*model.RunMessage, error)
	ListMessagesByRunIDs(ctx context.Context, runIDs []string) (map[string][]*model.RunMessage, error)
	TransitionStatus(ctx context.Context, id string, from []model.RunStatus, to model.RunStatus) (bool, error)
	EnterWaitingInput(ctx context.Context, runID string, expectedRevision int, snapshot model.RunExecutionSnapshot, question *model.RunMessage) (bool, error)
	ResumeWaitingInput(ctx context.Context, runID string, expectedRevision int, answer *model.RunMessage) (ResumeWaitingInputResult, error)
	FinishTerminal(ctx context.Context, runID string, terminal TerminalTransition, final *model.RunMessage) (bool, error)
	RecoverStaleRuns(ctx context.Context) (RunRecoveryStats, error)
	WithTx(ctx context.Context, fn func(repo RunRepository) error) error
}

// ExecutionLeaseRepository 是跨实例执行器使用的可选租约能力。
// 单独定义接口，保持只需要持久化生命周期的测试替身无需实现租约细节。
type ExecutionLeaseRepository interface {
	ClaimExecution(ctx context.Context, target model.ExecutionTarget, owner string, leaseTTL time.Duration) (*model.Run, bool, error)
	RenewExecution(ctx context.Context, runID, owner string, fence int64, leaseTTL time.Duration) (bool, error)
	ReleaseExecution(ctx context.Context, runID, owner string, fence int64) (bool, error)
	EnterWaitingInputWithLease(ctx context.Context, runID string, expectedRevision int, snapshot model.RunExecutionSnapshot, question *model.RunMessage, owner string, fence int64) (bool, error)
	FinishTerminalWithLease(ctx context.Context, runID string, terminal TerminalTransition, final *model.RunMessage, owner string, fence int64) (bool, error)
}

// ExpiredRunRecoveryRepository 只处理已失去有效租约的执行，不检查 waiting_input 快照。
// 周期扫描使用它，避免频繁锁住正在等待用户回答的 Run。
type ExpiredRunRecoveryRepository interface {
	RecoverExpiredRuns(ctx context.Context) (RunRecoveryStats, error)
}

// TerminalTransition 描述一次终态收敛的完整写入内容。
// 状态、错误信息与最终消息必须在一个事务内提交，避免出现终态无回复或回复无终态。
type TerminalTransition struct {
	Status       model.RunStatus
	Snapshot     model.RunExecutionSnapshot
	ErrorCode    string
	ErrorMessage string
}

// PostgresRunRepository 是 RunRepository 的 PostgreSQL 实现。
type PostgresRunRepository struct {
	db *infrastructure.Postgres
	tx pgx.Tx
}

// NewRunRepository 创建 Run 聚合仓储。
func NewRunRepository(db *infrastructure.Postgres) RunRepository {
	return &PostgresRunRepository{db: db}
}

func (r *PostgresRunRepository) queryer() queryer {
	return newQueryer(r.db, r.tx)
}

const runColumns = `id, session_id, status, idempotency_key, settings_snapshot, prompt_hash,
	execution_snapshot, snapshot_revision, waiting_message_id, error_code, error_message,
	started_at, finished_at, execution_owner, execution_lease_until, execution_fence, created_at, updated_at`

const runMessageColumns = `id, session_id, run_id, idempotency_key, reply_to_message_id, role, content, attachments, created_at, requested_model_id`

// CreateWithInitialMessage 原子创建 pending Run 和首条用户输入。
//
// 同一个 session_id + idempotency_key 的客户端重试返回首个已创建的 Run，
// 不重复写入初始消息。其他唯一约束冲突（例如同一 Session 已有活跃 Run）照常返回错误。
func (r *PostgresRunRepository) CreateWithInitialMessage(ctx context.Context, run *model.Run, initial *model.RunMessage) (created *model.Run, inserted bool, err error) {
	if err := validateNewRun(run, initial); err != nil {
		return nil, false, err
	}
	err = r.WithTx(ctx, func(repo RunRepository) error {
		bound := repo.(*PostgresRunRepository)
		// Session 删除和 Run 创建必须争抢同一把 sessions 行锁。
		// 这样删除事务要么先看到新 Run 并返回冲突，要么创建事务看到已删除会话并失败，
		// 避免“先校验会话、后写 Run”之间出现孤儿执行。
		if err := bound.lockActiveSession(ctx, run.SessionID); err != nil {
			return err
		}
		if err := bound.insertRun(ctx, run); err != nil {
			return fmt.Errorf("insert run: %w", err)
		}
		if err := bound.insertMessage(ctx, initial); err != nil {
			return fmt.Errorf("insert initial message: %w", err)
		}
		return nil
	})
	if err == nil {
		return run, true, nil
	}
	if !isUniqueConstraint(err, "uq_runs_session_idempotency") {
		if isUniqueConstraint(err, "idx_runs_one_active_per_session") {
			return nil, false, ErrActiveRunExists
		}
		return nil, false, err
	}

	existing, lookupErr := r.FindBySessionAndIdempotencyKey(ctx, run.SessionID, run.IdempotencyKey)
	if lookupErr != nil {
		return nil, false, lookupErr
	}
	if existing == nil {
		return nil, false, fmt.Errorf("load idempotent run after unique constraint: %w", err)
	}
	return existing, false, nil
}

func (r *PostgresRunRepository) lockActiveSession(ctx context.Context, sessionID string) error {
	var id string
	err := r.queryer().QueryRow(ctx, `
		SELECT id FROM sessions
		WHERE id = $1 AND deleted_at IS NULL
		FOR UPDATE
	`, sessionID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.NotFound("session not found")
	}
	return err
}

func isUniqueConstraint(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}

func validateNewRun(run *model.Run, initial *model.RunMessage) error {
	if run == nil || initial == nil {
		return fmt.Errorf("run and initial message are required")
	}
	if run.ID == "" || run.SessionID == "" || run.IdempotencyKey == "" {
		return fmt.Errorf("run id, session id and idempotency key are required")
	}
	if run.Status != model.RunStatusPending {
		return fmt.Errorf("new run status must be %q", model.RunStatusPending)
	}
	if run.PromptHash == "" {
		return fmt.Errorf("prompt hash is required")
	}
	if err := run.SettingsSnapshot.Validate(); err != nil {
		return fmt.Errorf("validate settings snapshot: %w", err)
	}
	if initial.ID == "" || initial.RunID != run.ID || initial.SessionID != run.SessionID {
		return fmt.Errorf("initial message must belong to the created run and session")
	}
	if initial.IdempotencyKey != run.IdempotencyKey {
		return fmt.Errorf("initial message must reuse run idempotency key")
	}
	if initial.Role != model.RoleUser {
		return fmt.Errorf("initial message role must be %q", model.RoleUser)
	}
	return nil
}

func (r *PostgresRunRepository) insertRun(ctx context.Context, run *model.Run) error {
	settingsJSON, err := sonic.Marshal(run.SettingsSnapshot)
	if err != nil {
		return fmt.Errorf("encode settings snapshot: %w", err)
	}
	snapshotJSON, err := sonic.Marshal(run.ExecutionSnapshot)
	if err != nil {
		return fmt.Errorf("encode execution snapshot: %w", err)
	}
	_, err = r.queryer().Exec(ctx, `
		INSERT INTO runs (id, session_id, status, idempotency_key, settings_snapshot, prompt_hash,
			execution_snapshot, snapshot_revision, waiting_message_id, error_code, error_message,
			started_at, finished_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''), NULLIF($10, ''), NULLIF($11, ''), $12, $13, $14, $15)
	`, run.ID, run.SessionID, run.Status, run.IdempotencyKey, settingsJSON, run.PromptHash,
		snapshotJSON, run.SnapshotRevision, run.WaitingMessageID, run.ErrorCode, run.ErrorMessage,
		run.StartedAt, run.FinishedAt, run.CreatedAt, run.UpdatedAt,
	)
	return err
}

func (r *PostgresRunRepository) insertMessage(ctx context.Context, message *model.RunMessage) error {
	if err := validateMessage(message); err != nil {
		return err
	}
	attachments, err := sonic.Marshal(message.Attachments)
	if err != nil {
		return fmt.Errorf("encode message attachments: %w", err)
	}
	_, err = r.queryer().Exec(ctx, `
		INSERT INTO messages (id, session_id, run_id, idempotency_key, reply_to_message_id, role, content, attachments, created_at, requested_model_id)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7, $8, $9, $10)
	`, message.ID, message.SessionID, message.RunID, message.IdempotencyKey, message.ReplyToMessageID,
		message.Role, message.Content, attachments, message.CreatedAt, message.RequestedModelID,
	)
	return err
}

func validateMessage(message *model.RunMessage) error {
	if message == nil {
		return fmt.Errorf("message is required")
	}
	if message.ID == "" || message.SessionID == "" || message.RunID == "" {
		return fmt.Errorf("message id, session id and run id are required")
	}
	if message.Role != model.RoleUser && message.Role != model.RoleAssistant {
		return fmt.Errorf("unsupported persistent message role %q", message.Role)
	}
	return nil
}

// GetByID 返回 Run；未找到时返回 (nil, nil)，与 SessionRepository 保持一致。
func (r *PostgresRunRepository) GetByID(ctx context.Context, id string) (*model.Run, error) {
	run, err := scanRun(r.queryer().QueryRow(ctx, `SELECT `+runColumns+` FROM runs WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return run, nil
}

// GetActiveBySessionID 返回会话当前唯一活跃 Run；无活跃 Run 时返回 nil,nil。
func (r *PostgresRunRepository) GetActiveBySessionID(ctx context.Context, sessionID string) (*model.Run, error) {
	run, err := scanRun(r.queryer().QueryRow(ctx, `
		SELECT `+runColumns+` FROM runs
		WHERE session_id = $1 AND status IN ('pending', 'running', 'waiting_input', 'cancelling')
		ORDER BY created_at DESC, id DESC LIMIT 1
	`, sessionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return run, nil
}

// ListBySessionID 按创建时间倒序读取会话历史 Run，并返回总数供 UI 分页。
func (r *PostgresRunRepository) ListBySessionID(ctx context.Context, sessionID string, limit, offset int) ([]*model.Run, int, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := r.queryer().QueryRow(ctx, `SELECT COUNT(*) FROM runs WHERE session_id = $1`, sessionID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := r.queryer().Query(ctx, `
		SELECT `+runColumns+` FROM runs
		WHERE session_id = $1
		ORDER BY created_at DESC, id DESC
		LIMIT $2 OFFSET $3
	`, sessionID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	runs, err := collectRows(rows, scanRun)
	if err != nil {
		return nil, 0, err
	}
	return runs, total, nil
}

// FindBySessionAndIdempotencyKey 返回同一客户端创建请求已持久化的 Run；未找到时返回 nil。
func (r *PostgresRunRepository) FindBySessionAndIdempotencyKey(ctx context.Context, sessionID, idempotencyKey string) (*model.Run, error) {
	run, err := scanRun(r.queryer().QueryRow(ctx, `
		SELECT `+runColumns+`
		FROM runs
		WHERE session_id = $1 AND idempotency_key = $2
	`, sessionID, idempotencyKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return run, nil
}

func scanRun(s rowScanner) (*model.Run, error) {
	var run model.Run
	var settingsJSON, snapshotJSON []byte
	var waitingMessageID, errorCode, errorMessage sql.NullString
	var startedAt, finishedAt, executionLeaseUntil sql.NullTime
	var executionOwner sql.NullString
	if err := s.Scan(
		&run.ID, &run.SessionID, &run.Status, &run.IdempotencyKey, &settingsJSON, &run.PromptHash,
		&snapshotJSON, &run.SnapshotRevision, &waitingMessageID, &errorCode, &errorMessage,
		&startedAt, &finishedAt, &executionOwner, &executionLeaseUntil, &run.ExecutionFence, &run.CreatedAt, &run.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if err := sonic.Unmarshal(settingsJSON, &run.SettingsSnapshot); err != nil {
		return nil, fmt.Errorf("decode settings snapshot: %w", err)
	}
	if err := sonic.Unmarshal(snapshotJSON, &run.ExecutionSnapshot); err != nil {
		return nil, fmt.Errorf("decode execution snapshot: %w", err)
	}
	if waitingMessageID.Valid {
		run.WaitingMessageID = waitingMessageID.String
	}
	if errorCode.Valid {
		run.ErrorCode = errorCode.String
	}
	if errorMessage.Valid {
		run.ErrorMessage = errorMessage.String
	}
	if startedAt.Valid {
		run.StartedAt = &startedAt.Time
	}
	if finishedAt.Valid {
		run.FinishedAt = &finishedAt.Time
	}
	if executionOwner.Valid {
		run.ExecutionOwner = executionOwner.String
	}
	if executionLeaseUntil.Valid {
		run.ExecutionLeaseUntil = &executionLeaseUntil.Time
	}
	return &run, nil
}

// ListMessages 按稳定的创建时间和 ID 顺序读取 Run 消息。
func (r *PostgresRunRepository) ListMessages(ctx context.Context, runID string) ([]*model.RunMessage, error) {
	rows, err := r.queryer().Query(ctx, `
		SELECT `+runMessageColumns+`
		FROM messages
		WHERE run_id = $1
		ORDER BY created_at ASC, id ASC
	`, runID)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanRunMessage)
}

// ListMessagesByRunIDs 一次读取多个 Run 的消息，供会话历史分页避免 N+1 查询。
// 返回结果会为每个有效 Run ID 初始化空切片，调用方无需区分“无消息”和“未查询”。
func (r *PostgresRunRepository) ListMessagesByRunIDs(ctx context.Context, runIDs []string) (map[string][]*model.RunMessage, error) {
	messagesByRunID := make(map[string][]*model.RunMessage, len(runIDs))
	ids := make([]string, 0, len(runIDs))
	seen := make(map[string]struct{}, len(runIDs))
	for _, runID := range runIDs {
		if runID == "" {
			continue
		}
		if _, exists := seen[runID]; exists {
			continue
		}
		seen[runID] = struct{}{}
		ids = append(ids, runID)
		messagesByRunID[runID] = []*model.RunMessage{}
	}
	if len(ids) == 0 {
		return messagesByRunID, nil
	}
	rows, err := r.queryer().Query(ctx, `
		SELECT `+runMessageColumns+`
		FROM messages
		WHERE run_id = ANY($1)
		ORDER BY run_id ASC, created_at ASC, id ASC
	`, ids)
	if err != nil {
		return nil, err
	}
	messages, err := collectRows(rows, scanRunMessage)
	if err != nil {
		return nil, err
	}
	for _, message := range messages {
		messagesByRunID[message.RunID] = append(messagesByRunID[message.RunID], message)
	}
	return messagesByRunID, nil
}

func scanRunMessage(s rowScanner) (*model.RunMessage, error) {
	var message model.RunMessage
	var idempotencyKey, replyToMessageID sql.NullString
	var attachments []byte
	if err := s.Scan(
		&message.ID, &message.SessionID, &message.RunID, &idempotencyKey, &replyToMessageID,
		&message.Role, &message.Content, &attachments, &message.CreatedAt, &message.RequestedModelID,
	); err != nil {
		return nil, err
	}
	if err := sonic.Unmarshal(attachments, &message.Attachments); err != nil {
		return nil, fmt.Errorf("decode message attachments: %w", err)
	}
	if idempotencyKey.Valid {
		message.IdempotencyKey = idempotencyKey.String
	}
	if replyToMessageID.Valid {
		message.ReplyToMessageID = replyToMessageID.String
	}
	return &message, nil
}

// TransitionStatus 使用状态条件更新，避免迟到写入覆盖新的状态。
func (r *PostgresRunRepository) TransitionStatus(ctx context.Context, id string, from []model.RunStatus, to model.RunStatus) (bool, error) {
	if len(from) == 0 {
		return false, fmt.Errorf("source statuses are required")
	}
	for _, source := range from {
		if !source.CanTransitionTo(to) {
			return false, fmt.Errorf("invalid run transition %q -> %q", source, to)
		}
	}
	statuses := make([]string, len(from))
	for i, status := range from {
		statuses[i] = string(status)
	}
	// 无执行句柄的取消只能清理无主或已过期的 Run。租约校验与状态迁移
	// 由同一条 SQL 完成，防止用本机旧句柄或时钟覆盖仍在运行的新持有者。
	tag, err := r.queryer().Exec(ctx, `
		UPDATE runs
		SET status = $3::varchar,
			execution_owner = CASE WHEN $3::varchar = 'cancelled' THEN NULL ELSE execution_owner END,
			execution_lease_until = CASE WHEN $3::varchar = 'cancelled' THEN NULL ELSE execution_lease_until END,
			waiting_message_id = CASE WHEN $3::varchar = 'waiting_input' THEN waiting_message_id ELSE NULL END,
			started_at = CASE WHEN $3::varchar = 'running' AND started_at IS NULL THEN CURRENT_TIMESTAMP(0) ELSE started_at END,
			finished_at = CASE WHEN $3::varchar IN ('succeeded', 'failed', 'cancelled', 'interrupted') THEN CURRENT_TIMESTAMP(0) ELSE finished_at END,
			updated_at = CURRENT_TIMESTAMP(0)
		WHERE id = $1 AND status = ANY($2)
		  AND ($3::varchar <> 'cancelled' OR execution_lease_until IS NULL OR execution_lease_until <= CURRENT_TIMESTAMP(6))
	`, id, statuses, to)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ClaimExecution 原子领取一次 Run 的执行权。
// pending Run 会在领取时迁移为 running；running Run 只有在租约缺失或已过期时才能被接管。
func (r *PostgresRunRepository) ClaimExecution(ctx context.Context, target model.ExecutionTarget, owner string, leaseTTL time.Duration) (*model.Run, bool, error) {
	if strings.TrimSpace(target.RunID) == "" || strings.TrimSpace(owner) == "" {
		return nil, false, fmt.Errorf("run id and execution owner are required")
	}
	if leaseTTL <= 0 {
		return nil, false, fmt.Errorf("execution lease TTL must be positive")
	}
	run, err := scanRun(r.queryer().QueryRow(ctx, `
		UPDATE runs
		SET status = CASE WHEN status = 'pending' THEN 'running' ELSE status END,
			execution_owner = $2,
			execution_lease_until = CURRENT_TIMESTAMP(6) + $3::interval,
			execution_fence = execution_fence + 1,
			started_at = CASE WHEN status = 'pending' AND started_at IS NULL THEN CURRENT_TIMESTAMP(0) ELSE started_at END,
			updated_at = CURRENT_TIMESTAMP(0)
		WHERE id = $1 AND status = $4 AND snapshot_revision = $5 AND execution_fence = $6
		  AND (
			status = 'pending'
			OR (status = 'running' AND (execution_lease_until IS NULL OR execution_lease_until <= CURRENT_TIMESTAMP(6)))
		  )
		RETURNING `+runColumns+`
	`, target.RunID, owner, leaseTTL.String(), target.Status, target.SnapshotRevision, target.Fence))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return run, true, nil
}

// RenewExecution 仅允许当前 owner 和 fence 延长尚未失效的租约。
func (r *PostgresRunRepository) RenewExecution(ctx context.Context, runID, owner string, fence int64, leaseTTL time.Duration) (bool, error) {
	if leaseTTL <= 0 {
		return false, fmt.Errorf("execution lease TTL must be positive")
	}
	var status model.RunStatus
	err := r.queryer().QueryRow(ctx, `
		UPDATE runs
		SET execution_lease_until = CURRENT_TIMESTAMP(6) + $4::interval,
			updated_at = CURRENT_TIMESTAMP(0)
		WHERE id = $1 AND execution_owner = $2 AND execution_fence = $3
		  AND status IN ('running', 'cancelling') AND execution_lease_until > CURRENT_TIMESTAMP(6)
		RETURNING status
	`, runID, owner, fence, leaseTTL.String()).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status == model.RunStatusCancelling {
		return false, ErrExecutionCancelRequested
	}
	return true, nil
}

// ReleaseExecution 释放当前执行器持有的租约，避免 waiting_input 或终态继续占用执行权。
func (r *PostgresRunRepository) ReleaseExecution(ctx context.Context, runID, owner string, fence int64) (bool, error) {
	tag, err := r.queryer().Exec(ctx, `
		UPDATE runs
		SET execution_owner = NULL, execution_lease_until = NULL, updated_at = CURRENT_TIMESTAMP(0)
		WHERE id = $1 AND execution_owner = $2 AND execution_fence = $3
	`, runID, owner, fence)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// RecoverStaleRuns 在应用启动时收敛遗留任务，并校验等待快照。
func (r *PostgresRunRepository) RecoverStaleRuns(ctx context.Context) (RunRecoveryStats, error) {
	return r.recoverStaleRuns(ctx, true)
}

// RecoverExpiredRuns 只回收失去有效租约的活跃 Run，供周期扫描调用。
func (r *PostgresRunRepository) RecoverExpiredRuns(ctx context.Context) (RunRecoveryStats, error) {
	return r.recoverStaleRuns(ctx, false)
}

func (r *PostgresRunRepository) recoverStaleRuns(ctx context.Context, validateWaitingInput bool) (RunRecoveryStats, error) {
	recoveryCode := "process_restarted"
	recoveryMessage := "execution interrupted by process restart"
	if !validateWaitingInput {
		recoveryCode = "execution_lease_expired"
		recoveryMessage = "execution lease expired without an active owner"
	}
	var stats RunRecoveryStats
	err := r.WithTx(ctx, func(repo RunRepository) error {
		bound := repo.(*PostgresRunRepository)
		interrupted, err := bound.queryer().Exec(ctx, `
			UPDATE runs
			SET status = 'interrupted',
				execution_owner = NULL,
				execution_lease_until = NULL,
				error_code = $1,
				error_message = $2,
				finished_at = CURRENT_TIMESTAMP(0),
				updated_at = CURRENT_TIMESTAMP(0)
			WHERE status IN ('pending', 'running')
			  AND (execution_lease_until IS NULL OR execution_lease_until <= CURRENT_TIMESTAMP(6))
			  AND (
				(status = 'pending' AND created_at <= CURRENT_TIMESTAMP(6) - INTERVAL '30 seconds')
				OR (status = 'running' AND updated_at <= CURRENT_TIMESTAMP(6) - INTERVAL '30 seconds')
			  )
		`, recoveryCode, recoveryMessage)
		if err != nil {
			return err
		}
		stats.Interrupted = int(interrupted.RowsAffected())

		cancelled, err := bound.queryer().Exec(ctx, `
			UPDATE runs
			SET status = 'cancelled',
				execution_owner = NULL,
				execution_lease_until = NULL,
				error_code = $1,
				error_message = $2,
				finished_at = CURRENT_TIMESTAMP(0),
				updated_at = CURRENT_TIMESTAMP(0)
			WHERE status = 'cancelling'
			  AND (execution_lease_until IS NULL OR execution_lease_until <= CURRENT_TIMESTAMP(6))
		`, recoveryCode, recoveryMessage)
		if err != nil {
			return err
		}
		stats.Cancelled = int(cancelled.RowsAffected())

		if validateWaitingInput {
			invalidWaiting, err := bound.recoverInvalidWaitingRuns(ctx)
			if err != nil {
				return err
			}
			stats.InvalidWaitingInput = invalidWaiting
			stats.Interrupted += invalidWaiting
		}
		return nil
	})
	if err != nil {
		return RunRecoveryStats{}, err
	}
	return stats, err
}

type persistedWaitingRun struct {
	id               string
	sessionID        string
	snapshotRevision int
	snapshotJSON     []byte
	waitingMessageID sql.NullString
	messageID        sql.NullString
	messageSessionID sql.NullString
	messageRunID     sql.NullString
	messageRole      sql.NullString
	messageContent   sql.NullString
}

// recoverInvalidWaitingRuns 将无法重建执行上下文的 waiting_input Run 收敛为 interrupted。
// 校验在同一事务中完成，避免启动扫描期间留下一个既不可恢复又占用 active 槽位的孤儿 Run。
func (r *PostgresRunRepository) recoverInvalidWaitingRuns(ctx context.Context) (int, error) {
	rows, err := r.queryer().Query(ctx, `
		SELECT r.id, r.session_id, r.snapshot_revision, r.execution_snapshot, r.waiting_message_id,
		       m.id, m.session_id, m.run_id, m.role, m.content
		FROM runs r
		LEFT JOIN messages m ON m.id = r.waiting_message_id
		WHERE r.status = 'waiting_input'
		FOR UPDATE OF r
	`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	invalid := make([]string, 0)
	for rows.Next() {
		var run persistedWaitingRun
		if err := rows.Scan(
			&run.id, &run.sessionID, &run.snapshotRevision, &run.snapshotJSON, &run.waitingMessageID,
			&run.messageID, &run.messageSessionID, &run.messageRunID, &run.messageRole, &run.messageContent,
		); err != nil {
			return 0, err
		}
		if err := validatePersistedWaitingRun(run); err != nil {
			invalid = append(invalid, run.id)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	if len(invalid) == 0 {
		return 0, nil
	}
	result, err := r.queryer().Exec(ctx, `
			UPDATE runs
			SET status = 'interrupted',
				execution_owner = NULL,
				execution_lease_until = NULL,
				error_code = 'invalid_waiting_input_snapshot',
				error_message = 'waiting input snapshot is invalid and cannot be resumed after process restart',
				waiting_message_id = NULL,
				finished_at = CURRENT_TIMESTAMP(0),
				updated_at = CURRENT_TIMESTAMP(0)
			WHERE id = ANY($1) AND status = 'waiting_input'
		`, invalid)
	if err != nil {
		return 0, err
	}
	return int(result.RowsAffected()), nil
}

func validatePersistedWaitingRun(run persistedWaitingRun) error {
	if !run.waitingMessageID.Valid || run.waitingMessageID.String == "" {
		return fmt.Errorf("waiting_message_id is required")
	}
	var snapshot model.RunExecutionSnapshot
	if err := sonic.Unmarshal(run.snapshotJSON, &snapshot); err != nil {
		return fmt.Errorf("decode execution snapshot: %w", err)
	}
	if err := snapshot.ValidateWaitingInput(); err != nil {
		return err
	}
	if snapshot.SnapshotRevision != run.snapshotRevision {
		return fmt.Errorf("snapshot revision %d does not match persisted revision %d", snapshot.SnapshotRevision, run.snapshotRevision)
	}
	if snapshot.WaitingCheckpoint.QuestionMessageID != run.waitingMessageID.String {
		return fmt.Errorf("snapshot question does not match waiting_message_id")
	}
	if !run.messageID.Valid || run.messageID.String != run.waitingMessageID.String {
		return fmt.Errorf("waiting question message is missing")
	}
	if !run.messageSessionID.Valid || run.messageSessionID.String != run.sessionID {
		return fmt.Errorf("waiting question session does not match run")
	}
	if !run.messageRunID.Valid || run.messageRunID.String != run.id {
		return fmt.Errorf("waiting question run does not match run")
	}
	if !run.messageRole.Valid || model.MessageRole(run.messageRole.String) != model.RoleAssistant {
		return fmt.Errorf("waiting question must be an assistant message")
	}
	if !run.messageContent.Valid || strings.TrimSpace(run.messageContent.String) == "" {
		return fmt.Errorf("waiting question content is required")
	}
	return nil
}

// EnterWaitingInput 原子持久化可恢复快照、问题消息和 waiting_input 状态。
func (r *PostgresRunRepository) EnterWaitingInput(ctx context.Context, runID string, expectedRevision int, snapshot model.RunExecutionSnapshot, question *model.RunMessage) (bool, error) {
	return r.enterWaitingInput(ctx, runID, expectedRevision, snapshot, question, "", 0, false)
}

// EnterWaitingInputWithLease 在当前执行租约仍有效时写入 waiting_input，并释放租约。
func (r *PostgresRunRepository) EnterWaitingInputWithLease(ctx context.Context, runID string, expectedRevision int, snapshot model.RunExecutionSnapshot, question *model.RunMessage, owner string, fence int64) (bool, error) {
	return r.enterWaitingInput(ctx, runID, expectedRevision, snapshot, question, owner, fence, true)
}

func (r *PostgresRunRepository) enterWaitingInput(ctx context.Context, runID string, expectedRevision int, snapshot model.RunExecutionSnapshot, question *model.RunMessage, owner string, fence int64, requireLease bool) (bool, error) {
	if err := snapshot.ValidateWaitingInput(); err != nil {
		return false, err
	}
	if snapshot.SnapshotRevision != expectedRevision+1 {
		return false, fmt.Errorf("snapshot revision %d must follow expected revision %d", snapshot.SnapshotRevision, expectedRevision)
	}
	if err := validateMessage(question); err != nil {
		return false, err
	}
	if question.RunID != runID || question.Role != model.RoleAssistant || question.ID != snapshot.WaitingCheckpoint.QuestionMessageID {
		return false, fmt.Errorf("waiting question must be the snapshot assistant question for this run")
	}
	if strings.TrimSpace(question.Content) == "" {
		return false, fmt.Errorf("waiting question content is required")
	}

	changed := false
	err := r.WithTx(ctx, func(repo RunRepository) error {
		bound := repo.(*PostgresRunRepository)
		snapshotJSON, err := sonic.Marshal(snapshot.Clone())
		if err != nil {
			return fmt.Errorf("encode execution snapshot: %w", err)
		}
		var sessionID string
		err = bound.queryer().QueryRow(ctx, `
			UPDATE runs
			SET status = $2, execution_snapshot = $3, snapshot_revision = $4, waiting_message_id = $5,
				execution_owner = CASE WHEN $7::boolean THEN NULL ELSE execution_owner END,
				execution_lease_until = CASE WHEN $7::boolean THEN NULL ELSE execution_lease_until END,
				updated_at = CURRENT_TIMESTAMP(0)
			WHERE id = $1 AND status = 'running' AND snapshot_revision = $6
			  AND ($7::boolean = false OR (execution_owner = $8 AND execution_fence = $9 AND execution_lease_until > CURRENT_TIMESTAMP(6)))
			RETURNING session_id
		`, runID, model.RunStatusWaitingInput, snapshotJSON, snapshot.SnapshotRevision, question.ID, expectedRevision, requireLease, owner, fence).Scan(&sessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if question.SessionID != sessionID {
			return fmt.Errorf("waiting question session does not match run session")
		}
		if err := bound.insertMessage(ctx, question); err != nil {
			return fmt.Errorf("insert waiting question: %w", err)
		}
		changed = true
		return nil
	})
	return changed, err
}

// ResumeWaitingInput 原子写入用户回答并从 waiting_input 返回 running。
// 对相同 Run 幂等键的重试返回 AlreadyApplied，不重复写入消息或重启执行。
func (r *PostgresRunRepository) ResumeWaitingInput(ctx context.Context, runID string, expectedRevision int, answer *model.RunMessage) (ResumeWaitingInputResult, error) {
	if err := validateMessage(answer); err != nil {
		return ResumeWaitingInputResult{}, err
	}
	if answer.RunID != runID || answer.Role != model.RoleUser || answer.IdempotencyKey == "" || answer.ReplyToMessageID == "" {
		return ResumeWaitingInputResult{}, fmt.Errorf("resumed input must be an idempotent user reply for this run")
	}

	result := ResumeWaitingInputResult{Outcome: ResumeWaitingInputNoChange}
	err := r.WithTx(ctx, func(repo RunRepository) error {
		bound := repo.(*PostgresRunRepository)
		// 同一 Run 的恢复请求必须串行化。若先查消息再更新状态，两个
		// READ COMMITTED 事务都可能看不到回答，后者随后只得到一个
		// NoChange，无法识别为幂等重试。行锁让后到事务在前者提交后
		// 再读取消息，从而稳定返回 AlreadyApplied。
		var lockedRunID string
		if err := bound.queryer().QueryRow(ctx, `SELECT id FROM runs WHERE id = $1 FOR UPDATE`, runID).Scan(&lockedRunID); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		existing, err := bound.messageByIdempotencyKey(ctx, runID, answer.IdempotencyKey)
		if err != nil {
			return err
		}
		if existing != nil {
			if !sameClientInput(existing, answer) {
				return apperr.Conflict("idempotency key is already bound to different input")
			}
			run, err := bound.GetByID(ctx, runID)
			if err != nil {
				return err
			}
			if run == nil {
				return fmt.Errorf("run for existing input is missing")
			}
			result = ResumeWaitingInputResult{Outcome: ResumeWaitingInputAlreadyApplied, Run: run}
			return nil
		}

		var sessionID string
		err = bound.queryer().QueryRow(ctx, `
			UPDATE runs
			SET status = $2, waiting_message_id = NULL, updated_at = CURRENT_TIMESTAMP(0)
			WHERE id = $1 AND status = 'waiting_input' AND snapshot_revision = $3 AND waiting_message_id = $4
			RETURNING session_id
		`, runID, model.RunStatusRunning, expectedRevision, answer.ReplyToMessageID).Scan(&sessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if sessionID != answer.SessionID {
			return fmt.Errorf("resumed input session does not match run session")
		}
		if err := bound.insertMessage(ctx, answer); err != nil {
			return fmt.Errorf("insert resumed input: %w", err)
		}
		result.Outcome = ResumeWaitingInputResumed
		return nil
	})
	return result, err
}

// FinishTerminal 原子写入 Run 终态和可选的最终助手消息。
// 条件更新阻止取消后的迟到成功/失败覆盖；消息插入失败会回滚状态迁移。
func (r *PostgresRunRepository) FinishTerminal(ctx context.Context, runID string, terminal TerminalTransition, final *model.RunMessage) (bool, error) {
	return r.finishTerminal(ctx, runID, terminal, final, "", 0, false)
}

// FinishTerminalWithLease 仅允许当前执行租约和 fence 写入终态，并在成功后释放租约。
func (r *PostgresRunRepository) FinishTerminalWithLease(ctx context.Context, runID string, terminal TerminalTransition, final *model.RunMessage, owner string, fence int64) (bool, error) {
	return r.finishTerminal(ctx, runID, terminal, final, owner, fence, true)
}

func (r *PostgresRunRepository) finishTerminal(ctx context.Context, runID string, terminal TerminalTransition, final *model.RunMessage, owner string, fence int64, requireLease bool) (bool, error) {
	if !terminal.Status.IsTerminal() {
		return false, fmt.Errorf("terminal status required, got %q", terminal.Status)
	}
	if final != nil && (final.RunID != runID || final.Role != model.RoleAssistant) {
		return false, fmt.Errorf("final message must be an assistant message for this run")
	}

	changed := false
	err := r.WithTx(ctx, func(repo RunRepository) error {
		bound := repo.(*PostgresRunRepository)
		var from []string
		switch terminal.Status {
		case model.RunStatusSucceeded, model.RunStatusFailed:
			from = []string{"running"}
		case model.RunStatusCancelled:
			from = []string{"cancelling"}
		case model.RunStatusInterrupted:
			from = []string{"pending", "running"}
		default:
			return fmt.Errorf("unsupported terminal status %q", terminal.Status)
		}
		snapshotJSON, err := sonic.Marshal(terminal.Snapshot.Clone())
		if err != nil {
			return fmt.Errorf("encode terminal execution snapshot: %w", err)
		}
		var sessionID string
		err = bound.queryer().QueryRow(ctx, `
			UPDATE runs
			SET status = $2, execution_snapshot = $3, snapshot_revision = $4,
				error_code = NULLIF($5, ''), error_message = NULLIF($6, ''),
				execution_owner = NULL,
				execution_lease_until = NULL,
				finished_at = CURRENT_TIMESTAMP(0), updated_at = CURRENT_TIMESTAMP(0)
			WHERE id = $1 AND status = ANY($7::varchar[])
			  AND ($8::boolean = false OR (execution_owner = $9 AND execution_fence = $10 AND execution_lease_until > CURRENT_TIMESTAMP(6)))
			RETURNING session_id
		`, runID, terminal.Status, snapshotJSON, terminal.Snapshot.SnapshotRevision, terminal.ErrorCode, terminal.ErrorMessage, from, requireLease, owner, fence).Scan(&sessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if final != nil {
			if final.SessionID != sessionID {
				return fmt.Errorf("final message session does not match run session")
			}
			if err := bound.insertMessage(ctx, final); err != nil {
				return fmt.Errorf("insert final message: %w", err)
			}
		}
		changed = true
		return nil
	})
	return changed, err
}

func (r *PostgresRunRepository) messageByIdempotencyKey(ctx context.Context, runID, idempotencyKey string) (*model.RunMessage, error) {
	message, err := scanRunMessage(r.queryer().QueryRow(ctx, `
		SELECT `+runMessageColumns+` FROM messages
		WHERE run_id = $1 AND idempotency_key = $2
	`, runID, idempotencyKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return message, nil
}

func sameClientInput(existing, incoming *model.RunMessage) bool {
	return existing.SessionID == incoming.SessionID &&
		existing.RunID == incoming.RunID &&
		existing.ReplyToMessageID == incoming.ReplyToMessageID &&
		existing.Role == incoming.Role &&
		existing.Content == incoming.Content &&
		existing.RequestedModelID == incoming.RequestedModelID &&
		reflect.DeepEqual(existing.Attachments, incoming.Attachments)
}

// WithTx 在同一个 Run 聚合事务中复用 Repository 实例。
func (r *PostgresRunRepository) WithTx(ctx context.Context, fn func(repo RunRepository) error) error {
	return runInTx(ctx, r.db, r.tx, func(tx pgx.Tx) RunRepository {
		return &PostgresRunRepository{db: r.db, tx: tx}
	}, fn)
}
