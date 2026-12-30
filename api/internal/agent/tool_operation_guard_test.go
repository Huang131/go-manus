package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/Huang131/go-manus/api/internal/model"
)

type memoryToolLedger struct {
	begins     int
	finishes   int
	duplicate  bool
	finishErr  error
	lastStatus string
}

func (m *memoryToolLedger) BeginToolOperation(context.Context, string, string, int64, string, string, string) (bool, error) {
	m.begins++
	return !m.duplicate, nil
}
func (m *memoryToolLedger) FinishToolOperation(_ context.Context, _, _, status string) error {
	m.finishes++
	m.lastStatus = status
	return m.finishErr
}

func TestToolOperationGuardTreatsPersistFailureAsUnknown(t *testing.T) {
	ledger := &memoryToolLedger{finishErr: errors.New("database unavailable")}
	guard := newToolOperationGuard(ledger, "run-1", "owner-1", 1)
	err := guard.finish(context.Background(), true, "call-1", model.NewToolResult("done"), nil)
	if !errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("finish error = %v, want unknown", err)
	}
}

type sideEffectTestTool struct{}

func (sideEffectTestTool) Name() string        { return "side_effect" }
func (sideEffectTestTool) Description() string { return "test" }
func (sideEffectTestTool) Parameters() map[string]interface{} {
	return map[string]interface{}{"type": "object"}
}
func (sideEffectTestTool) ReadOnly() bool                     { return false }
func (sideEffectTestTool) GetTools() []map[string]interface{} { return nil }
func (sideEffectTestTool) Invoke(context.Context, map[string]interface{}) (*model.ToolResult, error) {
	return model.NewToolResult("ok"), nil
}

func TestToolOperationGuardRegistersSideEffectAndFinishes(t *testing.T) {
	ledger := &memoryToolLedger{}
	guard := newToolOperationGuard(ledger, "run-1", "owner-1", 1)
	registered, err := guard.begin(context.Background(), sideEffectTestTool{}, "side_effect", "call-1", map[string]interface{}{"x": "y"})
	if err != nil || !registered {
		t.Fatal(err)
	}
	if err := guard.finish(context.Background(), registered, "call-1", model.NewToolResult("ok"), nil); err != nil {
		t.Fatal(err)
	}
	if ledger.begins != 1 || ledger.finishes != 1 || ledger.lastStatus != "succeeded" {
		t.Fatalf("ledger = %+v", ledger)
	}
}

func TestToolOperationGuardStopsDuplicateAndUnknownOutcome(t *testing.T) {
	ledger := &memoryToolLedger{duplicate: true}
	guard := newToolOperationGuard(ledger, "run-1", "owner-1", 1)
	_, err := guard.begin(context.Background(), sideEffectTestTool{}, "side_effect", "call-1", map[string]interface{}{})
	if !errors.Is(err, ErrToolOperationDuplicate) {
		t.Fatalf("duplicate = %v", err)
	}
	if err := guard.finish(context.Background(), true, "call-1", nil, errors.New("network timeout")); !errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("unknown = %v", err)
	}
}
