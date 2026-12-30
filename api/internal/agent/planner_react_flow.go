package agent

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"

	"github.com/Huang131/go-manus/api/internal/llm"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/settings"
	"github.com/bytedance/sonic"

	toolspkg "github.com/Huang131/go-manus/api/internal/agent/tools"

	"github.com/Huang131/go-manus/api/pkg/logger"
)

var errPlanStepFailed = errors.New("plan step failed")

// PlannerReActFlow 规划与执行流
type PlannerReActFlow struct {
	mu        sync.Mutex
	status    FlowStatus
	plan      *model.Plan
	failure   error
	summary   string // 仅在总结完整时写入，适配器等事件通道关闭后读取。
	sessionID string
	settings  settings.AgentSettings
	llm       llm.LLM
	tools     []toolspkg.Tool

	planner *PlannerAgent
	react   *ReActAgent
	budget  *executionBudget
}

// setExecutionBudget 注入一次 Run 共享的累计预算。Planner、ReAct 和总结共用同一计数器。
func (f *PlannerReActFlow) setExecutionBudget(budget *executionBudget) { f.budget = budget }

func (f *PlannerReActFlow) SetToolOperationLedger(ledger ToolOperationLedger, runID, owner string, fence int64) {
	guard := newToolOperationGuard(ledger, runID, owner, fence)
	f.planner.setToolOperationGuard(guard)
	f.react.setToolOperationGuard(guard)
}

func (f *PlannerReActFlow) BudgetSnapshot() model.RunExecutionBudget {
	if f.budget == nil {
		return model.RunExecutionBudget{}
	}
	return f.budget.snapshot()
}

// NewPlannerReActFlow 创建规划与执行流
func NewPlannerReActFlow(
	sessionID string,
	agentSettings settings.AgentSettings,
	llm llm.LLM,
	tools []toolspkg.Tool,
) *PlannerReActFlow {
	flow := &PlannerReActFlow{
		status:    FlowStatusIdle,
		plan:      nil,
		sessionID: sessionID,
		settings:  agentSettings,
		llm:       llm,
		tools:     tools,
	}

	// 创建 Planner 和 ReAct Agent
	flow.planner = NewPlannerAgent(sessionID, agentSettings, llm, tools)
	flow.react = NewReActAgent(sessionID, agentSettings, llm, tools)

	return flow
}

// setStatus 在加锁状态下迁移流状态
func (f *PlannerReActFlow) setStatus(s FlowStatus) {
	f.mu.Lock()
	f.status = s
	f.mu.Unlock()
}

// emitEvent 将事件发送给下游；请求取消后立即停止，避免消费者退出时阻塞 flow goroutine。
func (f *PlannerReActFlow) emitEvent(ctx context.Context, ch chan<- model.BaseEvent, event model.BaseEvent) bool {
	if ctx.Err() != nil {
		f.setStatus(FlowStatusCancelled)
		return false
	}
	select {
	case ch <- event:
		return true
	case <-ctx.Done():
		f.setStatus(FlowStatusCancelled)
		return false
	}
}

func (f *PlannerReActFlow) setPlan(plan *model.Plan) {
	f.mu.Lock()
	f.plan = plan
	f.mu.Unlock()
}

// setFailure 保存可对用户和持久化层展示的失败原因，避免终态 Run 丢失上游错误。
func (f *PlannerReActFlow) setFailure(err error) {
	f.mu.Lock()
	f.failure = err
	f.mu.Unlock()
}

// Failure 返回 Flow 的终态失败原因。
func (f *PlannerReActFlow) Failure() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failure
}

// RestorePlan 恢复等待输入 Run 的计划和上下文，并跳过重新规划阶段。
// 消息来自持久化 Run/Message 聚合，Flow 只负责装入运行期 memory。
func (f *PlannerReActFlow) RestorePlan(plan *model.Plan, messages []llmcore.Message) error {
	if plan == nil || len(plan.Steps) == 0 {
		return fmt.Errorf("resume plan is empty")
	}
	if plan.GetNextStep() == nil {
		return fmt.Errorf("resume plan has no pending step")
	}
	if err := f.planner.memory.MergeMessages(messages); err != nil {
		return fmt.Errorf("restore planner memory: %w", err)
	}
	// 当前用户回答会作为本轮 TaskInput 进入 ReAct；只恢复此前历史，避免重复注入。
	reactHistory := messages
	if len(messages) > 0 && messages[len(messages)-1].Role == model.RoleUser {
		reactHistory = messages[:len(messages)-1]
	}
	if err := f.react.memory.MergeMessages(reactHistory); err != nil {
		return fmt.Errorf("restore react memory: %w", err)
	}
	f.setPlan(plan)
	f.setStatus(FlowStatusWaiting)
	return nil
}

func (f *PlannerReActFlow) planSnapshot() *model.Plan {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plan == nil {
		return nil
	}
	encoded, err := sonic.Marshal(f.plan)
	if err != nil {
		return nil
	}
	var snapshot model.Plan
	if err := sonic.Unmarshal(encoded, &snapshot); err != nil {
		return nil
	}
	return &snapshot
}

// Invoke 运行流，返回事件流
func (f *PlannerReActFlow) Invoke(ctx context.Context, input *TaskInput) <-chan model.BaseEvent {
	ctx = withExecutionBudget(ctx, f.budget)
	ch := make(chan model.BaseEvent, 100)

	// 注入事件通道，让 agent 层工具调用事件（tool_calling/tool_called）进入事件流。
	// planner 不调用工具，注入仅为统一；react 的工具调用发生在 Invoke 内的 handleToolCall。
	f.planner.SetEventCh(ch)
	f.react.SetEventCh(ch)

	go func() {
		defer close(ch)
		defer f.stopShellWatches()

		// 兜底 recover：任何 panic 不能杀死整个进程，转为 error 事件让前端正常结束
		defer func() {
			if r := recover(); r != nil {
				logger.ErrorContext(ctx, "PlannerReActFlow panic，已恢复",
					logger.String("session_id", f.sessionID),
					logger.Any("panic", r),
					logger.String("stack", string(debug.Stack())))
				f.emitEvent(ctx, ch, model.NewErrorEvent(fmt.Sprintf("内部错误: %v", r)))
				if ctx.Err() != nil {
					f.setStatus(FlowStatusCancelled)
				} else {
					f.setStatus(FlowStatusFailed)
				}
			}
		}()

		logger.InfoContext(ctx, "PlannerReActFlow 开始执行",
			logger.String("session_id", f.sessionID),
			logger.String("message", input.Message.ContentText),
			logger.String("resume_status", string(f.currentStatus())))

		// 状态机循环：主循环只做调度，每个状态的处理逻辑在对应的 handleXxx 方法中。
		// 初始状态不强制重置：Waiting 表示上一轮在等用户输入，本轮 Invoke 携带新消息
		// 从 Waiting 恢复继续执行，而不是重新规划。
		for {
			if ctx.Err() != nil {
				f.setStatus(FlowStatusCancelled)
				return
			}
			status := f.currentStatus()
			var stop bool
			switch status {
			case FlowStatusIdle:
				stop = f.handleIdle()
			case FlowStatusPlanning:
				stop = f.handlePlanning(ctx, input, ch)
			case FlowStatusExecuting:
				stop = f.handleExecuting(ctx, input, ch)
			case FlowStatusWaiting:
				stop = f.handleWaiting()
			case FlowStatusUpdating:
				stop = f.handleUpdating(ctx, ch)
			case FlowStatusSummarizing:
				stop = f.handleSummarizing(ctx, ch)
			case FlowStatusCompleted:
				stop = f.handleCompleted(ctx, ch)
			case FlowStatusFailed:
				stop = f.handleFailed(ctx, ch)
			case FlowStatusCancelled:
				return
			default:
				logger.ErrorContext(ctx, "PlannerReActFlow 遇到未知状态，终止执行",
					logger.String("status", string(status)))
				_ = f.emitEvent(ctx, ch, model.NewErrorEvent("内部错误: 未知流状态"))
				return
			}
			if stop {
				return
			}
		}
	}()

	return ch
}

func (f *PlannerReActFlow) stopShellWatches() {
	f.planner.StopShellWatch()
	f.react.StopShellWatch()
}

// currentStatus 在加锁状态下读取流状态
func (f *PlannerReActFlow) currentStatus() FlowStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

// 各状态处理器返回 true 表示流应终止（goroutine 退出）。

// handleIdle 空闲 -> 规划
func (f *PlannerReActFlow) handleIdle() bool {
	f.setStatus(FlowStatusPlanning)
	return false
}

// handlePlanning 调用 Planner 创建计划并发出 title/message/plan 事件 -> 执行
func (f *PlannerReActFlow) handlePlanning(ctx context.Context, input *TaskInput, ch chan<- model.BaseEvent) bool {
	plan, planMsg, err := f.planner.CreatePlan(ctx, input)
	if err != nil {
		if ctx.Err() != nil {
			f.setStatus(FlowStatusCancelled)
			return true
		}
		logger.ErrorContext(ctx, "Planner 创建计划失败", logger.Err(err))
		f.setFailure(err)
		if !f.emitEvent(ctx, ch, model.NewErrorEvent(err.Error())) {
			return true
		}
		f.setStatus(FlowStatusFailed)
		return false
	}

	f.setPlan(plan)

	// 发送计划事件
	if !f.emitEvent(ctx, ch, model.NewTitleEvent(plan.Title)) {
		return true
	}
	// 与原项目对齐：把 plan.message 作为 assistant 消息发出。
	// 配合 json_object 模式 + 中文 prompt，planner 输出的 planMsg 已经是结构化中文，
	// 不会再泄露英文 CoT。
	if !f.emitEvent(ctx, ch, model.NewMessageEvent(model.RoleAssistant, planMsg)) ||
		!f.emitEvent(ctx, ch, model.NewPlanEvent(*plan, model.PlanEventStatusCreated)) {
		return true
	}

	logger.InfoContext(ctx, "Planner 创建计划成功",
		logger.String("session_id", f.sessionID),
		logger.Int("steps", len(plan.Steps)))

	f.setStatus(FlowStatusExecuting)
	return false
}

// handleExecuting 取出下一个步骤交给 ReActAgent 执行 -> 更新（或等待用户输入）
func (f *PlannerReActFlow) handleExecuting(ctx context.Context, input *TaskInput, ch chan<- model.BaseEvent) bool {
	plan := f.planSnapshot()
	if plan == nil || len(plan.Steps) == 0 {
		logger.WarnContext(ctx, "计划为空，无法进入执行阶段",
			logger.String("session_id", f.sessionID))
		if !f.emitEvent(ctx, ch, model.NewErrorEvent("计划为空，无法执行")) {
			return true
		}
		f.setFailure(fmt.Errorf("计划为空，无法执行"))
		f.setStatus(FlowStatusFailed)
		return false
	}

	step := plan.GetNextStep()
	if step == nil {
		logger.InfoContext(ctx, "所有步骤已执行完毕，进入总结阶段")
		f.setStatus(FlowStatusSummarizing)
		return false
	}

	// 更新计划状态
	plan.Status = model.ExecutionStatusRunning
	if !f.emitEvent(ctx, ch, model.NewStepEvent(*step, model.StepEventStatusStarted)) {
		return true
	}

	// 执行步骤
	logger.InfoContext(ctx, "ReActAgent 开始执行步骤",
		logger.String("step_id", step.ID),
		logger.String("description", step.Description))

	outcome, err := f.react.ExecuteStep(ctx, plan, step, input)
	if outcome != nil && outcome.Kind == OutcomeCancelled {
		f.setStatus(FlowStatusCancelled)
		return true
	}
	if outcome != nil && outcome.Kind == OutcomeWaitingInput {
		// 需要等待用户输入：先把步骤状态（含 UserQuestion）写回 flow，
		// 然后终止本轮 goroutine。flow 停在 Waiting，runner 继续等下一条输入；
		// 用户回复会触发下一轮 Invoke，从 Waiting -> Executing 用新消息继续当前计划。
		f.setPlan(plan)
		logger.InfoContext(ctx, "ReActAgent 等待用户输入",
			logger.String("question", step.UserQuestion))
		if !f.emitEvent(ctx, ch, model.NewMessageEvent(model.RoleAssistant, step.UserQuestion)) ||
			!f.emitEvent(ctx, ch, model.NewWaitEvent()) {
			return true
		}
		f.setStatus(FlowStatusWaiting)
		return true
	}
	if err != nil {
		if ctx.Err() != nil {
			f.setStatus(FlowStatusCancelled)
			return true
		}
		logger.ErrorContext(ctx, "ReActAgent 执行步骤失败", logger.Err(err))
		step.Status = model.ExecutionStatusFailed
		step.Error = err.Error()
		f.setPlan(plan)
		if !f.emitEvent(ctx, ch, model.NewStepEvent(*step, model.StepEventStatusFailed)) {
			return true
		}
		// 模型重试已耗尽，保留原始错误链，避免后续总结把超时或截断覆盖成普通步骤错误。
		if errors.Is(err, ErrRunBudgetExceeded) || errors.Is(err, ErrToolOutcomeUnknown) || errors.Is(err, ErrToolOperationDuplicate) || errors.Is(err, ErrToolOperationRejected) ||
			llmcore.IsNonRecoverableLLMError(err) || llmcore.IsKind(err, llmcore.KindTimeout) ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, llmcore.ErrIncompleteStream) {
			if !f.emitEvent(ctx, ch, model.NewErrorEvent(err.Error())) {
				return true
			}
			f.setFailure(err)
			f.setStatus(FlowStatusFailed)
			return false
		}
	} else if outcome != nil && outcome.Kind == OutcomeFatalFailure {
		// 步骤业务执行失败（模型返回 success=false 或 JSON 解析失败）：
		// Outcome 是控制信号，step 只保存供计划展示和恢复的领域状态。
		if !f.emitEvent(ctx, ch, model.NewStepEvent(*step, model.StepEventStatusFailed)) {
			return true
		}
	} else {
		if !f.emitEvent(ctx, ch, model.NewStepEvent(*step, model.StepEventStatusCompleted)) {
			return true
		}
	}
	// ExecuteStep 操作的是本轮快照，执行结果需要写回 flow，供后续更新计划和外部查询使用。
	f.setPlan(plan)

	f.setStatus(FlowStatusUpdating)
	return false
}

// handleWaiting 用户新消息触发下一轮 Invoke 后调用：等待 -> 继续执行当前计划。
// 只有新一轮 Invoke 的 goroutine 会进入此状态（等待路径会终止上一轮 goroutine），
// 因此这里不会用旧 input 重跑步骤。
func (f *PlannerReActFlow) handleWaiting() bool {
	f.setStatus(FlowStatusExecuting)
	return false
}

// handleUpdating 调用 Planner 根据最近完成的步骤更新计划 -> 执行
func (f *PlannerReActFlow) handleUpdating(ctx context.Context, ch chan<- model.BaseEvent) bool {
	plan := f.planSnapshot()
	if plan == nil {
		f.setFailure(fmt.Errorf("更新计划时计划为空"))
		f.setStatus(FlowStatusFailed)
		return false
	}
	step := plan.GetNextStep()
	if step == nil {
		// 没有未完成的步骤，进入总结阶段
		f.setStatus(FlowStatusSummarizing)
		return false
	}

	// 找到最近完成的步骤
	var completedStep *model.PlanStep
	for i := len(plan.Steps) - 1; i >= 0; i-- {
		if plan.Steps[i].Done() {
			completedStep = &plan.Steps[i]
			break
		}
	}

	if completedStep != nil {
		updatedPlan, err := f.planner.UpdatePlan(ctx, plan, completedStep)
		if err != nil {
			if ctx.Err() != nil {
				f.setStatus(FlowStatusCancelled)
				return true
			}
			// 旧计划可以兜底格式错误，但不能绕过整条 Run 的资源上限。
			if errors.Is(err, ErrRunBudgetExceeded) {
				f.setFailure(err)
				if !f.emitEvent(ctx, ch, model.NewErrorEvent(err.Error())) {
					return true
				}
				f.setStatus(FlowStatusFailed)
				return false
			}
			logger.WarnContext(ctx, "Planner 更新计划失败", logger.Err(err))
		} else {
			f.setPlan(updatedPlan)
			if !f.emitEvent(ctx, ch, model.NewPlanEvent(*updatedPlan, model.PlanEventStatusUpdated)) {
				return true
			}
		}
	}

	f.setStatus(FlowStatusExecuting)
	return false
}

// handleSummarizing 所有步骤完成后由 ReActAgent 产出总结 -> 完成
func (f *PlannerReActFlow) handleSummarizing(ctx context.Context, ch chan<- model.BaseEvent) bool {
	// 只有真正执行过步骤的计划才进入总结。
	// 空步骤计划如果流转到这里，说明上游已经出了结构化输出问题。
	plan := f.planSnapshot()
	if plan != nil && len(plan.Steps) > 0 {
		summary, emitted, err := f.react.Summarize(ctx)
		if err != nil {
			if ctx.Err() != nil {
				f.setStatus(FlowStatusCancelled)
				return true
			}
			logger.WarnContext(ctx, "ReActAgent 总结任务失败", logger.Err(err))
			f.setFailure(err)
			if !f.emitEvent(ctx, ch, model.NewErrorEvent(err.Error())) {
				return true
			}
			f.setStatus(FlowStatusFailed)
			return false
		}
		f.summary = summary
		if !emitted && !f.emitEvent(ctx, ch, model.NewMessageEvent(model.RoleAssistant, summary)) {
			return true
		}
	} else {
		logger.WarnContext(ctx, "跳过空步骤计划的总结阶段",
			logger.String("session_id", f.sessionID))
	}

	// 总结完成后按计划结果选择终态：含失败步骤进入 failed，否则 completed。
	if planHasFailedStep(plan) {
		if f.Failure() == nil {
			f.setFailure(planFailure(plan))
		}
		f.setStatus(FlowStatusFailed)
	} else {
		f.setStatus(FlowStatusCompleted)
	}
	return false
}

// planFailure 把步骤失败原因提升到 Run 终态，确保前端能看到具体错误而不是空 error_message。
func planFailure(plan *model.Plan) error {
	if plan == nil {
		return nil
	}
	for _, step := range plan.Steps {
		if step.Status != model.ExecutionStatusFailed {
			continue
		}
		if step.Error != "" {
			return errors.New(step.Error)
		}
		return fmt.Errorf("%w: %s", errPlanStepFailed, step.ID)
	}
	return nil
}

// handleCompleted 标记计划成功完成并发出终态事件；该状态必定终止流
func (f *PlannerReActFlow) handleCompleted(ctx context.Context, ch chan<- model.BaseEvent) bool {
	if plan := f.planSnapshot(); plan != nil {
		plan.Status = model.ExecutionStatusCompleted
		f.setPlan(plan)
		if !f.emitEvent(ctx, ch, model.NewPlanEvent(*plan, model.PlanEventStatusCompleted)) {
			return true
		}
	}
	return f.finish(ctx, ch)
}

// handleFailed 标记计划失败并发出终态事件；该状态必定终止流
func (f *PlannerReActFlow) handleFailed(ctx context.Context, ch chan<- model.BaseEvent) bool {
	if plan := f.planSnapshot(); plan != nil {
		plan.Status = model.ExecutionStatusFailed
		f.setPlan(plan)
		if !f.emitEvent(ctx, ch, model.NewPlanEvent(*plan, model.PlanEventStatusFailed)) {
			return true
		}
	}
	return f.finish(ctx, ch)
}

// finish 发出流结束事件并记录日志，是 completed/failed 两条终态路径的公共收尾。
func (f *PlannerReActFlow) finish(ctx context.Context, ch chan<- model.BaseEvent) bool {
	if !f.emitEvent(ctx, ch, model.NewDoneEvent()) {
		return true
	}
	status := f.currentStatus()
	logger.InfoContext(ctx, "PlannerReActFlow 执行结束",
		logger.String("session_id", f.sessionID),
		logger.String("flow_status", string(status)))
	logger.InfoContext(ctx, "metric.task_complete",
		logger.String("session_id", f.sessionID),
		logger.Bool("success", status == FlowStatusCompleted))
	return true
}

// planHasFailedStep 判断计划中是否存在执行失败的步骤，用于决定终态是 completed 还是 failed。
func planHasFailedStep(p *model.Plan) bool {
	if p == nil {
		return false
	}
	for i := range p.Steps {
		if p.Steps[i].Status == model.ExecutionStatusFailed {
			return true
		}
	}
	return false
}

// Done 返回流是否结束
func (f *PlannerReActFlow) Done() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status == FlowStatusCompleted || f.status == FlowStatusFailed || f.status == FlowStatusIdle
}

// GetStatus 返回当前状态
func (f *PlannerReActFlow) GetStatus() FlowStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

// GetPlan 返回当前计划
func (f *PlannerReActFlow) GetPlan() *model.Plan {
	return f.planSnapshot()
}
