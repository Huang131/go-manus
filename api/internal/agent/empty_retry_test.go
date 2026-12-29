package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/Huang131/go-manus/api/internal/llm"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
)

// mockLLM 用于测试的 LLM mock。
// 按 sequence 返回预置响应，索引越界返回 errEmptyLLM。
//
// 阶段 1d 改造点：req.Messages / req.Tools 改 llmcore 强类型。
// 深拷贝用 slice 内置 copy，不再做 map-by-map 拷贝。
type mockLLM struct {
	responses []*llmcore.LLMResponse
	errs      []error
	calls     []*llm.LLMRequest
}

func (m *mockLLM) Invoke(ctx context.Context, req *llm.LLMRequest) (*llmcore.LLMResponse, error) {
	// 深拷贝请求以避免后续 mutation 干扰断言
	dup := &llm.LLMRequest{
		Messages: append([]llmcore.Message{}, req.Messages...),
	}
	if req.Tools != nil {
		dup.Tools = append([]llmcore.ToolSpec{}, req.Tools...)
	}
	if req.ResponseFormat != nil {
		dup.ResponseFormat = req.ResponseFormat
	}
	if req.ToolChoice != "" {
		dup.ToolChoice = req.ToolChoice
	}
	m.calls = append(m.calls, dup)

	idx := len(m.calls) - 1
	if idx < len(m.errs) && m.errs[idx] != nil {
		return nil, m.errs[idx]
	}
	if idx < len(m.responses) && m.responses[idx] != nil {
		return m.responses[idx], nil
	}
	return nil, errors.New("mockLLM: no more responses")
}

func (m *mockLLM) ModelName() string    { return "mock" }
func (m *mockLLM) Temperature() float64 { return 0 }
func (m *mockLLM) MaxTokens() int       { return 0 }

// TestBaseAgent_InvokeWithEmptyRetry 验证：LLM 首次返回空 content 后，
// BaseAgent.invokeWithEmptyRetry 会注入 "AI 无响应内容，请继续。" 并重试，最终得到有效响应。
func TestBaseAgent_InvokeWithEmptyRetry(t *testing.T) {
	mock := &mockLLM{
		responses: []*llmcore.LLMResponse{
			{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: ""}},                  // 第 1 次：空内容
			{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: ""}},                  // 第 2 次：仍然空
			{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: `{"hello":"world"}`}}, // 第 3 次：成功
		},
	}

	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), mock, nil)

	resp, attempts, err := agent.invokeWithEmptyRetry(context.Background(), &llm.LLMRequest{
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "hi"}},
	}, 3)
	if err != nil {
		t.Fatalf("invokeWithEmptyRetry() error = %v", err)
	}
	if resp.Message.ContentText != `{"hello":"world"}` {
		t.Errorf("resp.Message.ContentText = %q, want non-empty JSON", resp.Message.ContentText)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
	if len(mock.calls) != 3 {
		t.Fatalf("LLM calls = %d, want 3", len(mock.calls))
	}

	// 校验：第二次调用时，messages 已注入 "AI 无响应内容，请继续。"
	second := mock.calls[1]
	found := false
	for _, msg := range second.Messages {
		if msg.Role == model.RoleUser && msg.ContentText == "AI 无响应内容，请继续。" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected retry message 'AI 无响应内容，请继续。' to be injected on 2nd call")
	}
}

// TestBaseAgent_InvokeWithEmptyRetry_AllEmpty 验证：超过 maxRetries 后返回错误。
func TestBaseAgent_InvokeWithEmptyRetry_AllEmpty(t *testing.T) {
	mock := &mockLLM{
		responses: []*llmcore.LLMResponse{
			{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: ""}},
			{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: ""}},
		},
	}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), mock, nil)

	_, _, err := agent.invokeWithEmptyRetry(context.Background(), &llm.LLMRequest{
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "hi"}},
	}, 2)
	if err == nil {
		t.Error("expected error when all responses are empty")
	}
}

// TestBaseAgent_InvokeWithEmptyRetry_FirstSuccess 验证：首次返回有效内容时不重试。
func TestBaseAgent_InvokeWithEmptyRetry_FirstSuccess(t *testing.T) {
	mock := &mockLLM{
		responses: []*llmcore.LLMResponse{
			{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: `{"ok":true}`}},
		},
	}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), mock, nil)

	resp, attempts, err := agent.invokeWithEmptyRetry(context.Background(), &llm.LLMRequest{
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "hi"}},
	}, 3)
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1", attempts)
	}
	if resp.Message.ContentText != `{"ok":true}` {
		t.Errorf("resp.Message.ContentText = %q", resp.Message.ContentText)
	}
}

func TestBaseAgentRetryPreservesIdenticalUserMessage(t *testing.T) {
	mock := &mockLLM{
		errs:      []error{errors.New("temporary")},
		responses: []*llmcore.LLMResponse{nil, {Message: llmcore.Message{ContentText: "最终回答"}}},
	}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), mock, nil)
	if _, err := agent.Invoke(context.Background(), "system", emptyLLMRetryPrompt); err != nil {
		t.Fatal(err)
	}
	got := agent.memory.GetMessages()
	if len(got) != 2 || got[0].ContentText != emptyLLMRetryPrompt || got[1].ContentText != "最终回答" {
		t.Fatalf("memory = %#v, want only real conversation messages", got)
	}
}

func TestBaseAgent_InvokeWithEmptyRetry_StopsOnCancellation(t *testing.T) {
	mock := &mockLLM{errs: []error{context.Canceled, context.Canceled, context.Canceled}}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), mock, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := agent.invokeWithEmptyRetry(ctx, &llm.LLMRequest{
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "hi"}},
	}, 3)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if len(mock.calls) != 1 {
		t.Fatalf("LLM calls = %d, want 1 after cancellation", len(mock.calls))
	}
}

func TestBaseAgent_InvokeWithEmptyRetry_RejectsLateSuccessAfterCancellation(t *testing.T) {
	mock := &mockLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "late success"}},
	}}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), mock, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := agent.invokeWithEmptyRetry(ctx, &llm.LLMRequest{
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "hi"}},
	}, 3)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if len(mock.calls) != 1 {
		t.Fatalf("LLM calls = %d, want 1 after cancellation", len(mock.calls))
	}
}

func TestBaseAgent_InvokeWithEmptyRetryStopsOnNonRecoverableProviderError(t *testing.T) {
	mock := &mockLLM{errs: []error{
		&llmcore.ProviderError{Kind: llmcore.KindRateLimit, StatusCode: 429, Message: "inference exceeds tpm limit"},
	}}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), mock, nil)

	_, attempts, err := agent.invokeWithEmptyRetry(context.Background(), &llm.LLMRequest{
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "hi"}},
	}, 3)

	if err == nil || !llmcore.IsNonRecoverableLLMError(err) {
		t.Fatalf("error = %v, want non-recoverable provider error", err)
	}
	if attempts != 1 || len(mock.calls) != 1 {
		t.Fatalf("attempts = %d, calls = %d, want one attempt", attempts, len(mock.calls))
	}
}

func TestBaseAgentRetryKeepsOriginalQueryAndToolHistory(t *testing.T) {
	mock := &mockLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ToolCalls: []llmcore.ToolCall{{
			ID: "call-1", Function: llmcore.ToolCallFunction{Name: "unknown", Arguments: "{}"},
		}}}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "done"}},
	}}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), mock, nil)
	if _, err := agent.Invoke(context.Background(), "system", "original"); err != nil {
		t.Fatal(err)
	}
	if len(mock.calls) != 3 {
		t.Fatalf("call count = %d", len(mock.calls))
	}
	retry := mock.calls[1].Messages
	if len(retry) != 4 || retry[1].ContentText != "original" || retry[3].ContentText != emptyLLMRetryPrompt {
		t.Fatalf("retry = %+v", retry)
	}
	for _, history := range [][]llmcore.Message{mock.calls[2].Messages[1:], agent.memory.GetMessages()} {
		if len(history) < 3 || history[0].ContentText != "original" || len(history[1].ToolCalls) != 1 || history[2].ToolCallID != "call-1" {
			t.Fatalf("retry messages leaked into tool history: %+v", history)
		}
	}
}
