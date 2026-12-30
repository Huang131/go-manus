package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Huang131/go-manus/api/internal/agent/attachment"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
)

func TestBuildAttachmentContextSection_IncludesContent(t *testing.T) {
	contexts := []attachment.FileContext{
		{
			Filename: "manual.md",
			Filepath: "/home/ubuntu/upload/manual.md",
			Mode:     attachment.ModeInline,
			Content:  "这里是正文内容",
		},
	}

	got := BuildAttachmentContextSection(contexts)
	if !strings.Contains(got, "manual.md") {
		t.Fatalf("missing filename in prompt context: %s", got)
	}
	if !strings.Contains(got, "这里是正文内容") {
		t.Fatalf("missing content in prompt context: %s", got)
	}
}

func TestPromptsDoNotExpandPlaceholdersInsideValues(t *testing.T) {
	input := &TaskInput{
		Message: llmcore.Message{
			Role:        model.RoleUser,
			ContentText: "解释 {attachments} 和 {context} 以及 {step} {language}",
			Attachments: []string{"manual-{context}.md"},
		},
		AttachmentContexts: []attachment.FileContext{{
			Filename: "manual.md", Mode: attachment.ModeInline, Content: "这里是正文内容 {step}",
		}},
	}
	mock := &mockLLM{responses: []*llmcore.LLMResponse{
		{Message: llmcore.Message{ContentText: `{"goal":"解释","steps":[{"id":"A","description":"解释变量"}]}`}},
		{Message: llmcore.Message{ContentText: `{"steps":[]}`}},
		{Message: llmcore.Message{ContentText: `{"success":true,"result":"完成"}`}},
	}}
	ctx := context.Background()
	planner := NewPlannerAgent("s", defaultAgentSettings(), mock, nil)
	if _, _, err := planner.CreatePlan(ctx, input); err != nil {
		t.Fatal(err)
	}
	plan := &model.Plan{Goal: "目标 {step}", Language: "中文"}
	step := &model.PlanStep{Description: "执行步骤"}
	if _, err := planner.UpdatePlan(ctx, plan, step); err != nil {
		t.Fatal(err)
	}
	react := NewReActAgent("s", defaultAgentSettings(), mock, nil)
	if _, err := react.ExecuteStep(ctx, plan, step, input); err != nil {
		t.Fatal(err)
	}
	for i, want := range [][]string{
		{input.Message.ContentText, "- manual-{context}.md", "这里是正文内容 {step}"},
		{"目标 {step}", "执行步骤"},
		{input.Message.ContentText, "- manual-{context}.md", "这里是正文内容 {step}", "语言：中文", "描述：执行步骤"},
	} {
		messages := mock.calls[i].Messages
		prompt := messages[len(messages)-1].ContentText
		for _, part := range want {
			if !strings.Contains(prompt, part) {
				t.Errorf("prompt %d missing %q", i, part)
			}
		}
	}
}

func TestCreatePlanRequiresInitialSteps(t *testing.T) {
	for _, output := range []string{`{}`, `{"steps":null}`, `{"steps":[]}`} {
		mock := &mockLLM{responses: []*llmcore.LLMResponse{{Message: llmcore.Message{ContentText: output}}}}
		planner := NewPlannerAgent("s", defaultAgentSettings(), mock, nil)
		if plan, _, err := planner.CreatePlan(t.Context(), &TaskInput{}); err == nil || plan != nil {
			t.Errorf("accepted empty initial plan %s", output)
		}
	}
}
