package agent

import (
	"context"
	"errors"
	"testing"

	toolspkg "github.com/Huang131/go-manus/api/internal/agent/tools"
	"github.com/Huang131/go-manus/api/internal/llm"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/service"
	"github.com/Huang131/go-manus/api/internal/settings"
)

func TestExecutionBudgetRejectsCallsAfterRunLimit(t *testing.T) {
	budget := newExecutionBudget(model.RunExecutionSnapshot{}, settings.AgentSettings{MaxRunLLMCalls: 1, MaxRunToolCalls: 1, MaxRunTokens: 10})
	if err := budget.beforeLLM(context.Background()); err != nil {
		t.Fatalf("first LLM call = %v", err)
	}
	if err := budget.beforeLLM(context.Background()); !errors.Is(err, ErrRunBudgetExceeded) {
		t.Fatalf("second LLM call = %v, want budget error", err)
	}
	if err := budget.beforeTool(context.Background()); err != nil {
		t.Fatalf("first tool call = %v", err)
	}
	if err := budget.beforeTool(context.Background()); !errors.Is(err, ErrRunBudgetExceeded) {
		t.Fatalf("second tool call = %v, want budget error", err)
	}
	if err := budget.addTokens(11); !errors.Is(err, ErrRunBudgetExceeded) {
		t.Fatalf("token budget = %v, want budget error", err)
	}
}

func TestExecutionBudgetSnapshotCanBeRestoredAcrossWaitingRun(t *testing.T) {
	budget := newExecutionBudget(model.RunExecutionSnapshot{}, settings.AgentSettings{})
	_ = budget.beforeLLM(context.Background())
	_ = budget.beforeTool(context.Background())
	_ = budget.addTokens(37)
	snapshot := budget.snapshot()
	if snapshot.LLMCalls != 1 || snapshot.ToolCalls != 1 || snapshot.TotalTokens != 37 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	restored := newExecutionBudget(model.RunExecutionSnapshot{Budget: snapshot}, settings.AgentSettings{})
	if err := restored.beforeLLM(context.Background()); err != nil {
		t.Fatalf("restored budget unexpectedly failed = %v", err)
	}
	if got := restored.snapshot().LLMCalls; got != 2 {
		t.Fatalf("restored LLM calls = %d, want 2", got)
	}
}

func TestPlannerAdapterPersistsRunBudgetInSnapshot(t *testing.T) {
	settings := adapterSettings()
	settings.MaxRunLLMCalls = 10
	adapter := &PlannerEngineAdapter{LLM: &adapterLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: `{"message":"开始","goal":"完成","title":"任务","language":"zh","steps":[{"id":"step-1","description":"执行"}]}`}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: `{"success":true,"result":"done"}`}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "summary"}},
	}}}
	result, err := adapter.Execute(context.Background(), service.RunExecutionInput{
		RunID: "budget-run", SessionID: "budget-session", Settings: settings,
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "do it"}},
		Tools:    []toolspkg.Tool{waitingOutcomeTool{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Snapshot.Budget.LLMCalls < 3 {
		t.Fatalf("budget = %+v, want all LLM calls", result.Snapshot.Budget)
	}
}

func TestResponseTokenUsageEstimatesWhenProviderOmitsUsage(t *testing.T) {
	request := &llm.LLMRequest{Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "请读取订单并生成报告"}}}
	response := &llmcore.LLMResponse{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "报告已经生成"}}
	if got := responseTokenUsage(request, response); got <= 0 {
		t.Fatalf("estimated usage = %d, want positive estimate", got)
	}
}
