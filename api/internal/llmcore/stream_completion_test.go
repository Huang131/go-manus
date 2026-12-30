package llmcore

import "testing"

// 聚合不能把普通 EOF 自动改成模型确认的 stop。
func TestMergeDeltasPreservesMissingFinish(t *testing.T) {
	resp := MergeDeltas("m", []LLMDelta{{ContentText: "partial"}})
	if resp.FinishReason != "" {
		t.Fatalf("invented finish reason %q", resp.FinishReason)
	}
}
