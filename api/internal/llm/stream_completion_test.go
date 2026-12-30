package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Huang131/go-manus/api/internal/llmcore"
)

// 只返回部分正文的 200 响应应产生错误增量，否则路由层会误记一次成功。
func TestStreamRejectsMissingFinishReason(t *testing.T) {
	for _, tt := range []struct{ name, body string }{
		{"openai", `data: {"choices":[{"delta":{"content":"partial"}}]}

`},
		{"anthropic", `event: content_block_delta
data: {"delta":{"type":"text_delta","text":"partial"}}

`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
			})
			var client StreamingLLM
			if tt.name == "openai" {
				client = newTransportClient(t, transport)
			} else {
				c := newAnthropicTestClient(t, nil, http.StatusOK, nil)
				c.httpClient.Transport = transport
				client = c
			}
			deltas, err := client.Stream(t.Context(), &LLMRequest{})
			if err != nil {
				t.Fatal(err)
			}
			var got []llmcore.LLMDelta
			for d := range deltas {
				got = append(got, d)
			}
			if len(got) != 2 || got[0].ContentText != "partial" || got[1].Error == "" {
				t.Fatalf("expected partial content then error, got %+v", got)
			}
		})
	}
}

// 读流超时必须保留超时原因。父任务仍有响应能力，错误不能被压成普通 EOF。
type timeoutBody struct{}

func (timeoutBody) Read([]byte) (int, error) { return 0, context.DeadlineExceeded }
func (timeoutBody) Close() error             { return nil }

func TestStreamReadFailurePreservesTimeout(t *testing.T) {
	client := newTransportClient(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: timeoutBody{}}, nil
	})
	deltas, err := client.Stream(t.Context(), &LLMRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var last llmcore.LLMDelta
	for delta := range deltas {
		last = delta
	}
	if last.Error == "" || !errors.Is(last.Cause, context.DeadlineExceeded) {
		t.Fatalf("expected typed deadline failure, got %+v", last)
	}
}
