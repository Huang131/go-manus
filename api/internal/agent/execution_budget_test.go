package agent

import (
	"context"
	"errors"
	"testing"
	"time"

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

func budgetInput() service.RunExecutionInput {
	return service.RunExecutionInput{
		RunID: "budget-run", SessionID: "session", Settings: adapterSettings(),
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "汇总订单"}},
	}
}

func budgetResponse(content string, tokens int) *llmcore.LLMResponse {
	return &llmcore.LLMResponse{
		Message: llmcore.Message{Role: model.RoleAssistant, ContentText: content},
		Usage:   llmcore.Usage{TotalTokens: tokens}, FinishReason: llmcore.FinishReasonStop,
	}
}

const (
	orderPlan = `{"message":"准备分析","language":"zh","steps":[{"id":"A","description":"统计订单"}]}`
	orderStep = `{"success":true,"result":"共 8 单"}`
)

func TestPlannerStopsOnReplanBudgetOverrun(t *testing.T) {
	input := budgetInput()
	input.Settings.MaxRunTokens = 10000
	provider := &adapterLLM{responses: []*llmcore.LLMResponse{
		budgetResponse(`{"message":"开始","language":"zh","steps":[{"id":"A","description":"查订单"},{"id":"B","description":"发报告"}]}`, 1000),
		budgetResponse(orderStep, 1000),
		budgetResponse(`{"steps":[]}`, 9000),
		budgetResponse(orderStep, 1000),
		budgetResponse("发送完毕", 1000),
	}}
	result, err := (&PlannerEngineAdapter{LLM: provider}).Execute(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if result.Kind != service.RunExecutionFailed || !errors.Is(result.Error, ErrRunBudgetExceeded) ||
		provider.calls != 3 || result.Snapshot.Budget.TotalTokens != 11000 || result.Snapshot.CurrentStepID != "B" || result.Text != "" {
		t.Fatalf("replan overrun: calls=%d result=%+v", provider.calls, result)
	}
}

func TestBudgetAllowsLastTokenButNoFurtherCalls(t *testing.T) {
	input := budgetInput()
	input.Settings.MaxRunTokens = 3000
	provider := &adapterLLM{responses: []*llmcore.LLMResponse{
		budgetResponse(orderPlan, 1000), budgetResponse(orderStep, 1000), budgetResponse("共 8 单", 1000),
	}}
	result, err := (&PlannerEngineAdapter{LLM: provider}).Execute(t.Context(), input)
	if err != nil || result.Kind != service.RunExecutionSucceeded || result.Snapshot.Budget.TotalTokens != 3000 {
		t.Fatalf("last token should be usable: result=%+v err=%v", result, err)
	}
	budget := newExecutionBudget(result.Snapshot, input.Settings)
	if err := budget.beforeLLM(t.Context()); !errors.Is(err, ErrRunBudgetExceeded) || budget.snapshot().LLMCalls != 3 {
		t.Fatalf("exhausted budget accepted new request: err=%v snapshot=%+v", err, budget.snapshot())
	}
}

func TestPlannerCountsTruncatedSummaryWithoutSavingPlanMessage(t *testing.T) {
	last := budgetResponse("半份报告", 1200)
	last.FinishReason = llmcore.FinishReasonLength
	provider := &adapterLLM{responses: []*llmcore.LLMResponse{
		budgetResponse(orderPlan, 1000), budgetResponse(orderStep, 1000), last,
	}}
	result, err := (&PlannerEngineAdapter{LLM: provider}).Execute(t.Context(), budgetInput())
	if err != nil {
		t.Fatal(err)
	}
	if result.Kind != service.RunExecutionFailed || !errors.Is(result.Error, llmcore.ErrIncompleteStream) ||
		result.Text != "" || result.Snapshot.Budget.TotalTokens != 3200 {
		t.Fatalf("truncated summary: text=%q tokens=%d error=%v", result.Text, result.Snapshot.Budget.TotalTokens, result.Error)
	}
}

type usageStream struct {
	adapterLLM
	deltas <-chan llmcore.LLMDelta
}

func (m *usageStream) Stream(context.Context, *llm.LLMRequest) (<-chan llmcore.LLMDelta, error) {
	return m.deltas, nil
}

func TestBudgetCountsLastUsageOnceOnStreamFailure(t *testing.T) {
	for _, last := range []llmcore.LLMDelta{
		{FinishReason: llmcore.FinishReasonLength},
		{Error: "unexpected EOF"},
	} {
		last.Usage = &llmcore.Usage{TotalTokens: 1200}
		ch := make(chan llmcore.LLMDelta, 2)
		ch <- llmcore.LLMDelta{ContentText: "部分结果", Usage: &llmcore.Usage{TotalTokens: 20}}
		ch <- last
		close(ch)
		budget := newExecutionBudget(model.RunExecutionSnapshot{}, adapterSettings())
		ctx := withExecutionBudget(t.Context(), budget)
		react := NewReActAgent("session", adapterSettings(), &usageStream{deltas: ch}, nil)
		_, _, err := react.Summarize(ctx)
		if !errors.Is(err, llmcore.ErrIncompleteStream) || budget.snapshot().TotalTokens != 1200 {
			t.Errorf("last=%+v err=%v budget=%+v", last, err, budget.snapshot())
		}
	}
}

func TestBudgetCountsUsageReceivedBeforeStreamCancellation(t *testing.T) {
	ch := make(chan llmcore.LLMDelta)
	budget := newExecutionBudget(model.RunExecutionSnapshot{}, adapterSettings())
	ctx, cancel := context.WithCancel(withExecutionBudget(t.Context(), budget))
	defer cancel()
	// 无缓冲发送确认消费端已收到用量，再取消；上游故意不关闭流。
	go func() {
		select {
		case ch <- llmcore.LLMDelta{Usage: &llmcore.Usage{TotalTokens: 1200}}:
			cancel()
		case <-ctx.Done():
		}
	}()
	react := NewReActAgent("session", adapterSettings(), &usageStream{deltas: ch}, nil)
	summary, _, err := react.Summarize(ctx)
	if !errors.Is(err, context.Canceled) || summary != "" || budget.snapshot().TotalTokens != 1200 {
		t.Fatalf("cancelled stream: summary=%q err=%v budget=%+v", summary, err, budget.snapshot())
	}
}

type slowSummaryLLM struct{ adapterLLM }

func (m *slowSummaryLLM) Invoke(ctx context.Context, req *llm.LLMRequest) (*llmcore.LLMResponse, error) {
	if m.calls == 2 {
		// 模型只在收到剩余时长对应的截止时间后才阻塞，旧实现不会卡死测试。
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= time.Second {
			<-ctx.Done()
			return budgetResponse("超时返回", 50), ctx.Err()
		}
	}
	return m.adapterLLM.Invoke(ctx, req)
}

func TestPlannerCancelsInFlightSummaryAtRemainingRunDeadline(t *testing.T) {
	input := budgetInput()
	input.Settings.MaxRunDurationSeconds = 30
	input.Snapshot.Budget.ElapsedMilliseconds = 29000
	provider := &slowSummaryLLM{adapterLLM{responses: []*llmcore.LLMResponse{
		budgetResponse(orderPlan, 1000), budgetResponse(orderStep, 1000), budgetResponse("完整报告", 1000),
	}}}
	result, err := (&PlannerEngineAdapter{LLM: provider}).Execute(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if result.Kind != service.RunExecutionFailed || !errors.Is(result.Error, ErrRunBudgetExceeded) || result.Text != "" ||
		result.Snapshot.Budget.LLMCalls != 3 || result.Snapshot.Budget.TotalTokens != 2050 || result.Snapshot.Budget.ElapsedMilliseconds < 30000 {
		t.Fatalf("deadline: kind=%v error=%v budget=%+v", result.Kind, result.Error, result.Snapshot.Budget)
	}
}
