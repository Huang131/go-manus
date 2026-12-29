package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bytedance/sonic"

	"github.com/Huang131/go-manus/api/internal/llm/sse"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/pkg/httpconst"
	"github.com/Huang131/go-manus/api/pkg/logger"
)

// anthropicProvider 是 ProviderError 的 provider 标识。
const (
	anthropicProvider                    = "anthropic"
	anthropicContentTypeRedactedThinking = "redacted_thinking"
	anthropicDeltaTypeSignatureDelta     = "signature_delta"
)

// Anthropic API 客户端
type AnthropicClient struct {
	baseURL         string
	apiKey          string
	modelName       string
	temperature     float64
	maxTokens       int
	requestPolicy   llmcore.RequestPolicy // 模型级请求策略
	costPolicy      model.CostPolicy
	httpClient      *http.Client
	version         string        // API 版本
	toolCallTimeout time.Duration // tool calling 请求超时
}

var _ StreamingLLM = (*AnthropicClient)(nil)

// Anthropic 客户端配置
type AnthropicClientConfig struct {
	BaseURL         string                `mapstructure:"base_url"`
	APIKey          string                `mapstructure:"api_key"`
	ModelName       string                `mapstructure:"model_name"`
	Temperature     float64               `mapstructure:"temperature"`
	MaxTokens       int                   `mapstructure:"max_tokens"`
	RequestPolicy   llmcore.RequestPolicy `mapstructure:"request_policy"`
	CostPolicy      model.CostPolicy      `mapstructure:"cost_policy"`
	Version         string                `mapstructure:"version"`           // API 版本，默认 "2023-06-01"
	ToolCallTimeout int                   `mapstructure:"tool_call_timeout"` // tool calling 请求超时秒数，默认 15
}

// Anthropic API 请求
type AnthropicRequest struct {
	Model       string                   `json:"model"`
	Messages    []AnthropicMessage       `json:"messages"`
	System      string                   `json:"system,omitempty"`
	Tools       []map[string]interface{} `json:"tools,omitempty"` // wire 仍是 map，Adapter 负责 llmcore→wire
	MaxTokens   int                      `json:"max_tokens"`
	Temperature float64                  `json:"temperature,omitempty"`
	Thinking    map[string]interface{}   `json:"thinking,omitempty"`
	Stream      bool                     `json:"stream,omitempty"`
}

// Anthropic 消息格式。
// Content 既可以是纯字符串，也可以是内容块数组（assistant 的 tool_use、
// user 的 tool_result / 多模态 part 都要求块数组形状）
type AnthropicMessage struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"`
}

// Anthropic 内容块（请求与响应共用）
type AnthropicContent struct {
	Type string `json:"type"`
	// text / thinking 块
	Text      string `json:"text,omitempty"`
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
	// tool_use 块
	ID    string                 `json:"id,omitempty"`
	Name  string                 `json:"name,omitempty"`
	Input map[string]interface{} `json:"input,omitempty"`
	// image 块
	Source *AnthropicImageSource `json:"source,omitempty"`
	// tool_result 块（仅出现在请求侧 user 消息中）
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
}

// AnthropicImageSource 图片来源（URL 引用）
type AnthropicImageSource struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// Anthropic API 响应
type AnthropicResponse struct {
	ID           string             `json:"id"`
	Type         string             `json:"type"` // 固定 "message"
	Role         string             `json:"role"` // 固定 "assistant"
	Content      []AnthropicContent `json:"content"`
	StopReason   string             `json:"stop_reason"`   // 终止原因
	StopSequence string             `json:"stop_sequence"` // 触发的 stop 序列
	Usage        AnthropicUsage     `json:"usage"`
}

// Anthropic 使用量
type AnthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// 创建 Anthropic 客户端
func NewAnthropicClient(cfg *AnthropicClientConfig) *AnthropicClient {
	version := cfg.Version
	if version == "" {
		version = defaultAnthropicVersion
	}

	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = defaultAnthropicBaseURL
	}
	// 尾斜杠归一：避免拼出 //v1/messages
	baseURL = strings.TrimSuffix(baseURL, "/")

	toolCallTimeout := cfg.ToolCallTimeout
	if toolCallTimeout == 0 {
		toolCallTimeout = DefaultToolCallTimeout
	}

	return &AnthropicClient{
		baseURL:         baseURL,
		apiKey:          cfg.APIKey,
		modelName:       cfg.ModelName,
		temperature:     cfg.Temperature,
		maxTokens:       cfg.MaxTokens,
		requestPolicy:   cfg.RequestPolicy,
		costPolicy:      cfg.CostPolicy,
		httpClient:      &http.Client{},
		version:         version,
		toolCallTimeout: time.Duration(toolCallTimeout) * time.Second,
	}
}

// Invoke 调用 Anthropic API
//
// 协议映射：
//  1. system 消息抽到 AnthropicRequest.System；user/assistant 按序转换
//  2. assistant 的 ToolCalls 转为 content[] 中的 tool_use 块（input 解析自 Arguments JSON）
//  3. tool 角色消息转为 user 消息中的 tool_result 块（相邻 tool 消息合并，满足角色交替约束）
//  4. tools 定义转 {name, description, input_schema}
//  5. 响应按块解析：text → ContentText，thinking → Reasoning，tool_use → ToolCalls
func (c *AnthropicClient) Invoke(ctx context.Context, req *LLMRequest) (*llmcore.LLMResponse, error) {
	messages, systemMessage := c.toAnthropicMessages(req.Messages)

	// 转换 tools：llmcore.ToolSpec → Anthropic wire（{name, description, input_schema}）
	tools := make([]map[string]interface{}, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, map[string]interface{}{
			"name":         t.Function.Name,
			"description":  t.Function.Description,
			"input_schema": t.Function.Parameters,
		})
	}

	anthropicReq := AnthropicRequest{
		Model:       c.modelName,
		Messages:    messages,
		System:      systemMessage,
		Tools:       tools,
		MaxTokens:   c.effectiveMaxTokens(),
		Temperature: c.requestTemperature(),
		Thinking:    c.effectiveThinking(),
	}

	reqBody, err := sonic.Marshal(anthropicReq)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	// tool calling 请求使用独立超时（默认 15s），任何不支持 tool calling 的模型
	// 都会在此时超时失败，而不是等到全局超时才暴露。
	httpCtx := ctx
	if len(req.Tools) > 0 {
		var cancel context.CancelFunc
		httpCtx, cancel = context.WithTimeout(ctx, c.toolCallTimeout)
		defer cancel()
	}

	url := c.baseURL + anthropicMessagesPath
	httpReq, err := http.NewRequestWithContext(httpCtx, http.MethodPost, url, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", httpconst.ContentTypeJSON)
	httpReq.Header.Set("x-api-key", c.apiKey)
	httpReq.Header.Set("anthropic-version", c.version)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, c.classifySendError(ctx, err, len(req.Tools) > 0)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		pe := llmcore.NewProviderError(llmcore.KindNetwork, anthropicProvider, c.modelName, "read response body")
		pe.StatusCode = resp.StatusCode
		pe.Cause = fmt.Errorf("read response: %w", err)
		return nil, pe
	}

	// 接受全部 2xx（部分网关用 201/204 转发成功响应）。
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.ErrorContext(ctx, "Anthropic API error",
			logger.Int("status", resp.StatusCode),
			logger.String("body", string(respBody)),
		)
		return nil, classifyHTTPError(resp.StatusCode, respBody, anthropicProvider, c.modelName)
	}

	var anthropicResp AnthropicResponse
	if err := sonic.Unmarshal(respBody, &anthropicResp); err != nil {
		// 协议错误：熔断该模型（不重试不 fallback）
		pe := llmcore.NewProviderError(llmcore.KindUnknown, anthropicProvider, c.modelName,
			fmt.Sprintf("unmarshal response: %v", err))
		pe.StatusCode = resp.StatusCode
		pe.Cause = err
		pe.Retryable = false
		pe.Fallbackable = false
		return nil, pe
	}

	result := &llmcore.LLMResponse{
		ID: anthropicResp.ID,
		Message: llmcore.Message{
			Role: model.RoleAssistant,
		},
		FinishReason: normalizeAnthropicStopReason(anthropicResp.StopReason),
	}

	for i := range anthropicResp.Content {
		block := &anthropicResp.Content[i]
		switch block.Type {
		case anthropicContentTypeText:
			result.Message.ContentText += block.Text
		case anthropicContentTypeThinking:
			// 签名是 Anthropic 校验 assistant thinking 历史所需，需随工具调用回传。
			result.Message.Reasoning += block.Thinking
			result.Message.ReasoningBlocks = append(result.Message.ReasoningBlocks, llmcore.ReasoningBlock{
				Index: i, Type: block.Type, Thinking: block.Thinking, Signature: block.Signature,
			})
		case anthropicContentTypeRedactedThinking:
			result.Message.ReasoningBlocks = append(result.Message.ReasoningBlocks, llmcore.ReasoningBlock{
				Index: i, Type: block.Type, Data: block.Data,
			})
		case anthropicContentTypeToolUse:
			result.Message.ToolCalls = append(result.Message.ToolCalls, llmcore.ToolCall{
				ID:   block.ID,
				Type: llmcore.ToolTypeFunction,
				Function: llmcore.ToolCallFunction{
					Name:      block.Name,
					Arguments: mustMarshalString(block.Input),
				},
			})
		default:
			// 跳过尚未支持的内容块。
			logger.DebugContext(ctx, "Anthropic 响应包含未处理的内容块", logger.String("type", block.Type))
		}
	}

	result.Usage = llmcore.Usage{
		PromptTokens:     anthropicResp.Usage.InputTokens,
		CompletionTokens: anthropicResp.Usage.OutputTokens,
		TotalTokens:      anthropicResp.Usage.InputTokens + anthropicResp.Usage.OutputTokens,
	}
	result.CostUSD = estimateCostUSD(c.costPolicy, result.Usage)

	return result, nil
}

// 把 Anthropic 的 stop_reason 翻译为 llmcore canonical 值。
// 未知值原样透传，保留可观测性
func normalizeAnthropicStopReason(raw string) string {
	switch raw {
	case anthropicStopReasonToolUse:
		return llmcore.FinishReasonToolCalls
	case anthropicStopReasonEndTurn, anthropicStopReasonStopSequence:
		return llmcore.FinishReasonStop
	case anthropicStopReasonMaxTokens:
		return llmcore.FinishReasonLength
	default:
		return raw
	}
}

// anthropicStreamEvent 是 Anthropic SSE 事件的通用载体。
type anthropicStreamEvent struct {
	Type  string   `json:"type"` // 事件类型（如 "message_start"）
	Error struct { // 错误信息（error 事件）
		Message string `json:"message"` // 错误描述
		Type    string `json:"type"`    // 错误类型
	} `json:"error"`
	Index int      `json:"index"` // 内容块索引（用于 tool_use）
	Delta struct { // 内容增量
		Type        string `json:"type"`     // delta 类型
		Text        string `json:"text"`     // 文本增量
		Thinking    string `json:"thinking"` // 思考增量
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"` // JSON 参数增量
		StopReason  string `json:"stop_reason"`  // 终止原因
	} `json:"delta"`
	ContentBlock struct { // 内容块元信息（content_block_start）
		Type     string `json:"type"` // 块类型（tool_use / text / thinking）
		Thinking string `json:"thinking"`
		Data     string `json:"data"`
		ID       string `json:"id"`   // tool_use 的唯一 ID
		Name     string `json:"name"` // 工具名称
	} `json:"content_block"`
	Usage *struct { // 使用量（message_delta 事件）
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage,omitempty"`
	Message struct { // 消息元信息（message_start）
		Usage struct {
			InputTokens  int `json:"input_tokens"` // prompt token 总数
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// Stream 调用 Anthropic SSE 接口，统一输出 llmcore 增量。
func (c *AnthropicClient) Stream(ctx context.Context, req *LLMRequest) (<-chan llmcore.LLMDelta, error) {
	if req == nil {
		return nil, fmt.Errorf("llm request is nil")
	}
	messages, systemMessage := c.toAnthropicMessages(req.Messages)
	tools := make([]map[string]interface{}, 0, len(req.Tools))
	for _, tool := range req.Tools {
		tools = append(tools, map[string]interface{}{
			"name":         tool.Function.Name,
			"description":  tool.Function.Description,
			"input_schema": tool.Function.Parameters,
		})
	}
	requestBody, err := sonic.Marshal(AnthropicRequest{
		Model: c.modelName, Messages: messages, System: systemMessage, Tools: tools,
		MaxTokens:   c.effectiveMaxTokens(),
		Temperature: c.requestTemperature(),
		Thinking:    c.effectiveThinking(),
		Stream:      true,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal stream request: %w", err)
	}
	// 整体截止的 cancel 由 reader goroutine 释放，不能 defer 在 Stream 里，
	// 否则 Stream 返回即取消、流还没被消费。
	streamCtx, cancelStream := streamContext(ctx)
	httpReq, err := http.NewRequestWithContext(streamCtx, http.MethodPost, c.baseURL+anthropicMessagesPath, bytes.NewReader(requestBody))
	if err != nil {
		cancelStream()
		return nil, fmt.Errorf("create stream request: %w", err)
	}
	httpReq.Header.Set("Content-Type", httpconst.ContentTypeJSON)
	httpReq.Header.Set("Accept", httpconst.ContentTypeSSE)
	httpReq.Header.Set("x-api-key", c.apiKey)
	httpReq.Header.Set("anthropic-version", c.version)
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		cancelStream()
		// Stream 不设置 tool-call 子超时（只有整体截止），传 false 避免整体超时被误归因
		return nil, c.classifySendError(ctx, err, false)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		cancelStream()
		if readErr != nil {
			pe := llmcore.NewProviderError(llmcore.KindNetwork, anthropicProvider, c.modelName, "read stream error response")
			pe.StatusCode = resp.StatusCode
			pe.Cause = readErr
			return nil, pe
		}
		return nil, classifyHTTPError(resp.StatusCode, body, anthropicProvider, c.modelName)
	}
	deltas := make(chan llmcore.LLMDelta)
	// cancel 不能在 Stream 返回时触发：流由 reader goroutine 异步消费，
	// 由它在结束时负责释放（含整体截止定时器）。
	go c.readAnthropicStream(streamCtx, resp.Body, deltas, cancelStream)
	return deltas, nil
}

func (c *AnthropicClient) readAnthropicStream(ctx context.Context, body io.ReadCloser, deltas chan<- llmcore.LLMDelta, cancel context.CancelFunc) {
	defer cancel()
	defer close(deltas)
	defer body.Close()

	// message_start 携带的 prompt token 总量，message_delta 阶段拼回 usage
	inputTokens := 0
	currentEventType := ""

	err := sse.ParseWithContext(ctx, body, sse.DefaultConfig, func(ctx context.Context, frame sse.Frame) bool {
		// 保存事件类型
		if frame.Event != "" {
			currentEventType = frame.Event
		}

		// 空 data 帧跳过
		if len(frame.Data) == 0 {
			return true
		}

		// 解析 JSON
		var event anthropicStreamEvent
		if err := sonic.Unmarshal(frame.Data, &event); err != nil {
			sendStreamDelta(ctx, deltas, llmcore.LLMDelta{Error: fmt.Sprintf("decode anthropic stream: %v", err)})
			return false
		}

		delta := llmcore.LLMDelta{}
		switch currentEventType {
		case anthropicEventError:
			delta.Error = event.Error.Message
		case anthropicEventMessageStart:
			// 记录 prompt token 总量，供 message_delta 组装完整 usage
			inputTokens = event.Message.Usage.InputTokens
		case anthropicEventContentBlockStart:
			if event.ContentBlock.Type == anthropicContentTypeThinking || event.ContentBlock.Type == anthropicContentTypeRedactedThinking {
				delta.Reasoning = event.ContentBlock.Thinking
				delta.ReasoningBlocks = []llmcore.ReasoningBlock{{
					Index: event.Index, Type: event.ContentBlock.Type,
					Thinking: event.ContentBlock.Thinking, Data: event.ContentBlock.Data,
				}}
			}
			if event.ContentBlock.Type == anthropicContentTypeToolUse {
				// 工具调用开始：发送 ID 和名称
				delta.ToolCalls = []llmcore.ToolCallDelta{
					{
						Index: event.Index,
						ID:    event.ContentBlock.ID,
						Type:  llmcore.ToolTypeFunction,
						Name:  event.ContentBlock.Name,
					},
				}
			}
		case anthropicEventContentBlockDelta:
			switch event.Delta.Type {
			case anthropicDeltaTypeTextDelta:
				delta.ContentText = event.Delta.Text
			case anthropicDeltaTypeThinkingDelta:
				delta.Reasoning = event.Delta.Thinking
				delta.ReasoningBlocks = []llmcore.ReasoningBlock{{
					Index: event.Index, Type: anthropicContentTypeThinking, Thinking: event.Delta.Thinking,
				}}
			case anthropicDeltaTypeSignatureDelta:
				delta.ReasoningBlocks = []llmcore.ReasoningBlock{{
					Index: event.Index, Type: anthropicContentTypeThinking, Signature: event.Delta.Signature,
				}}
			case anthropicDeltaTypeInputJSON:
				delta.ToolCalls = []llmcore.ToolCallDelta{{Index: event.Index, ArgumentsDelta: event.Delta.PartialJSON}}
			}
		case anthropicEventMessageDelta:
			delta.FinishReason = normalizeAnthropicStopReason(event.Delta.StopReason)
			if event.Usage != nil {
				delta.Usage = &llmcore.Usage{
					PromptTokens:     inputTokens,
					CompletionTokens: event.Usage.OutputTokens,
					TotalTokens:      inputTokens + event.Usage.OutputTokens,
				}
			}
		}

		// 清空事件类型，防止跨行污染
		currentEventType = ""

		if delta.Error != "" {
			_ = sendStreamDelta(ctx, deltas, delta)
			return false
		}

		// 跳过无意义增量（如 message_start）
		if delta.ContentText == "" && delta.Reasoning == "" && len(delta.ReasoningBlocks) == 0 && len(delta.ToolCalls) == 0 && delta.FinishReason == "" && delta.Usage == nil {
			return true
		}

		// 调用方已取消 context
		return sendStreamDelta(ctx, deltas, delta)
	})

	// context 已取消时下游早已收不到错误，静默退出即可，其余错误才上报。
	if err != nil && !errors.Is(err, context.Canceled) {
		sendStreamDelta(ctx, deltas, llmcore.LLMDelta{Error: fmt.Sprintf("read anthropic stream: %v", err)})
	}
}

// 将 llmcore 消息列表转为 Anthropic wire 格式。
// 返回值第二个是抽取出来的 system 文本。
func (c *AnthropicClient) toAnthropicMessages(reqMessages []llmcore.Message) ([]AnthropicMessage, string) {
	messages := make([]AnthropicMessage, 0, len(reqMessages))
	var systemMessage string

	appendMessage := func(role string, content interface{}) {
		messages = append(messages, AnthropicMessage{Role: role, Content: content})
	}

	// appendToolResult 把 tool_result 块追加到最后一条 user 消息；
	// 若最后一条不是"由 tool 结果聚合出的 user 消息"，则新建。
	// Anthropic 要求 user/assistant 角色严格交替，相邻 tool 结果必须合并进同一条 user 消息。
	appendToolResult := func(block AnthropicContent) {
		if n := len(messages); n > 0 {
			if blocks, ok := messages[n-1].Content.([]AnthropicContent); ok && len(blocks) > 0 && blocks[0].Type == anthropicContentTypeToolResult {
				messages[n-1].Content = append(blocks, block)
				return
			}
		}
		appendMessage("user", []AnthropicContent{block})
	}

	for _, msg := range reqMessages {
		switch msg.Role {
		case model.RoleSystem:
			systemMessage += msg.ContentText + "\n"
			continue

		case model.RoleAssistant:
			if len(msg.ToolCalls) == 0 && len(msg.ReasoningBlocks) == 0 {
				appendMessage("assistant", msg.ContentText)
				continue
			}
			// 仅回传上游签名过的块。不能用历史的纯文本 reasoning 伪造签名。
			blocks := make([]any, 0, len(msg.ReasoningBlocks)+len(msg.ToolCalls)+1)
			for _, reasoning := range msg.ReasoningBlocks {
				switch reasoning.Type {
				case anthropicContentTypeThinking:
					if reasoning.Signature != "" {
						blocks = append(blocks, map[string]string{
							"type": reasoning.Type, "thinking": reasoning.Thinking, "signature": reasoning.Signature,
						})
					}
				case anthropicContentTypeRedactedThinking:
					if reasoning.Data != "" {
						blocks = append(blocks, AnthropicContent{Type: reasoning.Type, Data: reasoning.Data})
					}
				}
			}
			if text := textOf(msg); text != "" {
				blocks = append(blocks, AnthropicContent{Type: llmcore.ContentTypeText, Text: text})
			}
			for _, tc := range msg.ToolCalls {
				// 无参数工具仍需包含 input: {}，避免 omitempty 省略空对象。
				blocks = append(blocks, map[string]any{
					"type": anthropicContentTypeToolUse, "id": tc.ID, "name": tc.Function.Name,
					"input": parseJSONMap(tc.Function.Arguments),
				})
			}
			if len(blocks) != 0 {
				appendMessage("assistant", blocks)
			}

		case model.RoleTool:
			appendToolResult(AnthropicContent{
				Type:      anthropicContentTypeToolResult,
				ToolUseID: msg.ToolCallID,
				Content:   msg.ContentText,
			})

		default: // user
			appendMessage("user", userContent(msg))
		}
	}

	return messages, systemMessage
}

// textOf 取消息的纯文本内容（ContentText 优先，ContentParts 中的 text 拼接兜底）
func textOf(msg llmcore.Message) string {
	if msg.ContentText != "" {
		return msg.ContentText
	}
	var sb strings.Builder
	for _, p := range msg.ContentParts {
		if p.Type == llmcore.ContentTypeText {
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}

// userContent 构造 user 消息内容：纯文本用 string；含图片等多模态 part 时用块数组。
// ContentText 与 ContentParts 为互斥关系（与 OpenAI adapter 对齐）：
// - ContentParts 非空时作为唯一来源（不再额外 append ContentText）
// - ContentParts 为空时使用 ContentText
func userContent(msg llmcore.Message) interface{} {
	if len(msg.ContentParts) == 0 {
		return msg.ContentText
	}

	// ContentParts 非空：迭代处理，ContentText 不再单独追加（避免重复）
	blocks := make([]AnthropicContent, 0, len(msg.ContentParts))
	for _, p := range msg.ContentParts {
		switch p.Type {
		case llmcore.ContentTypeText:
			blocks = append(blocks, AnthropicContent{Type: anthropicContentTypeText, Text: p.Text})
		case llmcore.ContentTypeImageURL:
			if p.ImageURL != nil && p.ImageURL.URL != "" {
				// Anthropic 支持 URL source 的图片输入
				blocks = append(blocks, AnthropicContent{
					Type: anthropicContentTypeImage,
					Source: &AnthropicImageSource{
						Type: anthropicImageSourceTypeURL,
						URL:  p.ImageURL.URL,
					},
				})
			}
		default:
			logger.Debug("Anthropic 跳过不支持的内容块", logger.String("type", p.Type))
		}
	}
	return blocks
}

// parseJSONMap 把工具调用参数 JSON 字符串解析为 map；空串或非法 JSON 返回空 map
func parseJSONMap(arguments string) map[string]interface{} {
	input := make(map[string]interface{})
	if arguments != "" {
		_ = sonic.UnmarshalString(arguments, &input)
	}
	return input
}

// 把 input map 序列化回 JSON 字符串（与 openai 协议的 Arguments 形状保持一致）
func mustMarshalString(input map[string]interface{}) string {
	if input == nil {
		return "{}"
	}
	data, err := sonic.MarshalString(input)
	if err != nil {
		return "{}"
	}
	return data
}

// classifySendError 把 httpClient.Do 返回的网络/超时错误归一化为 ProviderError。
// parent 是调用方原始 ctx：只有它仍然存活时，DeadlineExceeded 才是 tool calling
// 子超时（仅 Invoke 会设置）；父 ctx 先到期或 Stream 的整体截止到期时，
// 不能归因为"模型不支持 tool calling"，否则误导排障。
func (c *AnthropicClient) classifySendError(parent context.Context, err error, hasTools bool) error {
	if errors.Is(err, context.DeadlineExceeded) {
		msg := "request timeout"
		if hasTools && parent.Err() == nil {
			msg = fmt.Sprintf("tool calling 请求超时（%v），模型 %q 可能不支持 tool calling", c.toolCallTimeout, c.modelName)
		}
		pe := llmcore.NewProviderError(llmcore.KindTimeout, anthropicProvider, c.modelName, msg)
		pe.StatusCode = http.StatusGatewayTimeout
		pe.Cause = err
		return pe
	}
	pe := llmcore.NewProviderError(llmcore.KindNetwork, anthropicProvider, c.modelName, "network error")
	pe.Cause = err
	return pe
}

func (c *AnthropicClient) effectiveTemperature() float64 {
	if c.requestPolicy.DefaultTemperature != nil {
		return *c.requestPolicy.DefaultTemperature
	}
	return c.temperature
}

func (c *AnthropicClient) effectiveMaxTokens() int {
	if c.requestPolicy.DefaultMaxTokens != nil {
		return *c.requestPolicy.DefaultMaxTokens
	}
	return c.maxTokens
}

// requestTemperature 在 thinking 模式省略 temperature，避免 Anthropic 拒绝不兼容参数。
func (c *AnthropicClient) requestTemperature() float64 {
	if c.effectiveThinking()["type"] == anthropicThinkingTypeEnabled {
		return 0 // AnthropicRequest.Temperature 带 omitempty。
	}
	return c.effectiveTemperature()
}

// effectiveThinking 构造扩展思考配置。
// Anthropic 要求 thinking 启用时必须带 budget_tokens，且 budget < max_tokens。
func (c *AnthropicClient) effectiveThinking() map[string]interface{} {
	switch c.requestPolicy.ReasoningMode {
	case model.ReasoningOff:
		return map[string]interface{}{"type": anthropicThinkingTypeDisabled}
	case model.ReasoningLow, model.ReasoningAuto, model.ReasoningHigh:
		budget := ThinkingBudgetLow
		if c.requestPolicy.ReasoningMode == model.ReasoningHigh {
			budget = ThinkingBudgetHigh
		}
		if maxTokens := c.effectiveMaxTokens(); maxTokens <= budget {
			budget = maxTokens / 2
		}
		if budget < ThinkingMinBudget {
			// max_tokens 过小，无法启用扩展思考
			return nil
		}
		return map[string]interface{}{"type": anthropicThinkingTypeEnabled, "budget_tokens": budget}
	default:
		return nil
	}
}

// ModelName 返回模型名称
func (c *AnthropicClient) ModelName() string {
	return c.modelName
}

// Temperature 返回温度参数
func (c *AnthropicClient) Temperature() float64 {
	return c.temperature
}

// MaxTokens 返回最大 token 数
func (c *AnthropicClient) MaxTokens() int {
	return c.maxTokens
}
