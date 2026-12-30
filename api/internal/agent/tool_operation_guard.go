package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	toolspkg "github.com/Huang131/go-manus/api/internal/agent/tools"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/bytedance/sonic"
)

// ToolOperationLedger 在执行有副作用的工具前登记调用身份，并在已知结果后收敛状态。
// 生产实现使用 PostgreSQL，测试和离线执行可以注入内存实现。
type ToolOperationLedger interface {
	BeginToolOperation(ctx context.Context, runID, owner string, fence int64, callID, function, fingerprint string) (bool, error)
	FinishToolOperation(ctx context.Context, runID, callID, status string) error
}

var (
	ErrToolOperationDuplicate = errors.New("tool operation already registered")
	ErrToolOperationRejected  = errors.New("tool operation could not be registered")
	ErrToolOutcomeUnknown     = errors.New("tool operation outcome is unknown")
)

type toolOperationGuard struct {
	ledger ToolOperationLedger
	runID  string
	owner  string
	fence  int64
}

func newToolOperationGuard(ledger ToolOperationLedger, runID, owner string, fence int64) *toolOperationGuard {
	if ledger == nil || runID == "" || owner == "" || fence <= 0 {
		return nil
	}
	return &toolOperationGuard{ledger: ledger, runID: runID, owner: owner, fence: fence}
}

func (g *toolOperationGuard) begin(ctx context.Context, tool toolspkg.Tool, functionName, callID string, arguments map[string]interface{}) (bool, error) {
	if g == nil || tool == nil || tool.ReadOnly() {
		return false, nil
	}
	payload, err := sonic.Marshal(arguments)
	if err != nil {
		return false, fmt.Errorf("fingerprint tool arguments: %w", err)
	}
	hash := sha256.Sum256(payload)
	created, err := g.ledger.BeginToolOperation(ctx, g.runID, g.owner, g.fence, callID, functionName, hex.EncodeToString(hash[:]))
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrToolOperationRejected, err)
	}
	if !created {
		return false, fmt.Errorf("%w: %s", ErrToolOperationDuplicate, callID)
	}
	return true, nil
}

func (g *toolOperationGuard) finish(ctx context.Context, registered bool, callID string, result *model.ToolResult, invokeErr error) error {
	if !registered {
		return nil
	}
	if g == nil {
		return nil
	}
	// Go 错误通常包含远端超时、断网或写回不确定性。保守保留 outcome_unknown，
	// 不自动重放，也不把它伪装成可供模型继续尝试的普通工具失败。
	if invokeErr != nil {
		return fmt.Errorf("%w: %v", ErrToolOutcomeUnknown, invokeErr)
	}
	status := "succeeded"
	if result == nil || !result.Success {
		status = "failed"
	}
	if err := g.ledger.FinishToolOperation(ctx, g.runID, callID, status); err != nil {
		return fmt.Errorf("%w: persist tool result: %v", ErrToolOutcomeUnknown, err)
	}
	return nil
}
