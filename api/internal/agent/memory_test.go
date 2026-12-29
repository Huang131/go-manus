package agent

import (
	"testing"

	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
)

func TestSimpleMemory_AppendAndMergePreserveOrder(t *testing.T) {
	mem := NewSimpleMemory()

	if err := mem.Add(llmcore.Message{Role: model.RoleUser, ContentText: "Hello"}); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if err := mem.MergeMessages([]llmcore.Message{
		{Role: model.RoleAssistant, ContentText: "Hi there"},
		{Role: model.RoleUser, ContentText: "Continue"},
	}); err != nil {
		t.Fatalf("MergeMessages() error = %v", err)
	}

	messages := mem.GetMessages()
	if len(messages) != 3 {
		t.Fatalf("GetMessages() got %d messages, want 3", len(messages))
	}
	assertMessage := func(index int, role model.MessageRole, content string) {
		t.Helper()
		if messages[index].Role != role || messages[index].ContentText != content {
			t.Errorf("message[%d] = (%s, %q), want (%s, %q)", index, messages[index].Role, messages[index].ContentText, role, content)
		}
	}
	assertMessage(0, model.RoleUser, "Hello")
	assertMessage(1, model.RoleAssistant, "Hi there")
	assertMessage(2, model.RoleUser, "Continue")
}

func TestSimpleMemory_Clear(t *testing.T) {
	mem := NewSimpleMemory()

	mem.Add(llmcore.Message{Role: model.RoleUser, ContentText: "Hello"})
	mem.Add(llmcore.Message{Role: model.RoleAssistant, ContentText: "Hi"})

	mem.Clear()

	if len(mem.GetMessages()) != 0 {
		t.Error("Clear() should remove all messages")
	}
}

func TestSimpleMemoryEvictsToolResultsTogetherWithCall(t *testing.T) {
	mem := NewSimpleMemory()
	old := []llmcore.Message{
		{Role: model.RoleAssistant, ToolCalls: []llmcore.ToolCall{{ID: "a"}, {ID: "b"}}},
		{Role: model.RoleTool, ToolCallID: "a"},
		{Role: model.RoleTool, ToolCallID: "b"},
	}
	if err := mem.MergeMessages(old); err != nil {
		t.Fatal(err)
	}
	recent := make([]llmcore.Message, maxMemoryMessages-2)
	for i := range recent {
		recent[i] = llmcore.Message{Role: model.RoleUser, ContentText: "recent"}
	}
	if err := mem.MergeMessages(recent); err != nil {
		t.Fatal(err)
	}
	messages := mem.GetMessages()
	if len(messages) != len(recent) || messages[0].ContentText != "recent" {
		t.Fatalf("memory retained a partial tool group: len=%d, first=%+v", len(messages), messages)
	}
}
