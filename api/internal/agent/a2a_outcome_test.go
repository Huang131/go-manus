package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Huang131/go-manus/api/internal/agent/tools"
	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
)

func TestA2ADelegationOutcome(t *testing.T) {
	for _, tc := range []struct {
		state      string
		wantStatus string // 空值表示尚不能确定结果，保留最初的 outcome_unknown。
	}{
		{"message", "succeeded"},
		{"completed", "succeeded"},
		{"failed", "failed"},
		{"canceled", "failed"},
		{"rejected", "failed"},
		{"unknown-agent", "failed"},
		{"input-required", ""},
		{"auth-required", ""},
		{"lost-response", ""},
		{"empty-message", ""},
		{"future-state", ""},
	} {
		t.Run(tc.state, func(t *testing.T) {
			var sends atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					fmt.Fprintf(w, `{"name":"helper","url":"http://%s/rpc"}`, r.Host)
					return
				}
				var req struct{ ID, Method string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "message/send" {
					t.Errorf("unexpected RPC %+v, error %v", req, err)
					return
				}
				sends.Add(1)
				if tc.state == "lost-response" {
					return // 远端收到请求，但客户端拿不到有效回执。
				}
				result := fmt.Sprintf(`{"kind":"task","id":"T1","status":{"state":%q,"message":{"parts":[{"kind":"text","text":"远端说明"}]}}}`, tc.state)
				switch tc.state {
				case "empty-message":
					result = `{"kind":"message"}`
				case "message":
					result = `{"kind":"message","parts":[{"kind":"text","text":"远端说明"}]}`
				}
				fmt.Fprintf(w, `{"id":%q,"jsonrpc":"2.0","result":%s}`, req.ID, result)
			}))
			defer server.Close()

			tool := tools.NewA2ATool()
			if err := tool.Initialize(t.Context(), &tools.A2AConfig{Agents: []tools.A2AAgent{{Name: "helper", URL: server.URL}}}); err != nil {
				t.Fatal(err)
			}
			defer tool.Cleanup()
			agentID, wantSends := "helper", int32(1)
			if tc.state == "unknown-agent" {
				agentID, wantSends = "missing", 0
			}
			provider := &adapterLLM{responses: []*llmcore.LLMResponse{a2aCall("c1", agentID)}}
			if tc.wantStatus == "" {
				// 若把错误交还模型，模型可以用新的调用 ID 再次发起同一任务。
				provider.responses = append(provider.responses, a2aCall("c2", agentID))
			}
			ledger := &memoryToolLedger{}
			a := NewReActAgent("s", adapterSettings(), provider, []tools.Tool{tool})
			a.toolGuard = newToolOperationGuard(ledger, "run", "owner", 1)
			_, err := a.InvokeWithoutStreaming(t.Context(), "test", "汇总订单")
			if sends.Load() != wantSends || ledger.begins != 1 || ledger.lastStatus != tc.wantStatus {
				t.Fatalf("sends=%d, ledger=%+v, err=%v", sends.Load(), ledger, err)
			}
			if tc.wantStatus == "" {
				if !errors.Is(err, ErrToolOutcomeUnknown) || ledger.finishes != 0 || provider.calls != 1 {
					t.Fatalf("uncertain outcome: err=%v, ledger=%+v, calls=%d", err, ledger, provider.calls)
				}
				if tc.state != "lost-response" && tc.state != "empty-message" && (!strings.Contains(err.Error(), "T1") || !strings.Contains(err.Error(), tc.state)) {
					t.Fatalf("missing remote task ID or state: %v", err)
				}
				return
			}
			if err != nil || ledger.finishes != 1 || provider.calls != 2 {
				t.Fatalf("known outcome: err=%v, ledger=%+v, calls=%d", err, ledger, provider.calls)
			}
			messages := provider.requests[1]
			var result model.ToolResult
			if err := json.Unmarshal([]byte(messages[len(messages)-1].ContentText), &result); err != nil {
				t.Fatal(err)
			}
			if result.Success != (tc.wantStatus == "succeeded") {
				t.Fatalf("LLM received %+v", result)
			}
			if tc.wantStatus == "failed" && wantSends > 0 {
				for _, want := range []string{"T1", tc.state, "远端说明"} {
					if !strings.Contains(result.Message, want) {
						t.Errorf("tool message %q lacks %q", result.Message, want)
					}
				}
			}
		})
	}
}

func a2aCall(id, agentID string) *llmcore.LLMResponse {
	return &llmcore.LLMResponse{
		Message: llmcore.Message{Role: model.RoleAssistant, ToolCalls: []llmcore.ToolCall{{
			ID: id, Type: "function",
			Function: llmcore.ToolCallFunction{
				Name: "a2a", Arguments: fmt.Sprintf(`{"action":"call_agent","agent_id":%q,"task":"汇总订单"}`, agentID),
			},
		}}},
		FinishReason: llmcore.FinishReasonToolCalls,
	}
}
