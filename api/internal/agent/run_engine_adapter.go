package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/Huang131/go-manus/api/internal/llm"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/service"
	"github.com/Huang131/go-manus/api/pkg/logger"
	"github.com/google/uuid"
)

// PlannerEngineAdapter 将现有 PlannerReActFlow 适配为 RunExecutor 的 Engine 边界。
// 它只负责事件收集和领域结果转换，不直接写 Repository、Session 或 Redis。
type PlannerEngineAdapter struct {
	LLM            llm.LLM
	ToolOperations ToolOperationLedger
}

// Execute 启动一次 Flow，并把最终计划、等待问题或终态消息转换为 Run 结果。
func (a *PlannerEngineAdapter) Execute(ctx context.Context, input service.RunExecutionInput) (service.RunExecutionResult, error) {
	if a == nil || a.LLM == nil {
		return service.RunExecutionResult{Kind: service.RunExecutionFailed, Error: fmt.Errorf("planner engine LLM is nil")}, nil
	}
	flow := NewPlannerReActFlow(input.SessionID, input.Settings, a.LLM, input.Tools)
	flow.SetToolOperationLedger(a.ToolOperations, input.RunID, input.ExecutionOwner, input.ExecutionFence)
	budget := newExecutionBudget(input.Snapshot, input.Settings)
	flow.setExecutionBudget(budget)
	if input.Snapshot.WaitingCheckpoint != nil {
		plan, err := planFromSnapshot(input.Snapshot)
		if err != nil {
			return service.RunExecutionResult{Kind: service.RunExecutionFailed, Error: err}, nil
		}
		if err := flow.RestorePlan(plan, input.Messages); err != nil {
			return service.RunExecutionResult{Kind: service.RunExecutionFailed, Error: err}, nil
		}
	}
	message := lastUserMessage(input.Messages)
	if message == nil {
		return service.RunExecutionResult{Kind: service.RunExecutionFailed, Error: fmt.Errorf("run has no user message")}, nil
	}

	// 让进行中的模型和工具调用也能收到 Run 剩余时间的限制。
	runCtx, cancel := context.WithDeadlineCause(ctx, budget.deadline(), errRunDurationExceeded)
	defer cancel()
	for event := range flow.Invoke(runCtx, &TaskInput{Message: *message, AttachmentContexts: input.AttachmentContexts}) {
		// 执行器提交问题和检查点后再发布 wait，避免用户抢先回答。
		if event == nil || event.GetType() == model.EventTypeWait {
			continue
		}
		if input.EventPublisher != nil {
			// UI 回放允许缺少过程事件，检查点和终态仍由执行器单独持久化。
			if err := input.EventPublisher.Publish(runCtx, input.RunID, event); err != nil {
				logger.WarnContext(ctx, "发布 Run 事件失败", logger.String("run_id", input.RunID),
					logger.String("event_type", string(event.GetType())), logger.Err(err))
			}
		}
	}
	plan := flow.GetPlan()
	withBudget := func(result service.RunExecutionResult, errs ...error) (service.RunExecutionResult, error) {
		result.Snapshot.Budget = flow.BudgetSnapshot()
		if len(errs) > 0 {
			return result, errs[0]
		}
		return result, nil
	}
	// 上游取消优先。再核对耗时，防止最后一次调用在超时通知送达前返回成功。
	if ctx.Err() == nil && (context.Cause(runCtx) == errRunDurationExceeded || !time.Now().Before(budget.deadline())) {
		return withBudget(service.RunExecutionResult{
			Kind:     service.RunExecutionFailed,
			Snapshot: snapshotFromPlan(plan, input.Snapshot),
			Error:    errRunDurationExceeded,
		})
	}
	if ctx.Err() != nil || flow.GetStatus() == FlowStatusCancelled {
		return withBudget(service.RunExecutionResult{Kind: service.RunExecutionCancelled, Snapshot: snapshotFromPlan(plan, input.Snapshot)})
	}
	if flow.GetStatus() == FlowStatusFailed {
		return withBudget(service.RunExecutionResult{
			Kind:     service.RunExecutionFailed,
			Snapshot: snapshotFromPlan(plan, input.Snapshot),
			Text:     flow.summary,
			Error:    flow.Failure(),
		})
	}
	if plan == nil {
		return withBudget(service.RunExecutionResult{Kind: service.RunExecutionFailed, Error: fmt.Errorf("planner returned no plan")})
	}
	if flow.GetStatus() == FlowStatusWaiting {
		result, err := waitingResult(plan, input)
		return withBudget(result, err)
	}
	return withBudget(service.RunExecutionResult{
		Kind:     service.RunExecutionSucceeded,
		Snapshot: snapshotFromPlan(plan, input.Snapshot),
		Text:     flow.summary,
	})
}

func lastUserMessage(messages []llmcore.Message) *llmcore.Message {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == model.RoleUser {
			message := messages[i]
			return &message
		}
	}
	return nil
}

func snapshotFromPlan(plan *model.Plan, previous model.RunExecutionSnapshot) model.RunExecutionSnapshot {
	snapshot := previous.Clone()
	if plan == nil {
		return snapshot
	}
	snapshot.PlanID = plan.ID
	if snapshot.PlanID == "" {
		snapshot.PlanID = uuid.NewString()
	}
	snapshot.PlanTitle = plan.Title
	snapshot.PlanGoal = plan.Goal
	snapshot.PlanLanguage = plan.Language
	snapshot.PlanMessage = plan.Message
	// 每次都从当前计划推导执行位置，不能沿用上一版快照已经完成的步骤。
	snapshot.CurrentStepID = ""
	snapshot.Steps = make([]model.RunStepSnapshot, 0, len(plan.Steps))
	for _, step := range plan.Steps {
		status := model.RunStepStatusPending
		switch step.Status {
		case model.ExecutionStatusRunning:
			status = model.RunStepStatusRunning
		case model.ExecutionStatusCompleted:
			status = model.RunStepStatusCompleted
		case model.ExecutionStatusFailed:
			status = model.RunStepStatusFailed
		}
		snapshot.Steps = append(snapshot.Steps, model.RunStepSnapshot{ID: step.ID, Description: step.Description, Status: status, ResultSummary: step.Result, ErrorSummary: step.Error, ArtifactRefs: append([]string(nil), step.Attachments...)})
		// 当前步骤必须是计划中第一个未完成步骤。后续 pending 步骤只是
		// 执行队列，不能覆盖正在等待用户输入的步骤，否则恢复时会丢失问题上下文。
		if !step.Done() && snapshot.CurrentStepID == "" {
			snapshot.CurrentStepID = step.ID
		}
	}
	snapshot.SnapshotRevision = previous.SnapshotRevision + 1
	return snapshot
}

func planFromSnapshot(snapshot model.RunExecutionSnapshot) (*model.Plan, error) {
	if err := snapshot.ValidateWaitingInput(); err != nil {
		return nil, fmt.Errorf("restore execution snapshot: %w", err)
	}
	plan := &model.Plan{
		ID: snapshot.PlanID, Title: snapshot.PlanTitle, Goal: snapshot.PlanGoal,
		Language: snapshot.PlanLanguage, Message: snapshot.PlanMessage,
		Status: model.ExecutionStatusRunning, Steps: make([]model.PlanStep, 0, len(snapshot.Steps)),
	}
	if plan.Language == "" {
		plan.Language = "zh"
	}
	for _, step := range snapshot.Steps {
		status := model.ExecutionStatusPending
		switch step.Status {
		case model.RunStepStatusRunning:
			status = model.ExecutionStatusRunning
		case model.RunStepStatusCompleted:
			status = model.ExecutionStatusCompleted
		case model.RunStepStatusFailed:
			status = model.ExecutionStatusFailed
		}
		plan.Steps = append(plan.Steps, model.PlanStep{
			ID: step.ID, Description: step.Description, Status: status,
			Success: status == model.ExecutionStatusCompleted,
			Result:  step.ResultSummary, Error: step.ErrorSummary, Attachments: append([]string(nil), step.ArtifactRefs...),
		})
	}
	return plan, nil
}

func waitingResult(plan *model.Plan, input service.RunExecutionInput) (service.RunExecutionResult, error) {
	snapshot := snapshotFromPlan(plan, input.Snapshot)
	if snapshot.CurrentStepID == "" {
		return service.RunExecutionResult{Kind: service.RunExecutionFailed, Error: fmt.Errorf("waiting flow has no current step")}, nil
	}
	var step *model.PlanStep
	for i := range plan.Steps {
		if plan.Steps[i].ID == snapshot.CurrentStepID {
			step = &plan.Steps[i]
			break
		}
	}
	if step == nil || step.UserQuestion == "" {
		return service.RunExecutionResult{Kind: service.RunExecutionFailed, Error: fmt.Errorf("waiting flow has no question")}, nil
	}
	question := &model.RunMessage{
		ID:        uuid.NewString(),
		SessionID: input.SessionID,
		RunID:     input.RunID,
		Role:      model.RoleAssistant,
		Content:   step.UserQuestion,
		CreatedAt: time.Now().UTC(),
	}
	snapshot.WaitingCheckpoint = &model.WaitingCheckpoint{QuestionMessageID: question.ID, StepID: step.ID, ResumeMode: model.ResumeModeContinueStep}
	return service.RunExecutionResult{Kind: service.RunExecutionWaitingInput, Snapshot: snapshot, Question: question}, nil
}
