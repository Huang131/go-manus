package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Huang131/go-manus/api/internal/agent/attachment"
	toolspkg "github.com/Huang131/go-manus/api/internal/agent/tools"
	"github.com/Huang131/go-manus/api/internal/llm"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/service"
	"github.com/Huang131/go-manus/api/internal/settings"
)

type adapterLLM struct {
	responses []*llmcore.LLMResponse
	requests  [][]llmcore.Message
	calls     int
}

func (m *adapterLLM) Invoke(_ context.Context, request *llm.LLMRequest) (*llmcore.LLMResponse, error) {
	m.calls++
	m.requests = append(m.requests, append([]llmcore.Message(nil), request.Messages...))
	if len(m.responses) == 0 {
		return &llmcore.LLMResponse{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"success\":true,\"result\":\"done\"}"}}, nil
	}
	response := m.responses[0]
	m.responses = m.responses[1:]
	return response, nil
}

func (m *adapterLLM) ModelName() string    { return "adapter-test" }
func (m *adapterLLM) Temperature() float64 { return 0 }
func (m *adapterLLM) MaxTokens() int       { return 1024 }

func adapterSettings() settings.AgentSettings { return settings.DefaultAgentSettings() }

func TestPlannerEngineAdapterConvertsCompletedFlow(t *testing.T) {
	adapter := &PlannerEngineAdapter{LLM: &adapterLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"message\":\"开始\",\"goal\":\"完成任务\",\"title\":\"任务\",\"language\":\"zh\",\"steps\":[{\"id\":\"step-1\",\"description\":\"执行\"}]}"}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"success\":true,\"result\":\"done\"}"}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "summary"}},
	}}}
	result, err := adapter.Execute(context.Background(), service.RunExecutionInput{
		RunID: "run-1", SessionID: "session-1", Settings: adapterSettings(),
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "do it"}},
		Tools:    []toolspkg.Tool{waitingOutcomeTool{}},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Kind != service.RunExecutionSucceeded || result.Text != "summary" {
		t.Fatalf("result = %+v, want succeeded summary", result)
	}
	if result.Snapshot.PlanID == "" || len(result.Snapshot.Steps) != 1 {
		t.Fatalf("snapshot = %+v, want one step", result.Snapshot)
	}
}

func TestPlannerEngineAdapterPersistsStreamingSummaryAsFinalText(t *testing.T) {
	summary := "# 文档总结\n\n" + strings.Repeat("这是完整的 Markdown 正文内容，用于确认长总结不会被截断。\n", 16)
	llm := &adapterStreamingLLM{adapterLLM: adapterLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: `{"message":"开始","goal":"完成","title":"任务","language":"zh","steps":[{"id":"step-1","description":"执行"}]}`}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: `{"success":true,"result":"步骤结果"}`}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: summary}},
	}}}
	publisher := &adapterEventPublisher{}
	adapter := &PlannerEngineAdapter{LLM: llm}
	result, err := adapter.Execute(context.Background(), service.RunExecutionInput{
		RunID: "run-summary", SessionID: "session-summary", Settings: adapterSettings(),
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "总结文档"}},
		Tools:    []toolspkg.Tool{waitingOutcomeTool{}}, EventPublisher: publisher,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Text != summary {
		t.Fatalf("final text = %q, want streamed summary", result.Text)
	}
	var completed string
	var deltas strings.Builder
	doneCount := 0
	for _, event := range publisher.snapshot() {
		if done, ok := event.(*model.MessageDoneEvent); ok {
			completed = done.Content
			doneCount++
		}
		if delta, ok := event.(*model.MessageDeltaEvent); ok {
			deltas.WriteString(delta.Delta)
		}
	}
	if doneCount != 1 || deltas.String() != summary {
		t.Fatalf("stream emitted %d completions and %q, want one complete summary", doneCount, deltas.String())
	}
	if completed != result.Text {
		t.Fatalf("persisted text = %q, streamed completion = %q", result.Text, completed)
	}
	summaryRequest := llm.requests[len(llm.requests)-1]
	if strings.Contains(summaryRequest[0].ContentText, "返回 JSON") {
		t.Fatal("summary system prompt still requires ReAct JSON output")
	}
}

type adapterStreamingLLM struct{ adapterLLM }

func (m *adapterStreamingLLM) Stream(ctx context.Context, request *llm.LLMRequest) (<-chan llmcore.LLMDelta, error) {
	response, err := m.adapterLLM.Invoke(ctx, request)
	if err != nil {
		return nil, err
	}
	content := []rune(response.Message.ContentText)
	chunkSize := (len(content) + 2) / 3
	ch := make(chan llmcore.LLMDelta, 4)
	for start := 0; start < len(content); start += chunkSize {
		end := start + chunkSize
		if end > len(content) {
			end = len(content)
		}
		ch <- llmcore.LLMDelta{ContentText: string(content[start:end])}
	}
	ch <- llmcore.LLMDelta{FinishReason: llmcore.FinishReasonStop}
	close(ch)
	return ch, nil
}

func TestPlannerEngineAdapterWaitingInputBuildsResumableQuestion(t *testing.T) {
	adapter := &PlannerEngineAdapter{LLM: &adapterLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"message\":\"开始\",\"goal\":\"确认\",\"title\":\"任务\",\"language\":\"zh\",\"steps\":[{\"id\":\"step-1\",\"description\":\"确认\",\"user_question\":\"请确认\"},{\"id\":\"step-2\",\"description\":\"确认后继续\"}]}"}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ToolCalls: []llmcore.ToolCall{{ID: "call-1", Type: "function", Function: llmcore.ToolCallFunction{Name: "waiting_tool_ask", Arguments: "{}"}}}}},
	}}}
	result, err := adapter.Execute(context.Background(), service.RunExecutionInput{
		RunID: "run-1", SessionID: "session-1", Settings: adapterSettings(),
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "do it"}},
		Snapshot: model.RunExecutionSnapshot{SnapshotRevision: 0},
		Tools:    []toolspkg.Tool{waitingOutcomeTool{}},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Kind != service.RunExecutionWaitingInput || result.Question == nil {
		t.Fatalf("result = %+v, want waiting question", result)
	}
	if result.Question.RunID != "run-1" || result.Question.SessionID != "session-1" {
		t.Fatalf("question ownership = %+v", result.Question)
	}
	if result.Question.CreatedAt.IsZero() || result.Question.CreatedAt.After(time.Now().UTC().Add(time.Second)) {
		t.Fatalf("question CreatedAt = %v, want current UTC timestamp", result.Question.CreatedAt)
	}
	if result.Snapshot.SnapshotRevision != 1 {
		t.Fatalf("snapshot revision = %d, want 1", result.Snapshot.SnapshotRevision)
	}
	if result.Snapshot.WaitingCheckpoint.QuestionMessageID != result.Question.ID {
		t.Fatalf("checkpoint = %+v, question = %+v", result.Snapshot.WaitingCheckpoint, result.Question)
	}
	if result.Snapshot.CurrentStepID != "step-1" || result.Snapshot.WaitingCheckpoint.StepID != "step-1" {
		t.Fatalf("waiting step = current %q checkpoint %q, want step-1", result.Snapshot.CurrentStepID, result.Snapshot.WaitingCheckpoint.StepID)
	}
}

func TestPlannerEngineAdapterMapsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	adapter := &PlannerEngineAdapter{LLM: &adapterLLM{}}
	result, err := adapter.Execute(ctx, service.RunExecutionInput{
		RunID: "run-1", SessionID: "session-1", Settings: adapterSettings(),
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "do it"}},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Kind != service.RunExecutionCancelled {
		t.Fatalf("result kind = %s, want cancelled", result.Kind)
	}
}

func TestPlannerEngineAdapterResumesWaitingPlanWithoutReplanning(t *testing.T) {
	llm := &adapterLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"success\":true,\"result\":\"已确认并执行\"}"}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "已完成"}},
	}}
	adapter := &PlannerEngineAdapter{LLM: llm}
	result, err := adapter.Execute(context.Background(), service.RunExecutionInput{
		RunID: "run-1", SessionID: "session-1", Settings: adapterSettings(),
		Snapshot: model.RunExecutionSnapshot{
			SnapshotRevision: 1,
			PlanID:           "plan-1",
			CurrentStepID:    "step-2",
			Steps: []model.RunStepSnapshot{
				{ID: "step-1", Description: "收集任务信息", Status: model.RunStepStatusCompleted, ResultSummary: "已收集信息"},
				{ID: "step-2", Description: "根据用户确认继续执行", Status: model.RunStepStatusRunning},
			},
			WaitingCheckpoint: &model.WaitingCheckpoint{QuestionMessageID: "question-1", StepID: "step-2", ResumeMode: model.ResumeModeContinueStep},
		},
		Messages: []llmcore.Message{
			{Role: model.RoleUser, ContentText: "帮我完成任务"},
			{Role: model.RoleAssistant, ContentText: "请确认继续"},
			{Role: model.RoleUser, ContentText: "我同意执行下一阶段"},
		},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Kind != service.RunExecutionSucceeded || result.Text != "已完成" {
		t.Fatalf("result = %+v, want resumed success", result)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls = %d, want 2 without replanning", llm.calls)
	}
	if countText(llm.requests[0], "我同意执行下一阶段") != 1 {
		t.Fatalf("step request duplicated resumed user input: %#v", llm.requests[0])
	}
}

type adapterEventPublisher struct {
	mu     sync.Mutex
	events []model.BaseEvent
	err    error
}

func (p *adapterEventPublisher) Publish(_ context.Context, _ string, event model.BaseEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
	return p.err
}

func (p *adapterEventPublisher) snapshot() []model.BaseEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]model.BaseEvent(nil), p.events...)
}

func TestPlannerEngineAdapterPublishesFlowEventsWithoutChangingResult(t *testing.T) {
	publisher := &adapterEventPublisher{err: context.DeadlineExceeded}
	adapter := &PlannerEngineAdapter{LLM: &adapterLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"message\":\"开始\",\"goal\":\"完成\",\"title\":\"任务\",\"language\":\"zh\",\"steps\":[{\"id\":\"step-1\",\"description\":\"执行\"}]}"}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"success\":true,\"result\":\"完成\"}"}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "总结"}},
	}}}
	result, err := adapter.Execute(context.Background(), service.RunExecutionInput{
		RunID: "run-1", SessionID: "session-1", Settings: adapterSettings(),
		Messages:       []llmcore.Message{{Role: model.RoleUser, ContentText: "执行"}},
		EventPublisher: publisher,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Kind != service.RunExecutionSucceeded || result.Text != "总结" {
		t.Fatalf("result = %+v, want successful result despite publisher error", result)
	}
	events := publisher.snapshot()
	if len(events) == 0 {
		t.Fatal("event publisher received no flow events")
	}
}

func TestPlannerEngineAdapterFailsOnTracePersistenceError(t *testing.T) {
	publisher := &adapterEventPublisher{err: service.ErrRunTracePersistence}
	adapter := &PlannerEngineAdapter{LLM: &adapterLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"message\":\"开始\",\"goal\":\"完成\",\"title\":\"任务\",\"language\":\"zh\",\"steps\":[{\"id\":\"step-1\",\"description\":\"执行\"}]}"}},
	}}}
	result, err := adapter.Execute(context.Background(), service.RunExecutionInput{
		RunID: "run-1", SessionID: "session-1", Settings: adapterSettings(),
		Messages:       []llmcore.Message{{Role: model.RoleUser, ContentText: "执行"}},
		EventPublisher: publisher,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Kind != service.RunExecutionFailed {
		t.Fatalf("result kind = %q, want %q", result.Kind, service.RunExecutionFailed)
	}
	if !errors.Is(result.Error, service.ErrRunTracePersistence) {
		t.Fatalf("result error = %v, want trace persistence error", result.Error)
	}
}

func TestPlannerEngineAdapterReturnsNonRecoverableFlowError(t *testing.T) {
	rateLimit := &llmcore.ProviderError{
		Kind:       llmcore.KindRateLimit,
		StatusCode: 429,
		Provider:   "deepseek",
		Model:      "deepseek-v4-flash",
		Message:    "account has reached the set usage limit",
	}
	adapter := &PlannerEngineAdapter{LLM: &adapterLLM{responses: nil}}
	// adapterLLM 默认不会返回错误，因此用专门的 LLM 注入 provider 错误。
	adapter.LLM = &failingAdapterLLM{err: rateLimit}

	result, err := adapter.Execute(context.Background(), service.RunExecutionInput{
		RunID: "run-1", SessionID: "session-1", Settings: adapterSettings(),
		Messages: []llmcore.Message{{Role: model.RoleUser, ContentText: "分析文档"}},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Kind != service.RunExecutionFailed {
		t.Fatalf("result kind = %q, want failed", result.Kind)
	}
	if result.Error == nil || !strings.Contains(result.Error.Error(), "usage limit") {
		t.Fatalf("result error = %v, want concrete provider error", result.Error)
	}
}

type failingAdapterLLM struct {
	err error
}

func (m *failingAdapterLLM) Invoke(context.Context, *llm.LLMRequest) (*llmcore.LLMResponse, error) {
	return nil, m.err
}

func (m *failingAdapterLLM) ModelName() string    { return "failing" }
func (m *failingAdapterLLM) Temperature() float64 { return 0 }
func (m *failingAdapterLLM) MaxTokens() int       { return 1024 }

func TestPlannerEngineAdapterPassesAttachmentContextToExecutionPrompt(t *testing.T) {
	llm := &adapterLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"message\":\"开始\",\"goal\":\"分析\",\"title\":\"任务\",\"language\":\"zh\",\"steps\":[{\"id\":\"step-1\",\"description\":\"分析附件\"}]}"}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "{\"success\":true,\"result\":\"已分析\"}"}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "总结"}},
	}}
	adapter := &PlannerEngineAdapter{LLM: llm}
	result, err := adapter.Execute(context.Background(), service.RunExecutionInput{
		RunID: "run-1", SessionID: "session-1", Settings: adapterSettings(),
		Messages:           []llmcore.Message{{Role: model.RoleUser, ContentText: "分析附件"}},
		AttachmentContexts: []attachment.FileContext{{Filename: "report.txt", Mode: attachment.ModeInline, Content: "关键结论：通过"}},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Kind != service.RunExecutionSucceeded || len(llm.requests) < 2 {
		t.Fatalf("result = %+v, requests = %d", result, len(llm.requests))
	}
	if countText(llm.requests[1], "关键结论：通过") == 0 {
		t.Fatalf("execution prompt omitted attachment context: %#v", llm.requests[1])
	}
}

func TestSnapshotFromPlanKeepsFirstIncompleteStepAsCurrent(t *testing.T) {
	plan := &model.Plan{
		ID: "plan-1",
		Steps: []model.PlanStep{
			{ID: "step-1", Description: "等待用户确认", Status: model.ExecutionStatusRunning, UserQuestion: "请确认"},
			{ID: "step-2", Description: "后续步骤", Status: model.ExecutionStatusPending},
		},
	}

	snapshot := snapshotFromPlan(plan, model.RunExecutionSnapshot{})

	if snapshot.CurrentStepID != "step-1" {
		t.Fatalf("current step = %q, want first incomplete step step-1", snapshot.CurrentStepID)
	}
}

func TestPlanStepErrorSurvivesExecutionSnapshotRoundTrip(t *testing.T) {
	plan := &model.Plan{ID: "plan-1", Steps: []model.PlanStep{{
		ID: "step-1", Description: "分析文档", Status: model.ExecutionStatusFailed,
		Result: "已读取部分内容", Error: "模型请求超时",
	}, {ID: "step-2", Description: "等待用户选择重试", Status: model.ExecutionStatusRunning}}}

	snapshot := snapshotFromPlan(plan, model.RunExecutionSnapshot{WaitingCheckpoint: &model.WaitingCheckpoint{
		QuestionMessageID: "question-1", StepID: "step-2", ResumeMode: model.ResumeModeContinueStep,
	}})
	restored, err := planFromSnapshot(snapshot)
	if err != nil {
		t.Fatalf("planFromSnapshot() error = %v", err)
	}
	if got := restored.Steps[0]; got.Result != "已读取部分内容" || got.Error != "模型请求超时" {
		t.Fatalf("restored step = %+v, want result and independent error", got)
	}
}

func countText(messages []llmcore.Message, text string) int {
	count := 0
	for _, message := range messages {
		count += strings.Count(message.ContentText, text)
	}
	return count
}
