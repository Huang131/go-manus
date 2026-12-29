package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	toolspkg "github.com/Huang131/go-manus/api/internal/agent/tools"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
)

type argumentCaptureTool struct {
	called bool
	args   map[string]interface{}
}

func (t *argumentCaptureTool) Name() string        { return "capture" }
func (t *argumentCaptureTool) Description() string { return "capture arguments" }
func (t *argumentCaptureTool) Parameters() map[string]interface{} {
	return map[string]interface{}{"type": "object"}
}
func (t *argumentCaptureTool) ReadOnly() bool { return true }
func (t *argumentCaptureTool) Invoke(_ context.Context, args map[string]interface{}) (*model.ToolResult, error) {
	t.called = true
	t.args = args
	return model.NewToolResult(map[string]interface{}{"ok": true}), nil
}

func TestBaseAgentHandleToolCallRejectsMalformedArguments(t *testing.T) {
	tool := &argumentCaptureTool{}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), nil, []toolspkg.Tool{tool})

	_, err := agent.handleToolCall(context.Background(), llmcore.ToolCall{
		ID: "call-1", Function: llmcore.ToolCallFunction{Name: "capture", Arguments: `[]`},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "参数解析失败") {
		t.Fatalf("handleToolCall() error = %v, want argument parse error", err)
	}
	if tool.called {
		t.Fatal("tool should not execute when arguments are malformed")
	}
}

func TestBaseAgentHandleToolCallTreatsNullArgumentsAsObjectError(t *testing.T) {
	tool := &argumentCaptureTool{}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), nil, []toolspkg.Tool{tool})

	_, err := agent.handleToolCall(context.Background(), llmcore.ToolCall{
		ID: "call-1", Function: llmcore.ToolCallFunction{Name: "capture", Arguments: "null"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "必须是 JSON 对象") {
		t.Fatalf("handleToolCall() error = %v, want object validation error", err)
	}
	if tool.called {
		t.Fatal("tool should not execute for null arguments")
	}
}

func TestBaseAgentToolErrorMessageIsValidJSON(t *testing.T) {
	mock := &mockLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{Role: model.RoleAssistant, ToolCalls: []llmcore.ToolCall{{
			ID: "call-1", Type: "function", Function: llmcore.ToolCallFunction{Name: "missing_tool", Arguments: `[]`},
		}}}},
		{Message: llmcore.Message{Role: model.RoleAssistant, ContentText: "done"}},
	}}
	agent := NewBaseAgent("test", "session-1", defaultAgentSettings(), mock, []toolspkg.Tool{&argumentCaptureTool{}})
	if _, err := agent.Invoke(context.Background(), "system", "query"); err != nil {
		t.Fatalf("Invoke() error = %v", err)
	}
	if len(mock.calls) < 2 {
		t.Fatalf("LLM calls = %d, want follow-up call", len(mock.calls))
	}
	for _, message := range mock.calls[1].Messages {
		if message.Role != model.RoleTool {
			continue
		}
		var payload map[string]interface{}
		if err := json.Unmarshal([]byte(message.ContentText), &payload); err != nil {
			t.Fatalf("tool error content is invalid JSON: %q: %v", message.ContentText, err)
		}
		if payload["success"] != false {
			t.Fatalf("tool error payload = %#v, want success=false", payload)
		}
		return
	}
	t.Fatal("follow-up request did not contain a tool result")
}
