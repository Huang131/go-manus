package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
)

func TestReplanReplacesEntirePendingSuffix(t *testing.T) {
	for _, tc := range []struct {
		name, output, want string
		invalid            bool
	}{
		{"keep", `{"steps":[{"id":"B","description":"new"}]}`, "AB", false},
		{"drop", `{"steps":[]}`, "A", false},
		{"replace", `{"steps":[{"id":"C","description":"new"}]}`, "AC", false},
		{"conflict", `{"steps":[{"id":"A","description":"new"}]}`, "AB", true},
		{"invalid", `{"steps":[{"id":"B","description":" "}]}`, "AB", true},
		{"missing", `{}`, "AB", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &mockLLM{responses: []*llmcore.LLMResponse{{Message: llmcore.Message{ContentText: tc.output}}}}
			planner := NewPlannerAgent("s", defaultAgentSettings(), m, nil)
			plan := &model.Plan{Steps: []model.PlanStep{{ID: "A", Description: "started", Status: model.ExecutionStatusCompleted, Result: "done"}, {ID: "B", Description: "old", Status: model.ExecutionStatusPending}}}
			updated, err := planner.UpdatePlan(context.Background(), plan, &plan.Steps[0])
			if (err != nil) != tc.invalid {
				t.Fatalf("err=%v invalid=%v", err, tc.invalid)
			}
			if tc.invalid {
				updated = plan
			}
			var ids []string
			for _, s := range updated.Steps {
				ids = append(ids, s.ID)
			}
			if strings.Join(ids, "") != tc.want || updated.Steps[0].Result != "done" {
				t.Fatalf("got %+v expected %s", updated.Steps, tc.want)
			}
			if len(ids) > 1 && ((updated.Steps[1].Description == "old") != tc.invalid) {
				t.Fatal("wrong pending step retained")
			}
		})
	}
}

func TestCreatePlanRejectsMalformedSteps(t *testing.T) {
	for _, steps := range []string{`[{"id":"A","description":"one"},{"id":" A ","description":"two"}]`, `[{"id":"","description":"one"}]`, `[{"id":"A","description":" "}]`} {
		m := &mockLLM{responses: []*llmcore.LLMResponse{{Message: llmcore.Message{ContentText: `{"steps":` + steps + `}`}}}}
		planner := NewPlannerAgent("s", defaultAgentSettings(), m, nil)
		if _, _, err := planner.CreatePlan(context.Background(), &TaskInput{Message: llmcore.Message{ContentText: "do it"}}); err == nil {
			t.Errorf("accepted %s", steps)
		}
	}
}
