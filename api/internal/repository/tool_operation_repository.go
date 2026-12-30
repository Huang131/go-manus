package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Huang131/go-manus/api/internal/infrastructure"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/jackc/pgx/v5"
)

// ToolOperationRepository 保存一次工具副作用的登记结果。
//
// 工具参数只保存调用方提供的摘要（通常是哈希），避免把密钥、文件内容等原文
// 写进业务库。BeginToolOperation 通过 run 行锁和执行租约把登记与执行者绑定。
type ToolOperationRepository struct {
	db *infrastructure.Postgres
	tx pgx.Tx
}

// NewToolOperationRepository 创建工具副作用登记仓储。
func NewToolOperationRepository(db *infrastructure.Postgres) *ToolOperationRepository {
	return &ToolOperationRepository{db: db}
}

// BeginToolOperation 尝试登记一次工具调用。
//
// 同一个 Run 的 callID 只允许成功登记一次。重复调用即使当前租约已经过期，
// 也返回 (false, nil)，这样重试不会再次执行已经登记过的副作用。首次登记必须
// 持有 running Run 的有效 owner、fence 和租约。
func (r *ToolOperationRepository) BeginToolOperation(ctx context.Context, runID, owner string, fence int64, callID, function, fingerprint string) (created bool, err error) {
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(callID) == "" {
		return false, fmt.Errorf("run id and call id are required")
	}
	if r == nil || r.db == nil || r.db.Pool == nil {
		return false, fmt.Errorf("tool operation repository is not initialized")
	}

	err = runInTx(ctx, r.db, r.tx, func(tx pgx.Tx) *ToolOperationRepository {
		return &ToolOperationRepository{db: r.db, tx: tx}
	}, func(bound *ToolOperationRepository) error {
		return bound.beginToolOperation(ctx, runID, owner, fence, callID, function, fingerprint, &created)
	})
	return created, err
}

func (r *ToolOperationRepository) beginToolOperation(ctx context.Context, runID, owner string, fence int64, callID, function, fingerprint string, created *bool) error {
	bound := r
	var exists bool
	// 先锁 Run，再看登记记录。这样所有同一 Run 的调用串行化，且历史登记
	// 的幂等结果优先于当前租约状态。
	var status, executionOwner string
	var executionFence int64
	var leaseValid bool
	row := bound.dbQueryer().QueryRow(ctx, `
		SELECT status, COALESCE(execution_owner, ''), execution_fence,
		       COALESCE(execution_lease_until > CURRENT_TIMESTAMP(6), FALSE)
			FROM runs WHERE id = $1 FOR UPDATE
		`, runID)
	if scanErr := row.Scan(&status, &executionOwner, &executionFence, &leaseValid); errors.Is(scanErr, pgx.ErrNoRows) {
		return ErrExecutionLeaseLost
	} else if scanErr != nil {
		return fmt.Errorf("lock run for tool operation: %w", scanErr)
	}
	if scanErr := bound.dbQueryer().QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM tool_operations WHERE run_id = $1 AND call_id = $2)
		`, runID, callID).Scan(&exists); scanErr != nil {
		return fmt.Errorf("check existing tool operation: %w", scanErr)
	}
	if exists {
		*created = false
		return nil
	}
	if strings.TrimSpace(owner) == "" {
		return fmt.Errorf("execution owner is required")
	}
	if strings.TrimSpace(function) == "" {
		return fmt.Errorf("tool function is required")
	}
	if strings.TrimSpace(fingerprint) == "" {
		return fmt.Errorf("tool arguments fingerprint is required")
	}
	if model.RunStatus(status) != model.RunStatusRunning || executionOwner != owner || executionFence != fence || !leaseValid {
		return ErrExecutionLeaseLost
	}
	result, execErr := bound.dbQueryer().Exec(ctx, `
			INSERT INTO tool_operations (run_id, call_id, function_name, arguments_fingerprint, outcome)
			VALUES ($1, $2, $3, $4, 'outcome_unknown')
			ON CONFLICT (run_id, call_id) DO NOTHING
		`, runID, callID, function, fingerprint)
	if execErr != nil {
		return fmt.Errorf("insert tool operation: %w", execErr)
	}
	*created = result.RowsAffected() == 1
	return nil
}

// FinishToolOperation 收敛一条已登记调用的结果。
// 只有 outcome_unknown 可以被更新，已完成结果不可被迟到的执行者覆盖。
func (r *ToolOperationRepository) FinishToolOperation(ctx context.Context, runID, callID, status string) error {
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(callID) == "" {
		return fmt.Errorf("run id and call id are required")
	}
	if status != "succeeded" && status != "failed" {
		return fmt.Errorf("unsupported tool operation outcome %q", status)
	}
	if r == nil || r.db == nil || r.db.Pool == nil {
		return fmt.Errorf("tool operation repository is not initialized")
	}
	result, err := r.dbQueryer().Exec(ctx, `
		UPDATE tool_operations
		SET outcome = $3, finished_at = CURRENT_TIMESTAMP(6), updated_at = CURRENT_TIMESTAMP(6)
		WHERE run_id = $1 AND call_id = $2 AND outcome = 'outcome_unknown'
	`, runID, callID, status)
	if err != nil {
		return fmt.Errorf("finish tool operation: %w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("tool operation %q for run %q is missing or already finished", callID, runID)
	}
	return nil
}

func (r *ToolOperationRepository) dbQueryer() queryer {
	return newQueryer(r.db, r.tx)
}
