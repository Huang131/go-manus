package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Huang131/go-manus/api/internal/llm"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/service"
)

// 前两次调用完成计划和执行，最后一次调用模拟上游在不同阶段结束总结。
func TestPlannerEngineRequiresCompleteSummary(t *testing.T) {
	for _, tt := range []struct {
		name, text, reason string
		success            bool
	}{
		{"normal", "完整结论", "stop", true},
		{"unexpected EOF", "报告的前半部分", "", false},
		{"output limit", "报告的前半部分", "length", false},
		{"filtered", "部分内容", "content_filter", false},
		{"empty", "", "stop", false},
		{"whitespace", "  ", "stop", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				content, reason := tt.text, tt.reason
				switch calls.Add(1) {
				case 1:
					content, reason = `{"message":"开始","goal":"完成","title":"报告","language":"zh","steps":[{"id":"A","description":"分析"}]}`, "stop"
				case 2:
					content, reason = `{"success":true,"result":"分析完成"}`, "stop"
				}
				raw, _ := json.Marshal(content)
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", raw)
				if reason != "" {
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", reason)
				}
			}))
			defer srv.Close()
			provider := llm.NewOpenAIClient(&llm.OpenAIClientConfig{BaseURL: srv.URL, ModelName: "test", MaxTokens: 1024})
			publisher := &adapterEventPublisher{}
			result, err := (&PlannerEngineAdapter{LLM: provider}).Execute(t.Context(), service.RunExecutionInput{
				RunID: "run", SessionID: "session", Settings: adapterSettings(), EventPublisher: publisher,
				Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "生成报告"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			done := 0
			for _, event := range publisher.snapshot() {
				if event.GetType() == model.EventTypeMessageDone {
					done++
				}
			}
			if calls.Load() != 3 {
				t.Fatalf("requests=%d, want one summary", calls.Load())
			}
			if tt.success {
				if result.Kind != service.RunExecutionSucceeded || done != 1 || result.Text != tt.text {
					t.Fatalf("result=%+v done=%d", result, done)
				}
			} else if result.Kind != service.RunExecutionFailed || result.Error == nil || done != 0 || result.Text != "" {
				t.Fatalf("incomplete summary accepted: kind=%v err=%v done=%d text=%q", result.Kind, result.Error, done, result.Text)
			}
		})
	}
}

// 模型子请求耗尽重试次数时，父任务仍有效，应保留供应商错误而非触发取消。
func TestPlannerEngineChildTimeoutFailsRun(t *testing.T) {
	timeout := llmcore.NewProviderError(llmcore.KindTimeout, "test", "test", "timeout")
	timeout.Cause = context.DeadlineExceeded
	cfg := adapterSettings()
	cfg.MaxRetries = 1
	provider := &mockLLM{
		responses: []*llmcore.LLMResponse{{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: `{"message":"开始","goal":"完成","title":"报告","language":"zh","steps":[{"id":"A","description":"分析"}]}`}}},
		errs:      []error{nil, timeout, timeout},
	}
	result, err := (&PlannerEngineAdapter{LLM: provider}).Execute(t.Context(), service.RunExecutionInput{
		RunID: "run", SessionID: "session", Settings: cfg, Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "分析"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Kind != service.RunExecutionFailed || !errors.Is(result.Error, context.DeadlineExceeded) || len(provider.calls) != 3 {
		t.Fatalf("result=%v error=%v requests=%d", result.Kind, result.Error, len(provider.calls))
	}
}

func TestReActRejectsIncompleteNonStreamingSummary(t *testing.T) {
	for _, resp := range []*llmcore.LLMResponse{
		{Message: llmcore.Message{ContentText: "  "}},
		{Message: llmcore.Message{ContentText: "部分内容"}, FinishReason: llmcore.FinishReasonLength},
	} {
		provider := &mockLLM{responses: []*llmcore.LLMResponse{resp}}
		if got, _, err := NewReActAgent("session", adapterSettings(), provider, nil).Summarize(t.Context()); err == nil {
			t.Errorf("accepted incomplete summary %q", got)
		}
	}
}

func TestPlannerPreservesValidSummaryOfFailedStep(t *testing.T) {
	provider := &adapterLLM{responses: []*llmcore.LLMResponse{
		budgetResponse(orderPlan, 1000), budgetResponse(`{"success":false,"result":"无权限读取订单"}`, 1000),
		budgetResponse("请先开通查看订单权限", 1000),
	}}
	result, err := (&PlannerEngineAdapter{LLM: provider}).Execute(t.Context(), budgetInput())
	if err != nil || result.Kind != service.RunExecutionFailed || result.Text != "请先开通查看订单权限" {
		t.Fatalf("failed step summary lost: result=%+v err=%v", result, err)
	}
}
