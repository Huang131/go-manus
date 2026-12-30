package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"

	"github.com/Huang131/go-manus/api/internal/jsonx"
	"github.com/Huang131/go-manus/api/internal/llm"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/sandbox"
	"github.com/Huang131/go-manus/api/internal/settings"

	toolspkg "github.com/Huang131/go-manus/api/internal/agent/tools"

	"github.com/Huang131/go-manus/api/pkg/logger"
)

// BaseAgent Agent 基类
type BaseAgent struct {
	name             string // 角色名"planner"/"react"
	sessionID        string
	settings         settings.AgentSettings
	llm              llm.LLM
	tools            []toolspkg.Tool
	memory           Memory
	contextBuilder   *ContextBuilder
	toolRegistry     *toolspkg.ToolRegistry
	toolGuard        *toolOperationGuard
	jsonParser       jsonx.JSONParser
	eventCh          chan<- model.BaseEvent // 事件输出通道（由 Flow 注入，nil 时静默）
	shellWatchMu     sync.Mutex
	shellWatchCancel context.CancelFunc
	shellWatchDone   <-chan struct{}
}

func (a *BaseAgent) setToolOperationGuard(guard *toolOperationGuard) { a.toolGuard = guard }

// NewBaseAgent 创建基础 Agent
func NewBaseAgent(name, sessionID string, agentSettings settings.AgentSettings, llm llm.LLM, tools []toolspkg.Tool) *BaseAgent {
	registry := toolspkg.NewToolRegistry()
	for _, tool := range tools {
		registry.Register(tool)
	}

	// 默认使用带修复功能的 JSON 解析器
	jsonParser := jsonx.NewRepairJSONParser()

	return &BaseAgent{
		name:           name,
		sessionID:      sessionID,
		settings:       agentSettings,
		llm:            llm,
		tools:          tools,
		memory:         NewSimpleMemory(),
		contextBuilder: NewContextBuilder(ContextPolicy{}),
		toolRegistry:   registry,
		jsonParser:     jsonParser,
	}
}

// formatRepairTypes 将修复步骤列表格式化为逗号分隔的字符串
func formatRepairTypes(repairs []jsonx.Repair) string {
	if len(repairs) == 0 {
		return ""
	}
	types := make([]string, 0, len(repairs))
	for _, r := range repairs {
		types = append(types, r.Type)
	}
	return strings.Join(types, ",")
}

// SetEventCh 注入事件输出通道（Flow 创建事件流后调用）
func (a *BaseAgent) SetEventCh(ch chan<- model.BaseEvent) {
	a.eventCh = ch
}

// emitEvent 向事件通道发送事件，通道未注入时静默跳过。
// Flow 在关闭事件通道前停止所有后台 watcher，保证发送方生命周期不越界。
func (a *BaseAgent) emitEvent(ctx context.Context, ev model.BaseEvent) {
	if a.eventCh == nil {
		return
	}
	select {
	case a.eventCh <- ev:
	case <-ctx.Done():
	}
}

// Name 返回 Agent 名称
func (a *BaseAgent) Name() string {
	return a.name
}

// SessionID 返回会话 ID
func (a *BaseAgent) SessionID() string {
	return a.sessionID
}

// AddMemory 添加记忆
func (a *BaseAgent) AddMemory(ctx context.Context, msg llmcore.Message) error {
	return a.memory.Add(msg)
}

// buildConversationMessages 暂时保留完整历史。这里还不知道路由将使用哪个模型，提前裁剪会丢失可用上下文。
func (a *BaseAgent) buildConversationMessages(systemPrompt, query string) []llmcore.Message {
	history := a.memory.GetMessages()
	messages := make([]llmcore.Message, 0, len(history)+2)
	if systemPrompt != "" {
		messages = append(messages, llmcore.Message{Role: model.RoleSystem, ContentText: systemPrompt})
	}
	messages = append(messages, history...)
	return append(messages, llmcore.Message{Role: model.RoleUser, ContentText: query})
}

// prepareLLMRequest 让动态模型在选定后裁剪，固定客户端继续使用本地策略。
func (a *BaseAgent) prepareLLMRequest(request *llm.LLMRequest) (*llm.LLMRequest, error) {
	if request == nil {
		return nil, fmt.Errorf("LLM request is nil")
	}
	prepared := *request
	switch a.llm.(type) {
	case *llm.RoutedLLM, *llm.DynamicLLM:
		prepared.CompactMessages = func(window, output int) ([]llmcore.Message, error) {
			policy := a.contextBuilder.policy
			if window > 0 {
				policy.MaxContextTokens = window
			}
			policy.OutputReserveTokens = output
			return NewContextBuilder(policy).Compact(request.Messages, request.Tools)
		}
	default:
		messages, err := a.contextBuilder.Compact(request.Messages, request.Tools)
		if err != nil {
			return nil, err
		}
		prepared.Messages = messages
	}
	return &prepared, nil
}

// 本地预算错误不会因重复提交而消失，重试可能让模型失去原始问题。
func shouldStopLLMRetry(err error) bool {
	return errors.Is(err, ErrContextLimitExceeded) || errors.Is(err, ErrInvalidContextPolicy) || errors.Is(err, ErrRunBudgetExceeded) ||
		llmcore.IsKind(err, llmcore.KindContextLimit) || llmcore.IsNonRecoverableLLMError(err)
}

const emptyLLMRetryPrompt = "AI 无响应内容，请继续。"

// retryMessages 仅为当前请求追加重试提示，禁止写入原始对话的底层数组。
func retryMessages(messages []llmcore.Message) []llmcore.Message {
	return append(messages[:len(messages):len(messages)],
		llmcore.Message{Role: model.RoleAssistant},
		llmcore.Message{Role: model.RoleUser, ContentText: emptyLLMRetryPrompt},
	)
}

// mergeMemory 仅合并本轮新增的用户消息、工具交互和模型回答。
func (a *BaseAgent) mergeMemory(ctx context.Context, msgs []llmcore.Message) {
	if err := a.memory.MergeMessages(msgs); err != nil {
		logger.ErrorContext(ctx, "记忆合并失败", logger.Err(err))
	}
}

// GetToolsForLLM 获取 LLM 可用的工具（阶段 1d：返回 llmcore.ToolSpec 强类型）
func (a *BaseAgent) GetToolsForLLM() []llmcore.ToolSpec {
	return a.toolRegistry.GetToolsForLLM()
}

// OutcomeKind 是 Engine 对外暴露的唯一控制结果。
type OutcomeKind string

const (
	OutcomeCompleted    OutcomeKind = "completed"
	OutcomeWaitingInput OutcomeKind = "waiting_input"
	OutcomeFatalFailure OutcomeKind = "fatal_failure"
	OutcomeCancelled    OutcomeKind = "cancelled"
)

// WaitingInput 描述 Engine 请求用户补充的信息。
type WaitingInput struct {
	Question        string
	Attachments     []string
	SuggestTakeover string
	StepID          string
}

// StepOutcome 是 Engine 与 Flow 之间的唯一结果契约。
type StepOutcome struct {
	Kind        OutcomeKind
	Text        string
	Waiting     *WaitingInput
	Failure     error
	Attachments []string
}

// InvokeResult ReAct 循环的返回结果。
type InvokeResult struct {
	// Content LLM 返回的文本内容
	Content string
	// ToolCall 是否调用了工具
	ToolCall bool
	// Outcome 是本轮执行结果。
	Outcome StepOutcome
}

// invokeWithEmptyRetry 调用 LLM，当返回空 content 时自动注入重试提示
// 并重试，对齐 mooc-manus 的 base.py retry-injection 逻辑。
// 返回最终响应与实际调用次数（成功即停止，不超过 maxRetries 次）。
//
// 参数 maxRetries 表示最多尝试次数（含首次）。例如 maxRetries=3 表示最多重试 2 次。
func (a *BaseAgent) invokeWithEmptyRetry(ctx context.Context, req *llm.LLMRequest, maxRetries int) (*llmcore.LLMResponse, int, error) {
	if maxRetries < 1 {
		maxRetries = 1
	}

	var lastErr error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		current := *req
		if attempt > 1 {
			current.Messages = retryMessages(req.Messages)
		}
		prepared, err := a.prepareLLMRequest(&current)
		if err != nil {
			return nil, attempt, err
		}
		resp, err := a.invokeLLM(ctx, prepared, false)
		if err != nil {
			if ctx.Err() != nil {
				return nil, attempt, ctx.Err()
			}
			if shouldStopLLMRetry(err) {
				return nil, attempt, err
			}
			lastErr = err
			continue
		}
		if resp.Message.ContentText != "" {
			return resp, attempt, nil
		}
		lastErr = nil
		logger.WarnContext(ctx, "LLM 返回空内容，执行重试",
			logger.String("session_id", a.sessionID),
			logger.String("agent", a.name),
			logger.Int("attempt", attempt))
	}

	if lastErr != nil {
		return nil, maxRetries, lastErr
	}
	return nil, maxRetries, fmt.Errorf("LLM 连续 %d 次返回空内容", maxRetries)
}

// invokeLLM 优先消费 provider 的 token stream，并在事件通道中发布增量；
// 不支持流式的 mock/适配器继续走 Invoke，保证 Agent 接口保持兼容。
// 增量只携带文本，不暴露 reasoning，工具参数仍由聚合后的完整响应处理。
func (a *BaseAgent) invokeLLM(ctx context.Context, req *llm.LLMRequest, publishDeltas bool) (*llmcore.LLMResponse, error) {
	resp, _, err := a.invokeLLMWithEmission(ctx, req, publishDeltas)
	return resp, err
}

// invokeLLMWithEmission 与 invokeLLM 相同，但额外返回本次调用是否已经向事件流发布文本增量。
// 总结阶段据此避免同时发送 message_delta/message_done 和重复的 message 事件。
func (a *BaseAgent) invokeLLMWithEmission(ctx context.Context, req *llm.LLMRequest, publishDeltas bool) (*llmcore.LLMResponse, bool, error) {
	budget := executionBudgetFromContext(ctx)
	if budget != nil {
		if err := budget.beforeLLM(ctx); err != nil {
			return nil, false, err
		}
	}
	streaming, ok := a.llm.(llm.StreamingLLM)
	if !ok {
		resp, err := a.llm.Invoke(ctx, req)
		// 计费依据是已收到的响应，输出校验、上游报错或取消都不能抹掉用量。
		if budget != nil && resp != nil {
			if budgetErr := budget.addTokens(responseTokenUsage(req, resp)); budgetErr != nil {
				return nil, false, budgetErr
			}
		}
		if err == nil && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if err == nil {
			err = validateModelOutput(resp, false)
		}
		return resp, false, err
	}

	deltas, err := streaming.Stream(ctx, req)
	if err != nil {
		return nil, false, err
	}
	if deltas == nil {
		return nil, false, fmt.Errorf("LLM 流式响应通道为空")
	}
	all := make([]llmcore.LLMDelta, 0, 16)
	messageID := uuid.NewString()
	sequence := 0
	hasText := false
	var streamErr error

streamLoop:
	for {
		// 某些 provider 在取消后不会及时关闭响应流；不能用 range 等待其关闭，
		// 否则上层取消请求会被上游连接生命周期拖住。
		if ctx.Err() != nil {
			break streamLoop
		}
		var delta llmcore.LLMDelta
		var ok bool
		select {
		case <-ctx.Done():
			break streamLoop
		case delta, ok = <-deltas:
			if !ok {
				break streamLoop
			}
		}
		if delta.Error != "" {
			if delta.Usage != nil {
				all = append(all, llmcore.LLMDelta{Usage: delta.Usage})
			}
			if streamErr == nil {
				streamErr = delta.Cause
				if streamErr == nil {
					streamErr = fmt.Errorf("%w: %s", llmcore.ErrIncompleteStream, delta.Error)
				}
			}
			continue
		}
		all = append(all, delta)
		if publishDeltas && delta.ContentText != "" {
			hasText = true
			sequence++
			a.emitEvent(ctx, model.NewMessageDeltaEvent(messageID, delta.ContentText, sequence))
		}
	}
	// 流式 usage 是本次调用的累计值，只结算一次。中断时也保留已收到的用量。
	resp := llmcore.MergeDeltas(a.llm.ModelName(), all)
	if budget != nil && len(all) > 0 {
		if err := budget.addTokens(responseTokenUsage(req, resp)); err != nil {
			return nil, false, err
		}
	}
	if streamErr != nil {
		return nil, false, fmt.Errorf("LLM 流式调用失败: %w", streamErr)
	}
	// ctx 取消/超时时流会被静默截断：此时 all 里只有半截内容，
	// 不能当成完整回复合并进记忆或发给调用方。
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := validateModelOutput(resp, true); err != nil {
		return nil, false, err
	}
	if publishDeltas && hasText && resp.FinishReason == llmcore.FinishReasonStop && strings.TrimSpace(resp.Message.ContentText) != "" {
		a.emitEvent(ctx, model.NewMessageDoneEvent(messageID, resp.Message.ContentText, resp.FinishReason))
	}
	return resp, publishDeltas && hasText, nil
}

func responseTokenUsage(req *llm.LLMRequest, resp *llmcore.LLMResponse) int {
	if resp == nil {
		return 0
	}
	if resp.Usage.TotalTokens > 0 {
		return resp.Usage.TotalTokens
	}
	// Provider 未返回 usage 时使用本地近似值，至少避免缺少计费字段时预算完全失效。
	requestBytes, _ := sonic.Marshal(req)
	responseBytes, _ := sonic.Marshal(resp.Message)
	return approximateTokens(string(requestBytes)) + approximateTokens(string(responseBytes))
}

// validateModelOutput 在解析 JSON、执行工具或发送完成事件前拒绝截断输出。
// 非流式适配器允许省略结束原因，流式适配器必须明确报告结束原因。
func validateModelOutput(resp *llmcore.LLMResponse, streaming bool) error {
	if resp == nil {
		return llmcore.ErrIncompleteStream
	}
	switch resp.FinishReason {
	case "":
		if !streaming {
			return nil
		}
		return llmcore.ErrIncompleteStream
	case llmcore.FinishReasonStop:
		return nil
	case llmcore.FinishReasonToolCalls:
		if len(resp.Message.ToolCalls) == 0 {
			return fmt.Errorf("%w: 缺少工具调用", llmcore.ErrIncompleteStream)
		}
		return nil
	case llmcore.FinishReasonLength:
		return fmt.Errorf("%w: 达到输出长度上限", llmcore.ErrIncompleteStream)
	default:
		return fmt.Errorf("%w: 结束原因 %q", llmcore.ErrIncompleteStream, resp.FinishReason)
	}
}

// ToolCallResult 工具调用结果
type ToolCallResult struct {
	// ToolCallID 工具调用 ID
	ToolCallID string
	// ToolName 工具名称
	ToolName string
	// FunctionName 函数名称
	FunctionName string
	// Arguments 函数参数
	Arguments map[string]interface{}
	// Result 工具执行结果
	Result *model.ToolResult
	// Outcome 是工具调用产生的业务结果。
	Outcome StepOutcome
}

// retryInterval 重试间隔 (秒)
const retryInterval = 1.0

// Invoke 执行 ReAct 循环，调用 LLM 并处理工具调用
// 返回最终的消息内容，如果没有有效回复则返回错误。
//
// 消息组装：system + 记忆原生消息 + 本次 query（不再拼接字符串上下文）。
// 循环产生的 assistant/tool 消息在出口处合并进记忆并持久化。
func (a *BaseAgent) Invoke(ctx context.Context, systemPrompt, query string) (*InvokeResult, error) {
	return a.invoke(ctx, systemPrompt, query, true)
}

// InvokeWithoutStreaming 执行 ReAct 循环但不发布用户可见 token 增量。
// Planner/ReAct 的结构化 JSON 响应需要完整聚合后解析，不能把半截 JSON 推给前端。
func (a *BaseAgent) InvokeWithoutStreaming(ctx context.Context, systemPrompt, query string) (*InvokeResult, error) {
	return a.invoke(ctx, systemPrompt, query, false)
}

func (a *BaseAgent) invoke(ctx context.Context, systemPrompt, query string, publishDeltas bool) (*InvokeResult, error) {
	// 指标埋点：记录本轮 ReAct 实际迭代次数，用于对比上下文精简前后的工具调用收敛效果
	iteration := 0
	defer func() {
		logger.InfoContext(ctx, "metric.react_iterations",
			logger.String("session_id", a.sessionID),
			logger.Int("iterations", iteration))
	}()

	// 1. 构建初始消息：system + 记忆 + 本次用户消息
	tools := a.GetToolsForLLM()
	messages := a.buildConversationMessages(systemPrompt, query)
	// mergeFrom 指向本次用户消息，之后的所有消息都是本轮新增，需要合并进记忆
	mergeFrom := len(messages) - 1
	retrying := false

	// 2. 循环调用 LLM 直到达到最大迭代次数或 LLM 不再调用工具
	for iteration < a.settings.MaxIterations {
		iteration++
		// 3. 重试提示只随一次模型调用发送。
		current := messages
		if retrying {
			current = retryMessages(messages)
			retrying = false
		}
		llmReq, err := a.prepareLLMRequest(&llm.LLMRequest{
			Messages: current,
			Tools:    tools,
		})
		if err != nil {
			return nil, fmt.Errorf("构建 LLM 上下文失败: %w", err)
		}
		resp, err := a.invokeLLM(ctx, llmReq, publishDeltas && shouldPublishDeltas(llmReq))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if shouldStopLLMRetry(err) {
				return nil, fmt.Errorf("LLM 调用不可恢复: %w", err)
			}
			// LLM 调用失败，尝试重试
			for retry := 0; retry < a.settings.MaxRetries; retry++ {
				logger.WarnContext(ctx, "LLM 调用失败，执行重试",
					logger.Int("retry", retry+1),
					logger.Err(err))

				llmReq, err = a.prepareLLMRequest(&llm.LLMRequest{
					Messages: retryMessages(messages),
					Tools:    tools,
				})
				if err != nil {
					return nil, fmt.Errorf("构建 LLM 上下文失败: %w", err)
				}
				resp, err = a.invokeLLM(ctx, llmReq, publishDeltas && shouldPublishDeltas(llmReq))
				if err == nil {
					break
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if shouldStopLLMRetry(err) {
					return nil, fmt.Errorf("LLM 调用不可恢复: %w", err)
				}
			}

			if err != nil {
				return nil, fmt.Errorf("LLM 调用失败，已达到最大重试次数(%d): %w", a.settings.MaxRetries, err)
			}
		}

		// 4. 处理工具调用
		if len(resp.Message.ToolCalls) > 0 {
			// 工具可能对同一沙箱有副作用，按模型给出的顺序执行。
			assistantIndex := len(messages)
			assistant := resp.Message
			assistant.ToolCalls, err = validatedToolCalls(assistant.ToolCalls)
			if err != nil {
				return nil, err
			}
			assistant.Role = model.RoleAssistant
			messages = append(messages, assistant)
			for i, tc := range assistant.ToolCalls {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if budget := executionBudgetFromContext(ctx); budget != nil {
					if err := budget.beforeTool(ctx); err != nil {
						return nil, err
					}
				}
				result, err := a.handleToolCall(ctx, tc, messages)
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if err != nil {
					if errors.Is(err, ErrToolOutcomeUnknown) || errors.Is(err, ErrToolOperationDuplicate) || errors.Is(err, ErrToolOperationRejected) {
						return nil, err
					}
					logger.ErrorContext(ctx, "工具调用失败",
						logger.String("function", tc.Function.Name),
						logger.String("tool_call_id", tc.ID),
						logger.Err(err))
					result = &ToolCallResult{Result: model.NewToolError(err.Error())}
				}
				messages = append(messages, llmcore.Message{
					Role:        model.RoleTool,
					Name:        tc.Function.Name,
					ToolCallID:  tc.ID,
					ContentText: result.Result.LLMJSON(),
				})
				if result.Outcome.Kind == OutcomeWaitingInput {
					// 暂停后的调用没有结果，不能出现在下一轮发送给模型的历史中。
					messages[assistantIndex].ToolCalls = assistant.ToolCalls[:i+1]
					a.mergeMemory(ctx, messages[mergeFrom:])
					return &InvokeResult{ToolCall: true, Outcome: result.Outcome}, nil
				}
			}
			continue
		}

		// 5. 如果没有工具调用，检查是否有有效内容
		if resp.Message.ContentText == "" {
			logger.WarnContext(ctx, "LLM 返回空内容，执行重试")

			retrying = true
			continue
		}

		// 6. 有有效内容，添加到最后并返回
		answer := resp.Message
		answer.Role = model.RoleAssistant
		messages = append(messages, answer)

		// 合并本轮完整对话进记忆并持久化
		a.mergeMemory(ctx, messages[mergeFrom:])

		return &InvokeResult{
			Content:  resp.Message.ContentText,
			ToolCall: false,
			Outcome:  StepOutcome{Kind: OutcomeCompleted, Text: resp.Message.ContentText},
		}, nil
	}

	// 达到最大迭代次数：合并已发生的对话（工具调用历史对后续轮次有价值）
	a.mergeMemory(ctx, messages[mergeFrom:])

	return &InvokeResult{
		Content: "",
		Outcome: StepOutcome{Kind: OutcomeFatalFailure, Failure: fmt.Errorf("Agent 迭代超过最大次数: %d", a.settings.MaxIterations)},
	}, fmt.Errorf("Agent 迭代超过最大次数: %d", a.settings.MaxIterations)
}

// validatedToolCalls 先校验整个批次，避免重复执行副作用后才发现结果无法配对。
func validatedToolCalls(calls []llmcore.ToolCall) ([]llmcore.ToolCall, error) {
	valid := make([]llmcore.ToolCall, 0, len(calls))
	seen := make(map[string]bool, len(calls))
	for _, call := range calls {
		// 部分流式协议以内容块为索引，文本块和思考块会在工具列表中留下空位。
		if call == (llmcore.ToolCall{}) {
			continue
		}
		if strings.TrimSpace(call.ID) == "" || seen[call.ID] {
			return nil, fmt.Errorf("模型返回缺失或重复的工具调用 ID: %q", call.ID)
		}
		seen[call.ID] = true
		valid = append(valid, call)
	}
	if len(valid) == 0 {
		return nil, fmt.Errorf("模型返回空的工具调用")
	}
	return valid, nil
}

// shouldPublishDeltas 对非结构化响应发布文本增量。
// 工具参数始终只在完整流聚合后解析；即使请求携带工具定义，模型返回的自然语言内容仍可即时展示。
func shouldPublishDeltas(req *llm.LLMRequest) bool {
	return req != nil && req.ResponseFormat == nil
}

// handleToolCall 处理单个工具调用
//
// 阶段 1d 改造点：toolCall 从 map 改 llmcore.ToolCall；messages 同步改 []llmcore.Message。
// toolCall.Arguments 已经是 JSON 字符串，直接 sonic.Unmarshal / Parse 即可，不再 cast map。
func (a *BaseAgent) handleToolCall(ctx context.Context, toolCall llmcore.ToolCall, messages []llmcore.Message) (*ToolCallResult, error) {
	functionName := toolCall.Function.Name
	toolCallID := toolCall.ID

	// 解析参数（Arguments 是 JSON 字符串）
	arguments := make(map[string]interface{})
	if strings.TrimSpace(toolCall.Function.Arguments) != "" {
		if repairParser, ok := a.jsonParser.(*jsonx.RepairJSONParser); ok {
			// 带修复埋点的解析路径
			repairs, err := repairParser.ParseWithRepairs(toolCall.Function.Arguments, &arguments)
			if err != nil {
				if repairs != nil && repairs.WasRepaired {
					logger.WarnContext(ctx, "json.parse.repaired.failed",
						logger.String("session_id", a.sessionID),
						logger.String("function", functionName),
						logger.String("repair_types", formatRepairTypes(repairs.Repairs)))
				}
				return nil, fmt.Errorf("工具 %s 参数解析失败: %w", functionName, err)
			} else if repairs != nil && repairs.WasRepaired {
				// 成功但经过了修复，记录 info 便于观测
				logger.InfoContext(ctx, "json.parse.repaired",
					logger.String("session_id", a.sessionID),
					logger.String("function", functionName),
					logger.String("repair_types", formatRepairTypes(repairs.Repairs)))
			}
		} else {
			// 非 RepairJSONParser，降级到普通解析
			if err := a.jsonParser.Parse(toolCall.Function.Arguments, &arguments); err != nil {
				if fallbackErr := sonic.Unmarshal([]byte(toolCall.Function.Arguments), &arguments); fallbackErr != nil {
					return nil, fmt.Errorf("工具 %s 参数解析失败: %w", functionName, err)
				}
			}
		}
	}
	if arguments == nil {
		return nil, fmt.Errorf("工具 %s 参数必须是 JSON 对象", functionName)
	}

	// 获取工具
	tool, ok := a.toolRegistry.Get(functionName)
	if !ok {
		return nil, fmt.Errorf("未知工具: %s", functionName)
	}

	logger.InfoContext(ctx, "执行工具调用",
		logger.String("tool", tool.Name()),
		logger.String("function", functionName),
		logger.Any("arguments", arguments))

	// session_id 由 Agent 注入，不交给模型填写：沙箱会话与本次对话一一对应，
	// 模型自行编造 session_id 会在共享沙箱里串到别的会话。
	// 必须在发出 tool_calling 之前注入，前端才能用它关联 shell_output 增量。
	if functionName == toolspkg.ToolNameShell {
		arguments["session_id"] = a.sessionID
	}
	registered, err := a.toolGuard.begin(ctx, a.toolRegistryTool(functionName), functionName, toolCallID, arguments)
	if err != nil {
		return nil, err
	}

	// 发出工具调用开始事件（tool_calling），前端 SSE 实时展示调用参数
	callingEvent := model.NewToolCallingEvent(toolCallID, functionName, arguments)
	callingEvent.Name = tool.Name()
	a.emitEvent(ctx, callingEvent)

	// 不重试工具调用：click/exec/write 这类操作没有幂等保证，
	// 超时后重放可能重复点击、重复执行带副作用的命令。
	// 失败交由模型根据错误结果自行决策是否换个方式重试。
	var result *model.ToolResult
	if multiTool, ok := tool.(toolspkg.MultiFunctionTool); ok {
		result, err = multiTool.InvokeWithName(functionName, ctx, arguments)
	} else {
		result, err = tool.Invoke(ctx, arguments)
	}

	if err != nil {
		if guardErr := a.toolGuard.finish(ctx, registered, toolCallID, nil, err); guardErr != nil {
			return nil, guardErr
		}
		logger.WarnContext(ctx, "metric.tool_call",
			logger.String("session_id", a.sessionID),
			logger.String("function", functionName),
			logger.Bool("success", false),
			logger.Err(err))

		// 失败也发出 tool_called 事件，携带错误结果，前端可展示失败详情
		calledEvent := model.NewToolCalledEvent(toolCallID, functionName, arguments, model.NewToolError(err.Error()))
		calledEvent.Name = tool.Name()
		a.emitEvent(ctx, calledEvent)

		return &ToolCallResult{
			ToolCallID:   toolCallID,
			ToolName:     tool.Name(),
			FunctionName: functionName,
			Arguments:    arguments,
			Result:       model.NewToolError(err.Error()),
		}, err
	}
	if guardErr := a.toolGuard.finish(ctx, registered, toolCallID, result, nil); guardErr != nil {
		return nil, guardErr
	}

	// 发出工具调用完成事件（tool_called）
	calledEvent := model.NewToolCalledEvent(toolCallID, functionName, arguments, result)
	calledEvent.Name = tool.Name()
	a.emitEvent(ctx, calledEvent)

	if waiting, ok := toolResultWaitingForUser(result); ok && waiting {
		waitingInput := waitingInputFromToolResult(result)
		return &ToolCallResult{
			ToolCallID:   toolCallID,
			ToolName:     tool.Name(),
			FunctionName: functionName,
			Arguments:    arguments,
			Result:       result,
			Outcome:      StepOutcome{Kind: OutcomeWaitingInput, Waiting: waitingInput},
		}, nil
	}

	// 长命令输出实时推流：shell exec 返回 running（同步等待窗口内未结束）时，
	// 启动后台 watch 周期性推送控制台快照，前端据此刷新 shell 预览。
	if functionName == "shell" && result != nil && result.Success {
		if action, _ := arguments["action"].(string); action == "exec" {
			if sessionID, _ := arguments["session_id"].(string); sessionID != "" {
				if data, ok := result.Data.(map[string]interface{}); ok && data["status"] == "running" {
					if sh, ok := tool.(interface{ Sandbox() sandbox.Sandbox }); ok && sh.Sandbox() != nil {
						a.startShellWatch(ctx, sh.Sandbox(), sessionID)
					}
				}
			}
		}
	}

	logger.InfoContext(ctx, "metric.tool_call",
		logger.String("session_id", a.sessionID),
		logger.String("function", functionName),
		logger.Bool("success", result != nil && result.Success))

	return &ToolCallResult{
		ToolCallID:   toolCallID,
		ToolName:     tool.Name(),
		FunctionName: functionName,
		Arguments:    arguments,
		Result:       result,
	}, nil
}

func (a *BaseAgent) toolRegistryTool(functionName string) toolspkg.Tool {
	tool, _ := a.toolRegistry.Get(functionName)
	return tool
}

func toolResultWaitingForUser(result *model.ToolResult) (bool, bool) {
	if result == nil {
		return false, false
	}
	data, ok := result.Data.(map[string]interface{})
	if !ok {
		return false, false
	}
	waiting, ok := data["waiting_for_user"].(bool)
	return waiting, ok
}

func waitingInputFromToolResult(result *model.ToolResult) *WaitingInput {
	data, _ := result.Data.(map[string]interface{})
	waiting := &WaitingInput{}
	if data != nil {
		waiting.Question, _ = data["text"].(string)
		waiting.Attachments = waitingInputAttachments(data["attachments"])
		waiting.SuggestTakeover, _ = data["suggest_user_takeover"].(string)
	}
	return waiting
}

func waitingInputAttachments(value interface{}) []string {
	switch attachments := value.(type) {
	case string:
		if attachments != "" {
			return []string{attachments}
		}
	case []string:
		return append([]string(nil), attachments...)
	case []interface{}:
		result := make([]string, 0, len(attachments))
		for _, attachment := range attachments {
			if text, ok := attachment.(string); ok && text != "" {
				result = append(result, text)
			}
		}
		return result
	}
	return nil
}

// shellOutputWatchTimeout 单条长命令输出 watch 的最长时长。
const shellOutputWatchTimeout = 15 * time.Minute

// StopShellWatch 停止正在进行的 shell 输出 watch。
// flow 到达终态/任务收尾时必须调用：事件通道随即关闭，
// 存活的 watcher 向其发送会触发 send-on-closed-channel panic。
func (a *BaseAgent) StopShellWatch() {
	a.shellWatchMu.Lock()
	defer a.shellWatchMu.Unlock()
	a.stopShellWatchLocked()
}

func (a *BaseAgent) stopShellWatchLocked() {
	if a.shellWatchCancel != nil {
		a.shellWatchCancel()
	}
	if a.shellWatchDone != nil {
		<-a.shellWatchDone
	}
	a.shellWatchCancel = nil
	a.shellWatchDone = nil
}

// startShellWatch 在 shell exec 返回 running 后启动后台轮询：
// 周期性读取沙箱控制台记录并以 ShellOutputEvent 推送增量快照，
// 进程结束后推一次最终快照再退出。新 watch 会顶掉旧 watch。
func (a *BaseAgent) startShellWatch(ctx context.Context, sandbox sandbox.Sandbox, sessionID string) {
	a.shellWatchMu.Lock()
	defer a.shellWatchMu.Unlock()

	// 顶掉旧 watch：同一会话同一时刻只跟踪最新一条长命令
	a.stopShellWatchLocked()
	watchCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	a.shellWatchCancel = cancel
	a.shellWatchDone = done

	go func() {
		defer func() {
			cancel()
			close(done)
		}()
		deadline := time.Now().Add(shellOutputWatchTimeout)
		var lastSnap string
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-time.After(1500 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				return
			}

			res, err := sandbox.ReadShellOutput(watchCtx, sessionID, true)
			if err != nil || res == nil || !res.Success {
				// 会话尚未产出记录等情况：下一轮重试
				continue
			}
			if data, ok := res.Data.(map[string]interface{}); ok {
				if console, ok := data["console_records"].([]interface{}); ok {
					snap := fmt.Sprintf("%v", console)
					if snap != lastSnap {
						lastSnap = snap
						records := make([]map[string]interface{}, 0, len(console))
						for _, rec := range console {
							if m, ok := rec.(map[string]interface{}); ok {
								records = append(records, m)
							}
						}
						a.emitEvent(watchCtx, model.NewShellOutputEvent(sessionID, records))
					}
				}
			}

			// 完成检测：WaitProcess 成功（非超时错误）说明进程已结束，
			// 推一次最终快照后退出。
			// 1s 等待窗口兼做轮询间隔：进程结束则收尾，超时（BadRequest）继续下一轮
			waitSecs := 1
			if wp, err := sandbox.WaitProcess(watchCtx, sessionID, &waitSecs); err == nil && wp != nil && wp.Success {
				if res, err := sandbox.ReadShellOutput(watchCtx, sessionID, true); err == nil && res != nil && res.Success {
					if data, ok := res.Data.(map[string]interface{}); ok {
						if console, ok := data["console_records"].([]interface{}); ok {
							records := make([]map[string]interface{}, 0, len(console))
							for _, rec := range console {
								if m, ok := rec.(map[string]interface{}); ok {
									records = append(records, m)
								}
							}
							a.emitEvent(watchCtx, model.NewShellOutputEvent(sessionID, records))
						}
					}
				}
				return
			}
		}
	}()
}
