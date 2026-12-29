package llmcore

import (
	"maps"
	"slices"

	"github.com/Huang131/go-manus/api/internal/model"
)

// MergeDeltas 把流式 delta 累积成完整 response
// 用于在流结束时把 content 拼起来
func MergeDeltas(modelName string, deltas []LLMDelta) *LLMResponse {
	resp := &LLMResponse{
		Model:        modelName,
		FinishReason: FinishReasonStop,
		Message:      Message{Role: model.RoleAssistant},
	}
	toolCalls := make(map[int]*ToolCall)
	reasoningBlocks := make(map[int]*ReasoningBlock)

	for _, d := range deltas {
		if d.ContentText != "" {
			resp.Message.ContentText += d.ContentText
		}
		if d.Reasoning != "" {
			resp.Message.Reasoning += d.Reasoning
		}
		for _, block := range d.ReasoningBlocks {
			current := reasoningBlocks[block.Index]
			if current == nil {
				current = &ReasoningBlock{Index: block.Index, Type: block.Type}
				reasoningBlocks[block.Index] = current
			}
			if block.Type != "" {
				current.Type = block.Type
			}
			current.Thinking += block.Thinking
			current.Signature += block.Signature
			current.Data += block.Data
		}
		for _, tcd := range d.ToolCalls {
			if tcd.Index < 0 {
				continue
			}
			current := toolCalls[tcd.Index]
			if current == nil {
				current = &ToolCall{}
				toolCalls[tcd.Index] = current
			}
			if tcd.ID != "" {
				current.ID = tcd.ID
			}
			if tcd.Type != "" {
				current.Type = tcd.Type
			}
			if tcd.Name != "" {
				current.Function.Name = tcd.Name
			}
			current.Function.Arguments += tcd.ArgumentsDelta
		}
		if d.FinishReason != "" {
			resp.FinishReason = d.FinishReason
		}
		if d.Usage != nil {
			resp.Usage = *d.Usage
		}
	}

	// 内容块索引包含思考和文本。按实际索引排序，避免为非工具块创建空工具。
	for _, index := range slices.Sorted(maps.Keys(toolCalls)) {
		resp.Message.ToolCalls = append(resp.Message.ToolCalls, *toolCalls[index])
	}
	for _, index := range slices.Sorted(maps.Keys(reasoningBlocks)) {
		resp.Message.ReasoningBlocks = append(resp.Message.ReasoningBlocks, *reasoningBlocks[index])
	}

	// finish_reason 为 canonical 的 tool_calls 才保留工具调用
	if !isToolCallFinishReason(resp.FinishReason) {
		resp.Message.ToolCalls = nil
	}

	return resp
}

// isToolCallFinishReason 判断 canonical finish_reason 是否表示工具调用终止。
//
// 只接受 FinishReasonToolCalls。厂商原始值（Anthropic 的 tool_use、
// OpenAI 旧版 function_call）由各 Adapter 在出口处翻译成 canonical 值，
// llmcore 不感知任何厂商协议。
func isToolCallFinishReason(reason string) bool {
	return reason == FinishReasonToolCalls
}
