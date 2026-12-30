//go:build integration

package integration

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Huang131/go-manus/api/internal/apperr"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/repository"
	"github.com/Huang131/go-manus/api/internal/settings"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRunRepository(t *testing.T) repository.RunRepository {
	t.Helper()
	return repository.NewRunRepository(testDB)
}

func newRunForTest(sessionID, idempotencyKey string) *model.Run {
	now := time.Now().UTC().Truncate(time.Microsecond)
	return &model.Run{
		ID:               uuid.NewString(),
		SessionID:        sessionID,
		Status:           model.RunStatusPending,
		IdempotencyKey:   idempotencyKey,
		SettingsSnapshot: settings.DefaultAgentSettings(),
		PromptHash:       "catalog-v1-test",
		CreatedAt:        now,
		UpdatedAt:        now,
	}
}

func initialRunMessage(run *model.Run) *model.RunMessage {
	return &model.RunMessage{
		ID:             uuid.NewString(),
		SessionID:      run.SessionID,
		RunID:          run.ID,
		IdempotencyKey: run.IdempotencyKey,
		Role:           model.RoleUser,
		Content:        "请帮我分析这份报告",
		Attachments:    []string{"file-1"},
		CreatedAt:      run.CreatedAt,
	}
}

func TestRunRepo_CreateWithInitialMessage_PersistsOneAggregate(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })

	run := newRunForTest(sessionID, "create-run-"+uuid.NewString())
	initial := initialRunMessage(run)
	created, inserted, err := repo.CreateWithInitialMessage(ctx, run, initial)
	require.NoError(t, err)
	require.True(t, inserted)
	require.NotNil(t, created)
	assert.Equal(t, run.ID, created.ID)

	got, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, run.SessionID, got.SessionID)
	assert.Equal(t, model.RunStatusPending, got.Status)
	assert.Equal(t, run.IdempotencyKey, got.IdempotencyKey)
	assert.Equal(t, run.SettingsSnapshot, got.SettingsSnapshot)
	assert.Equal(t, run.PromptHash, got.PromptHash)

	messages, err := repo.ListMessages(ctx, run.ID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, initial.ID, messages[0].ID)
	assert.Equal(t, model.RoleUser, messages[0].Role)
	assert.Equal(t, initial.Attachments, messages[0].Attachments)
}

func TestRunRepo_ConcurrentCreateAndSessionDeleteCannotLeaveOrphanRun(t *testing.T) {
	ctx, cancel := NewTestContext()
	defer cancel()
	runs := testRunRepository(t)
	sessions := repository.NewSessionRepository(testDB)
	for range 5 {
		id := createSessionForTest(t)
		t.Cleanup(func() { CleanupSession(t, id) })
		run := newRunForTest(id, uuid.NewString())
		start := make(chan struct{})
		deleted := make(chan error, 1)
		go func() {
			<-start
			deleted <- sessions.Delete(ctx, id)
		}()
		close(start)
		_, inserted, createErr := runs.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
		deleteErr := <-deleted
		session, err := sessions.GetByID(ctx, id)
		require.NoError(t, err)
		active, err := runs.GetActiveBySessionID(ctx, id)
		require.NoError(t, err)
		if inserted {
			require.NoError(t, createErr)
			require.ErrorIs(t, deleteErr, repository.ErrActiveRunExists)
			require.NotNil(t, session)
			require.NotNil(t, active)
			require.Equal(t, run.ID, active.ID)
		} else {
			require.NoError(t, deleteErr)
			require.ErrorIs(t, createErr, apperr.NotFound("session not found"))
			require.Nil(t, session)
			require.Nil(t, active)
		}
	}
}

func TestRunRepo_ClaimExecutionUsesSingleOwnerAndFence(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	leaseRepo, ok := repo.(repository.ExecutionLeaseRepository)
	require.True(t, ok, "run repository must expose execution lease operations")
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })
	run := newRunForTest(sessionID, "claim-execution-"+uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)

	first, claimed, err := leaseRepo.ClaimExecution(ctx, run.ExecutionTarget(), "instance-a", 30*time.Second)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NotNil(t, first)
	assert.Equal(t, model.RunStatusRunning, first.Status)
	assert.Equal(t, "instance-a", first.ExecutionOwner)
	assert.Positive(t, first.ExecutionFence)

	second, claimed, err := leaseRepo.ClaimExecution(ctx, first.ExecutionTarget(), "instance-b", 30*time.Second)
	require.NoError(t, err)
	assert.False(t, claimed)
	assert.Nil(t, second)

	_, err = testDB.Pool.Exec(ctx, `UPDATE runs SET execution_lease_until = CURRENT_TIMESTAMP(6) - INTERVAL '1 second' WHERE id = $1`, run.ID)
	require.NoError(t, err)
	_, claimed, err = leaseRepo.ClaimExecution(ctx, run.ExecutionTarget(), "late-create", 30*time.Second)
	require.NoError(t, err)
	require.False(t, claimed)
	staleFence := first.ExecutionTarget()
	staleFence.Fence--
	_, claimed, err = leaseRepo.ClaimExecution(ctx, staleFence, "late-retry", 30*time.Second)
	require.NoError(t, err)
	require.False(t, claimed)
	third, claimed, err := leaseRepo.ClaimExecution(ctx, first.ExecutionTarget(), "instance-b", 30*time.Second)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NotNil(t, third)
	assert.Equal(t, "instance-b", third.ExecutionOwner)
	assert.Greater(t, third.ExecutionFence, first.ExecutionFence)
}

func TestRunRepo_ConcurrentRecoveryClaimsExpiredRunOnce(t *testing.T) {
	ctx, cancel := NewTestContext()
	defer cancel()
	repo := testRunRepository(t)
	other := testRunRepository(t).(repository.ExpiredRunRecoveryRepository)
	id := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, id) })
	run := newRunForTest(id, uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)
	_, claimed, err := repo.(repository.ExecutionLeaseRepository).ClaimExecution(ctx, run.ExecutionTarget(), "previous-owner", 30*time.Second)
	require.NoError(t, err)
	require.True(t, claimed)
	_, err = testDB.Pool.Exec(ctx, `
        UPDATE runs SET updated_at = NOW() - INTERVAL '1 minute',
                        execution_lease_until = NOW() - INTERVAL '1 second'
        WHERE id = $1
    `, run.ID)
	require.NoError(t, err)

	// 一个实例启动，另一个实例恰好在做定时回收。
	var periodic repository.RunRecoveryStats
	var periodicErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		periodic, periodicErr = other.RecoverExpiredRuns(ctx)
	}()
	startup, err := repo.RecoverStaleRuns(ctx)
	<-done
	require.NoError(t, err)
	require.NoError(t, periodicErr)
	require.Equal(t, 1, startup.Interrupted+periodic.Interrupted)
	got, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, model.RunStatusInterrupted, got.Status)
	require.Empty(t, got.ExecutionOwner)
	require.Nil(t, got.ExecutionLeaseUntil)
}

func TestRunRepo_RenewExecutionSignalsCrossInstanceCancellation(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	leaseRepo, ok := repo.(repository.ExecutionLeaseRepository)
	require.True(t, ok)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })
	run := newRunForTest(sessionID, "renew-cancel-"+uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)
	claimedRun, claimed, err := leaseRepo.ClaimExecution(ctx, run.ExecutionTarget(), "owner-a", 30*time.Second)
	require.NoError(t, err)
	require.True(t, claimed)
	leaseBeforeCancel := *claimedRun.ExecutionLeaseUntil

	changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusRunning}, model.RunStatusCancelling)
	require.NoError(t, err)
	require.True(t, changed)

	renewed, err := leaseRepo.RenewExecution(ctx, run.ID, "owner-a", claimedRun.ExecutionFence, 30*time.Second)
	assert.False(t, renewed)
	assert.ErrorIs(t, err, repository.ErrExecutionCancelRequested)
	current, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, current.ExecutionLeaseUntil)
	assert.True(t, current.ExecutionLeaseUntil.After(leaseBeforeCancel), "cancellation observation must also renew the lease")

	changed, err = leaseRepo.FinishTerminalWithLease(ctx, run.ID, repository.TerminalTransition{
		Status: model.RunStatusCancelled,
	}, nil, "owner-a", claimedRun.ExecutionFence)
	require.NoError(t, err)
	assert.True(t, changed, "the current owner must retain write access while cancelling")
}

func TestRunRepo_ListMessagesByRunIDs_GroupsMessages(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	firstSessionID := createSessionForTest(t)
	secondSessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, firstSessionID) })
	t.Cleanup(func() { CleanupSession(t, secondSessionID) })

	first := newRunForTest(firstSessionID, "batch-first-"+uuid.NewString())
	second := newRunForTest(secondSessionID, "batch-second-"+uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, first, initialRunMessage(first))
	require.NoError(t, err)
	require.True(t, inserted)
	_, inserted, err = repo.CreateWithInitialMessage(ctx, second, initialRunMessage(second))
	require.NoError(t, err)
	require.True(t, inserted)

	messagesByRunID, err := repo.ListMessagesByRunIDs(ctx, []string{second.ID, "", first.ID, second.ID})
	require.NoError(t, err)
	require.Len(t, messagesByRunID, 2)
	require.Len(t, messagesByRunID[first.ID], 1)
	require.Len(t, messagesByRunID[second.ID], 1)
	assert.Equal(t, first.ID, messagesByRunID[first.ID][0].RunID)
	assert.Equal(t, second.ID, messagesByRunID[second.ID][0].RunID)
}

func TestRunRepo_CreateWithInitialMessage_EnforcesSingleActiveRun(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })

	first := newRunForTest(sessionID, "first-"+uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, first, initialRunMessage(first))
	require.NoError(t, err)
	require.True(t, inserted)

	second := newRunForTest(sessionID, "second-"+uuid.NewString())
	_, _, err = repo.CreateWithInitialMessage(ctx, second, initialRunMessage(second))
	require.Error(t, err)

	got, err := repo.GetByID(ctx, second.ID)
	require.NoError(t, err)
	assert.Nil(t, got, "failed aggregate creation must roll back the Run row")
}

// TestRunRepoGetActiveBySessionID 守护 Session 路由的执行定位契约：
// 活跃 Run 只由 runs.status 判定，终态 Run 不应再占用会话执行槽位。
func TestRunRepoGetActiveBySessionID(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })

	run := newRunForTest(sessionID, "active-"+uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)

	active, err := repo.GetActiveBySessionID(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, active)
	assert.Equal(t, run.ID, active.ID)

	changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusPending}, model.RunStatusCancelling)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusCancelling}, model.RunStatusCancelled)
	require.NoError(t, err)
	require.True(t, changed)
	active, err = repo.GetActiveBySessionID(ctx, sessionID)
	require.NoError(t, err)
	assert.Nil(t, active)
}

func TestRunRepoRecoverStaleRunsAfterRestart(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	leaseRepo, ok := repo.(repository.ExecutionLeaseRepository)
	require.True(t, ok)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })

	interruptedRun := newRunForTest(sessionID, "recover-interrupted-"+uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, interruptedRun, initialRunMessage(interruptedRun))
	require.NoError(t, err)
	require.True(t, inserted)
	_, err = testDB.Pool.Exec(ctx, `UPDATE runs SET created_at = CURRENT_TIMESTAMP(0) - INTERVAL '1 minute' WHERE id = $1`, interruptedRun.ID)
	require.NoError(t, err)

	// 新创建后尚未领取的 pending Run 必须有宽限期，避免定时扫描抢在 ClaimExecution 前收敛。
	freshSessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, freshSessionID) })
	freshPendingRun := newRunForTest(freshSessionID, "recover-fresh-pending-"+uuid.NewString())
	_, inserted, err = repo.CreateWithInitialMessage(ctx, freshPendingRun, initialRunMessage(freshPendingRun))
	require.NoError(t, err)
	require.True(t, inserted)

	stats, err := repo.RecoverStaleRuns(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Interrupted)
	assert.Zero(t, stats.Cancelled)
	got, err := repo.GetByID(ctx, interruptedRun.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusInterrupted, got.Status)
	assert.Equal(t, "process_restarted", got.ErrorCode)
	freshPending, err := repo.GetByID(ctx, freshPendingRun.ID)
	require.NoError(t, err)
	assert.Equal(t, model.RunStatusPending, freshPending.Status)

	cancellingRun := newRunForTest(sessionID, "recover-cancelled-"+uuid.NewString())
	_, inserted, err = repo.CreateWithInitialMessage(ctx, cancellingRun, initialRunMessage(cancellingRun))
	require.NoError(t, err)
	require.True(t, inserted)
	changed, err := repo.TransitionStatus(ctx, cancellingRun.ID, []model.RunStatus{model.RunStatusPending}, model.RunStatusCancelling)
	require.NoError(t, err)
	require.True(t, changed)

	stats, err = repo.RecoverStaleRuns(ctx)
	require.NoError(t, err)
	assert.Zero(t, stats.Interrupted)
	assert.Equal(t, 1, stats.Cancelled)
	got, err = repo.GetByID(ctx, cancellingRun.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusCancelled, got.Status)
	assert.Equal(t, "process_restarted", got.ErrorCode)

	// 其它实例持有有效租约的 running Run 不能被本实例启动恢复误中断。
	leasedSessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, leasedSessionID) })
	leasedRun := newRunForTest(leasedSessionID, "recover-leased-"+uuid.NewString())
	_, inserted, err = repo.CreateWithInitialMessage(ctx, leasedRun, initialRunMessage(leasedRun))
	require.NoError(t, err)
	require.True(t, inserted)
	_, claimed, err := leaseRepo.ClaimExecution(ctx, leasedRun.ExecutionTarget(), "other-instance", 30*time.Second)
	require.NoError(t, err)
	require.True(t, claimed)
	stats, err = repo.RecoverStaleRuns(ctx)
	require.NoError(t, err)
	assert.Zero(t, stats.Interrupted)
	got, err = repo.GetByID(ctx, leasedRun.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusRunning, got.Status)
	assert.Equal(t, "other-instance", got.ExecutionOwner)
}

func TestRunRepo_RecoveryScanLeavesRecentlyResumedRunClaimable(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	leaseRepo, ok := repo.(repository.ExecutionLeaseRepository)
	require.True(t, ok)
	recoveryRepo, ok := repo.(repository.ExpiredRunRecoveryRepository)
	require.True(t, ok)
	run, question := createWaitingRunForRecovery(t, repo)
	answer := &model.RunMessage{
		ID: uuid.NewString(), SessionID: run.SessionID, RunID: run.ID,
		IdempotencyKey: "resume-" + uuid.NewString(), ReplyToMessageID: question.ID,
		Role: model.RoleUser, Content: "继续", CreatedAt: time.Now().UTC(),
	}

	resumed, err := repo.ResumeWaitingInput(ctx, run.ID, 1, answer)
	require.NoError(t, err)
	require.Equal(t, repository.ResumeWaitingInputResumed, resumed.Outcome)

	// 回答事务提交后到执行领取之间，周期扫描不能抢先中断 Run。
	stats, err := recoveryRepo.RecoverExpiredRuns(ctx)
	require.NoError(t, err)
	assert.Zero(t, stats.Interrupted)
	current, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, model.RunStatusRunning, current.Status)

	// 迟到的首轮请求只携带原始消息，不得领取已经提交回答的这一轮。
	_, stale, err := leaseRepo.ClaimExecution(ctx, run.ExecutionTarget(), "late-create", 30*time.Second)
	require.NoError(t, err)
	require.False(t, stale, "delayed create must not consume a resumed checkpoint")

	oldAnswer := current.ExecutionTarget()
	oldAnswer.SnapshotRevision--
	_, stale, err = leaseRepo.ClaimExecution(ctx, oldAnswer, "old-answer", 30*time.Second)
	require.NoError(t, err)
	require.False(t, stale)

	claimedRun, claimed, err := leaseRepo.ClaimExecution(ctx, current.ExecutionTarget(), "resume-owner", 30*time.Second)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.Equal(t, model.RunStatusRunning, claimedRun.Status)
	assert.Equal(t, "resume-owner", claimedRun.ExecutionOwner)

	// 同一状态超过领取宽限后，失去执行器且没有有效租约的 Run 应被收敛。
	_, err = testDB.Pool.Exec(ctx, `UPDATE runs SET execution_owner = NULL, execution_lease_until = NULL,
		updated_at = CURRENT_TIMESTAMP(0) - INTERVAL '1 minute' WHERE id = $1`, run.ID)
	require.NoError(t, err)
	stats, err = recoveryRepo.RecoverExpiredRuns(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Interrupted)
	current, err = repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, model.RunStatusInterrupted, current.Status)
	assert.Equal(t, "execution_lease_expired", current.ErrorCode)
}

// createWaitingRunForRecovery 构建真实的可恢复等待状态，损坏场景只在落库后修改持久化事实。
func createWaitingRunForRecovery(t *testing.T, repo repository.RunRepository) (*model.Run, *model.RunMessage) {
	t.Helper()
	ctx := context.Background()
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })
	run := newRunForTest(sessionID, "recover-waiting-"+uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)
	changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusPending}, model.RunStatusRunning)
	require.NoError(t, err)
	require.True(t, changed)
	question := &model.RunMessage{
		ID:        uuid.NewString(),
		SessionID: sessionID,
		RunID:     run.ID,
		Role:      model.RoleAssistant,
		Content:   "请确认继续执行",
		CreatedAt: time.Now().UTC(),
	}
	snapshot := model.RunExecutionSnapshot{
		SnapshotRevision: 1,
		PlanID:           "plan-recovery",
		CurrentStepID:    "step-recovery",
		Steps: []model.RunStepSnapshot{{
			ID:          "step-recovery",
			Description: "等待用户确认",
			Status:      model.RunStepStatusRunning,
		}},
		WaitingCheckpoint: &model.WaitingCheckpoint{
			QuestionMessageID: question.ID,
			StepID:            "step-recovery",
			ResumeMode:        model.ResumeModeContinueStep,
		},
	}
	changed, err = repo.EnterWaitingInput(ctx, run.ID, 0, snapshot, question)
	require.NoError(t, err)
	require.True(t, changed)
	return run, question
}

// TestRunRepo_RecoverWaitingInput 保证启动恢复只中断不可恢复记录，并释放其会话执行槽位。
func TestRunRepo_RecoverWaitingInput(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	validRun, question := createWaitingRunForRecovery(t, repo)
	tests := []struct {
		name string
		sql  string
		args []any
	}{
		{name: "missing snapshot", sql: `UPDATE runs SET execution_snapshot = '{}'::jsonb WHERE id = $1`},
		{name: "invalid checkpoint type", sql: `UPDATE runs SET execution_snapshot = '{"waiting_checkpoint":42}'::jsonb WHERE id = $1`},
		{name: "revision mismatch", sql: `UPDATE runs SET snapshot_revision = 2 WHERE id = $1`},
		{name: "checkpoint question mismatch", sql: `UPDATE runs SET execution_snapshot = jsonb_set(execution_snapshot, '{waiting_checkpoint,question_message_id}', '"other-question"') WHERE id = $1`},
		{name: "question wrong role", sql: `UPDATE messages SET role = 'user' WHERE id = (SELECT waiting_message_id FROM runs WHERE id = $1)`},
		{name: "question blank content", sql: `UPDATE messages SET content = '   ' WHERE id = (SELECT waiting_message_id FROM runs WHERE id = $1)`},
		{name: "question wrong run", sql: `UPDATE messages SET run_id = $2 WHERE id = (SELECT waiting_message_id FROM runs WHERE id = $1)`, args: []any{validRun.ID}},
		{name: "question wrong session", sql: `UPDATE messages SET session_id = $2 WHERE id = (SELECT waiting_message_id FROM runs WHERE id = $1)`, args: []any{validRun.SessionID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run, _ := createWaitingRunForRecovery(t, repo)
			_, err := testDB.Pool.Exec(ctx, tt.sql, append([]any{run.ID}, tt.args...)...)
			require.NoError(t, err)
			stats, err := repo.RecoverStaleRuns(ctx)
			require.NoError(t, err)
			assert.Equal(t, repository.RunRecoveryStats{Interrupted: 1, InvalidWaitingInput: 1}, stats)
			var status model.RunStatus
			var errorCode string
			var clearedWaiting, finished bool
			err = testDB.Pool.QueryRow(ctx, `SELECT status, error_code, waiting_message_id IS NULL, finished_at IS NOT NULL FROM runs WHERE id = $1`, run.ID).Scan(&status, &errorCode, &clearedWaiting, &finished)
			require.NoError(t, err)
			assert.Equal(t, model.RunStatusInterrupted, status)
			assert.Equal(t, "invalid_waiting_input_snapshot", errorCode)
			assert.True(t, clearedWaiting)
			assert.True(t, finished)
			active, err := repo.GetActiveBySessionID(ctx, run.SessionID)
			require.NoError(t, err)
			assert.Nil(t, active)
			stats, err = repo.RecoverStaleRuns(ctx)
			require.NoError(t, err)
			assert.Equal(t, repository.RunRecoveryStats{}, stats, "recovery must be idempotent")
		})
	}
	got, err := repo.GetByID(ctx, validRun.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusWaitingInput, got.Status, "valid waiting snapshot must remain recoverable")
	assert.Equal(t, question.ID, got.WaitingMessageID)
	assert.Empty(t, got.ErrorCode)
	assert.Nil(t, got.FinishedAt)
	answer := &model.RunMessage{ID: uuid.NewString(), SessionID: validRun.SessionID, RunID: validRun.ID,
		IdempotencyKey: uuid.NewString(), ReplyToMessageID: question.ID, Role: model.RoleUser, Content: "确认", CreatedAt: time.Now().UTC()}
	resumeResult, err := repo.ResumeWaitingInput(ctx, validRun.ID, 1, answer)
	require.NoError(t, err)
	require.Equal(t, repository.ResumeWaitingInputResumed, resumeResult.Outcome, "valid waiting run must still accept input after recovery")
}

func TestRunRepo_RecoverExpiredRunsDoesNotLockWaitingInput(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	expiredRepo, ok := repo.(repository.ExpiredRunRecoveryRepository)
	require.True(t, ok)
	run, _ := createWaitingRunForRecovery(t, repo)

	tx, err := testDB.Pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var lockedID string
	err = tx.QueryRow(ctx, "SELECT id FROM runs WHERE id = $1 FOR UPDATE", run.ID).Scan(&lockedID)
	require.NoError(t, err)

	scanCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	stats, err := expiredRepo.RecoverExpiredRuns(scanCtx)
	require.NoError(t, err, "periodic recovery should not wait for a waiting_input row lock")
	assert.Equal(t, repository.RunRecoveryStats{}, stats)

	current, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, model.RunStatusWaitingInput, current.Status)
}

func TestRunRepo_CancelWaitingInputClearsWaitingMessage(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	run, question := createWaitingRunForRecovery(t, repo)

	changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusWaitingInput}, model.RunStatusCancelling)
	require.NoError(t, err)
	require.True(t, changed)

	got, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusCancelling, got.Status)
	assert.Empty(t, got.WaitingMessageID)
	messages, err := repo.ListMessages(ctx, run.ID)
	require.NoError(t, err)
	require.Len(t, messages, 2, "cancellation must retain the conversation")
	assert.Equal(t, question.ID, messages[1].ID)
	assert.Equal(t, question.Content, messages[1].Content)

	changed, err = repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusCancelling}, model.RunStatusCancelled)
	require.NoError(t, err)
	require.True(t, changed)
	got, err = repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusCancelled, got.Status)
	assert.NotNil(t, got.FinishedAt)
	active, err := repo.GetActiveBySessionID(ctx, run.SessionID)
	require.NoError(t, err)
	assert.Nil(t, active)
}

func TestRunRepo_CreateWithInitialMessage_ReusesOriginalAggregateForSameClientRequest(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })

	first := newRunForTest(sessionID, "retry-"+uuid.NewString())
	initial := initialRunMessage(first)
	created, inserted, err := repo.CreateWithInitialMessage(ctx, first, initial)
	require.NoError(t, err)
	require.True(t, inserted)
	require.Equal(t, first.ID, created.ID)

	retry := newRunForTest(sessionID, first.IdempotencyKey)
	retryInitial := initialRunMessage(retry)
	retryInitial.Content = initial.Content
	retryInitial.Attachments = append([]string(nil), initial.Attachments...)
	created, inserted, err = repo.CreateWithInitialMessage(ctx, retry, retryInitial)
	require.NoError(t, err)
	assert.False(t, inserted)
	assert.Equal(t, first.ID, created.ID)
	found, err := repo.FindBySessionAndIdempotencyKey(ctx, sessionID, first.IdempotencyKey)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, first.ID, found.ID)

	messages, err := repo.ListMessages(ctx, first.ID)
	require.NoError(t, err)
	assert.Len(t, messages, 1)
}

func TestRunRepo_WaitAndResume_UsesSnapshotRevisionAndInputIdempotency(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })

	run := newRunForTest(sessionID, "wait-"+uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)

	changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusPending}, model.RunStatusRunning)
	require.NoError(t, err)
	require.True(t, changed)

	question := &model.RunMessage{
		ID:        uuid.NewString(),
		SessionID: sessionID,
		RunID:     run.ID,
		Role:      model.RoleAssistant,
		Content:   "请确认要继续的范围",
		CreatedAt: time.Now().UTC(),
	}
	snapshot := model.RunExecutionSnapshot{
		SnapshotRevision: 1,
		PlanID:           "plan-1",
		CurrentStepID:    "step-2",
		Steps: []model.RunStepSnapshot{
			{ID: "step-1", Description: "读取报告", Status: model.RunStepStatusCompleted, ResultSummary: "已读取报告"},
			{ID: "step-2", Description: "根据确认继续执行", Status: model.RunStepStatusRunning},
		},
		WaitingCheckpoint: &model.WaitingCheckpoint{
			QuestionMessageID: question.ID,
			StepID:            "step-2",
			ResumeMode:        model.ResumeModeContinueStep,
		},
	}

	changed, err = repo.EnterWaitingInput(ctx, run.ID, 0, snapshot, question)
	require.NoError(t, err)
	require.True(t, changed)

	staleChanged, err := repo.EnterWaitingInput(ctx, run.ID, 0, snapshot, question)
	require.NoError(t, err)
	assert.False(t, staleChanged)

	answer := &model.RunMessage{
		ID:               uuid.NewString(),
		SessionID:        sessionID,
		RunID:            run.ID,
		IdempotencyKey:   "answer-" + uuid.NewString(),
		ReplyToMessageID: question.ID,
		Role:             model.RoleUser,
		Content:          "继续全部范围",
		CreatedAt:        time.Now().UTC(),
	}
	resumeResult, err := repo.ResumeWaitingInput(ctx, run.ID, 1, answer)
	require.NoError(t, err)
	require.Equal(t, repository.ResumeWaitingInputResumed, resumeResult.Outcome)

	resumeResult, err = repo.ResumeWaitingInput(ctx, run.ID, 1, answer)
	require.NoError(t, err)
	assert.Equal(t, repository.ResumeWaitingInputAlreadyApplied, resumeResult.Outcome, "same client input must be idempotent")

	nextQuestion := &model.RunMessage{
		ID:        uuid.NewString(),
		SessionID: sessionID,
		RunID:     run.ID,
		Role:      model.RoleAssistant,
		Content:   "请确认下一步",
		CreatedAt: time.Now().UTC(),
	}
	nextSnapshot := snapshot.Clone()
	nextSnapshot.SnapshotRevision = 2
	nextSnapshot.WaitingCheckpoint = &model.WaitingCheckpoint{
		QuestionMessageID: nextQuestion.ID,
		StepID:            "step-2",
		ResumeMode:        model.ResumeModeContinueStep,
	}
	changed, err = repo.EnterWaitingInput(ctx, run.ID, 1, nextSnapshot, nextQuestion)
	require.NoError(t, err)
	require.True(t, changed)

	resumeResult, err = repo.ResumeWaitingInput(ctx, run.ID, 1, answer)
	require.NoError(t, err)
	assert.Equal(t, repository.ResumeWaitingInputAlreadyApplied, resumeResult.Outcome, "a late duplicate input must never start a second execution")
	require.NotNil(t, resumeResult.Run)
	assert.Equal(t, model.RunStatusWaitingInput, resumeResult.Run.Status)
	assert.Equal(t, nextQuestion.ID, resumeResult.Run.WaitingMessageID)

	got, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusWaitingInput, got.Status)
	assert.Equal(t, 2, got.SnapshotRevision)
	assert.Equal(t, nextQuestion.ID, got.WaitingMessageID)

	messages, err := repo.ListMessages(ctx, run.ID)
	require.NoError(t, err)
	require.Len(t, messages, 4, "repeated input must not add messages")
	assert.Equal(t, answer.ID, messages[2].ID)
	assert.Equal(t, nextQuestion.ID, messages[3].ID)
}

func TestRunRepo_ConcurrentResumeSameInputIsIdempotent(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	run, question := createWaitingRunForRecovery(t, repo)
	answerKey := "concurrent-answer-" + uuid.NewString()

	answers := make([]*model.RunMessage, 2)
	for i := range answers {
		answers[i] = &model.RunMessage{
			ID: uuid.NewString(), SessionID: run.SessionID, RunID: run.ID,
			IdempotencyKey: answerKey, ReplyToMessageID: question.ID,
			Role: model.RoleUser, Content: "继续执行", CreatedAt: time.Now().UTC(),
		}
	}

	results := make(chan repository.ResumeWaitingInputResult, len(answers))
	errs := make(chan error, len(answers))
	var wg sync.WaitGroup
	for _, answer := range answers {
		answer := answer
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := repo.ResumeWaitingInput(ctx, run.ID, 1, answer)
			results <- result
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)

	var resumed, alreadyApplied int
	for result := range results {
		switch result.Outcome {
		case repository.ResumeWaitingInputResumed:
			resumed++
		case repository.ResumeWaitingInputAlreadyApplied:
			alreadyApplied++
		default:
			t.Fatalf("unexpected concurrent resume outcome: %v", result.Outcome)
		}
	}
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, 1, resumed)
	assert.Equal(t, 1, alreadyApplied)

	got, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusRunning, got.Status)
	messages, err := repo.ListMessages(ctx, run.ID)
	require.NoError(t, err)
	assert.Len(t, messages, 3, "concurrent duplicate input must persist exactly one answer")
}

func TestRunRepo_EnterWaitingInput_RollsBackWhenQuestionBelongsToAnotherSession(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })

	run := newRunForTest(sessionID, "waiting-rollback-"+uuid.NewString())
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)

	changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusPending}, model.RunStatusRunning)
	require.NoError(t, err)
	require.True(t, changed)

	question := &model.RunMessage{
		ID:        uuid.NewString(),
		SessionID: uuid.NewString(),
		RunID:     run.ID,
		Role:      model.RoleAssistant,
		Content:   "请确认继续范围",
		CreatedAt: time.Now().UTC(),
	}
	snapshot := model.RunExecutionSnapshot{
		SnapshotRevision: 1,
		PlanID:           "plan-rollback",
		CurrentStepID:    "step-1",
		Steps: []model.RunStepSnapshot{
			{ID: "step-1", Description: "执行并请求用户确认", Status: model.RunStepStatusRunning},
		},
		WaitingCheckpoint: &model.WaitingCheckpoint{
			QuestionMessageID: question.ID,
			StepID:            "step-1",
			ResumeMode:        model.ResumeModeContinueStep,
		},
	}

	changed, err = repo.EnterWaitingInput(ctx, run.ID, 0, snapshot, question)
	require.Error(t, err)
	assert.False(t, changed)

	got, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusRunning, got.Status)
	assert.Zero(t, got.SnapshotRevision)
	assert.Empty(t, got.WaitingMessageID)

	messages, err := repo.ListMessages(ctx, run.ID)
	require.NoError(t, err)
	assert.Len(t, messages, 1, "failed wait transition must not persist the question message")
}

func TestRunRepo_FinishTerminal_CommitsStatusAndFinalMessageTogether(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })

	run := newRunForTest(sessionID, "finish-"+uuid.NewString())
	initial := initialRunMessage(run)
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initial)
	require.NoError(t, err)
	require.True(t, inserted)
	changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusPending}, model.RunStatusRunning)
	require.NoError(t, err)
	require.True(t, changed)

	final := &model.RunMessage{
		ID: uuid.NewString(), SessionID: sessionID, RunID: run.ID,
		Role: model.RoleAssistant, Content: "执行完成", CreatedAt: time.Now().UTC(),
	}
	changed, err = repo.FinishTerminal(ctx, run.ID, repository.TerminalTransition{Status: model.RunStatusSucceeded}, final)
	require.NoError(t, err)
	require.True(t, changed)

	got, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusSucceeded, got.Status)
	assert.NotNil(t, got.FinishedAt)

	messages, err := repo.ListMessages(ctx, run.ID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, final.ID, messages[1].ID)
	assert.Equal(t, final.Content, messages[1].Content)
}

func TestRunRepo_FinishTerminal_RollsBackStatusWhenFinalMessageFails(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })

	run := newRunForTest(sessionID, "finish-rollback-"+uuid.NewString())
	initial := initialRunMessage(run)
	_, inserted, err := repo.CreateWithInitialMessage(ctx, run, initial)
	require.NoError(t, err)
	require.True(t, inserted)
	changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusPending}, model.RunStatusRunning)
	require.NoError(t, err)
	require.True(t, changed)

	// 复用初始消息 ID，让插入终态消息触发主键冲突；状态更新必须随事务回滚。
	final := &model.RunMessage{
		ID: initial.ID, SessionID: sessionID, RunID: run.ID,
		Role: model.RoleAssistant, Content: "这条消息不能落库", CreatedAt: time.Now().UTC(),
	}
	changed, err = repo.FinishTerminal(ctx, run.ID, repository.TerminalTransition{Status: model.RunStatusSucceeded}, final)
	require.Error(t, err)
	assert.False(t, changed)

	got, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, model.RunStatusRunning, got.Status)
	assert.Nil(t, got.FinishedAt)

	messages, err := repo.ListMessages(ctx, run.ID)
	require.NoError(t, err)
	assert.Len(t, messages, 1)
}

func TestRunRepo_UnownedCancelWaitsForLeaseExpiry(t *testing.T) {
	ctx := context.Background()
	repo := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })
	run := newRunForTest(sessionID, uuid.NewString())
	_, _, err := repo.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	leased, claimed, err := repo.(repository.ExecutionLeaseRepository).ClaimExecution(ctx, run.ExecutionTarget(), "remote", time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusRunning}, model.RunStatusCancelling)
	require.NoError(t, err)
	require.True(t, changed)

	// 无租约句柄的调用方不能提前结束另一个实例正在执行的 Run。
	finish := func() bool {
		changed, err := repo.TransitionStatus(ctx, run.ID, []model.RunStatus{model.RunStatusCancelling}, model.RunStatusCancelled)
		require.NoError(t, err)
		return changed
	}
	require.False(t, finish())
	_, err = testDB.Pool.Exec(ctx, `UPDATE runs SET execution_lease_until = CURRENT_TIMESTAMP - INTERVAL '1 second' WHERE id = $1`, run.ID)
	require.NoError(t, err)
	require.True(t, finish())
	current, err := repo.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.Equal(t, model.RunStatusCancelled, current.Status)
	require.Empty(t, current.ExecutionOwner)
	require.Nil(t, current.ExecutionLeaseUntil)
	require.Equal(t, leased.ExecutionFence, current.ExecutionFence)
}
