package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/sonic"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// TestA2AAgentCard_ResolveEndpoint 守护卡片端点解析契约：
// 必须兼容 v1.0（supportedInterfaces）与 v0.3（根层 url）两版结构。
func TestA2AAgentCard_ResolveEndpoint(t *testing.T) {
	tests := []struct {
		name        string
		card        *A2AAgentCard
		wantURL     string
		wantVersion string
		wantErr     bool
	}{
		{
			name: "v1.0 supportedInterfaces 选 JSONRPC",
			card: &A2AAgentCard{
				SupportedInterfaces: []A2AInterface{
					{URL: "https://a.example.com/http", ProtocolBinding: "HTTP+JSON", ProtocolVersion: "1.0"},
					{URL: "https://a.example.com/rpc", ProtocolBinding: "JSONRPC", ProtocolVersion: "1.0"},
				},
			},
			wantURL:     "https://a.example.com/rpc",
			wantVersion: "1.0",
		},
		{
			name: "v0.3 回退根层 url",
			card: &A2AAgentCard{
				URL:             "https://a.example.com/spec03",
				ProtocolVersion: "0.3.0",
			},
			wantURL:     "https://a.example.com/spec03",
			wantVersion: "0.3.0",
		},
		{
			name: "v1.0 interface 未声明 binding 默认视为 JSONRPC",
			card: &A2AAgentCard{
				SupportedInterfaces: []A2AInterface{
					{URL: "https://a.example.com/rpc"},
				},
			},
			wantURL: "https://a.example.com/rpc",
		},
		{
			name:    "空卡片报错",
			card:    &A2AAgentCard{},
			wantErr: true,
		},
		{
			name:    "nil 卡片报错",
			card:    nil,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, version, err := tt.card.ResolveEndpoint()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ResolveEndpoint() 期望返回错误，实际 url=%q", url)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveEndpoint() 意外错误: %v", err)
			}
			if url != tt.wantURL {
				t.Errorf("url = %q, want %q", url, tt.wantURL)
			}
			if version != tt.wantVersion {
				t.Errorf("version = %q, want %q", version, tt.wantVersion)
			}
		})
	}
}

// TestA2AAgentCapabilities_CanStream 守护 v1.0/v0.3 命名的聚合判断。
func TestA2AAgentCapabilities_CanStream(t *testing.T) {
	tests := []struct {
		name string
		cap  *A2AAgentCapabilities
		want bool
	}{
		{"nil", nil, false},
		{"v1.0 streaming", &A2AAgentCapabilities{Streaming: true}, true},
		{"v0.3 supportsStreaming", &A2AAgentCapabilities{SupportsStreaming: true}, true},
		{"都不支持", &A2AAgentCapabilities{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cap.CanStream(); got != tt.want {
				t.Errorf("CanStream() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewA2AClientUsesDefaultTimeout(t *testing.T) {
	if got := NewA2AClient(0).httpClient.Timeout; got != defaultA2AHTTPTimeout {
		t.Fatalf("HTTP timeout = %s, want default %s", got, defaultA2AHTTPTimeout)
	}
}

func TestA2AClientSendMessageValidatesRPCEnvelope(t *testing.T) {
	client := NewA2AClient(time.Second)
	client.httpClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			t.Errorf("request method = %s, want POST", req.Method)
		}
		if got := req.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}

		var rpcReq A2AJSONRPCRequest
		if err := sonic.ConfigDefault.NewDecoder(req.Body).Decode(&rpcReq); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if rpcReq.JSONRPC != a2aJSONRPCVersion || rpcReq.Method != a2aMethodMessageSend {
			t.Errorf("request = %+v, want JSON-RPC message/send", rpcReq)
		}
		responseBody, err := sonic.Marshal(map[string]interface{}{
			"jsonrpc": a2aJSONRPCVersion,
			"id":      rpcReq.ID,
			"result":  map[string]interface{}{"kind": "message", "role": "agent", "parts": []interface{}{map[string]interface{}{"kind": "text", "text": "ok"}}},
		})
		if err != nil {
			t.Fatalf("marshal response: %v", err)
		}
		return jsonResponse(string(responseBody)), nil
	})

	result, err := client.SendMessage(context.Background(), "https://remote.example/rpc", A2AMessage{
		Role:  a2aRoleUser,
		Parts: []A2APart{{Kind: a2aPartKindText, Text: "hello"}},
	})
	if err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}
	if result.Message == nil || result.ExtractText() != "ok" {
		t.Fatalf("SendMessage() result = %+v, want message text ok", result)
	}
}

func TestA2AClientRejectsInvalidRPCEnvelope(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "wrong JSON-RPC version", body: `{"jsonrpc":"1.0","id":"request-id","result":{}}`},
		{name: "mismatched request id", body: `{"jsonrpc":"2.0","id":"other-id","result":{}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := NewA2AClient(time.Second)
			client.httpClient.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(tt.body), nil
			})
			if _, err := client.doRPC(context.Background(), "https://remote.example/rpc", a2aMethodTasksGet, A2ATaskParams{ID: "t1"}); err == nil {
				t.Fatal("doRPC() error = nil, want invalid response envelope error")
			}
		})
	}
}

// TestParseA2AResult 守护 message/send 响应 kind 分派：task 与 message 二选一。
func TestParseA2AResult(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		wantTask bool
		wantMsg  bool
		wantText string
	}{
		{
			name:     "失败状态的说明不能被中间产物掩盖",
			raw:      `{"kind":"task","id":"t5","status":{"state":"failed","message":{"parts":[{"kind":"text","text":"提交失败"}]}},"artifacts":[{"parts":[{"kind":"text","text":"已生成草稿"}]}]}`,
			wantTask: true,
			wantText: "提交失败",
		},
		{
			name:     "task 响应",
			raw:      `{"kind":"task","id":"t1","status":{"state":"completed"},"artifacts":[{"parts":[{"kind":"text","text":"任务完成"}]}]}`,
			wantTask: true,
			wantText: "任务完成",
		},
		{
			name:     "message 直接响应",
			raw:      `{"kind":"message","messageId":"m1","role":"agent","parts":[{"kind":"text","text":"你好"}]}`,
			wantMsg:  true,
			wantText: "你好",
		},
		{
			// artifact 只含 file（无文本）时必须继续回退到 status.message，
			// 否则 failed/input-required 挂在状态上的文本会被漏掉。
			name:     "task 仅含 file artifact 时回退 status.message",
			raw:      `{"kind":"task","id":"t2","status":{"state":"failed","message":{"role":"agent","parts":[{"kind":"text","text":"执行失败：超时"}]}},"artifacts":[{"artifactId":"a1","parts":[{"kind":"file","file":{"uri":"https://x/report.pdf"}}]}]}`,
			wantTask: true,
			wantText: "执行失败：超时",
		},
		{
			// artifact 含非空文本时优先于 status.message。
			name:     "task artifacts 文本优先于 status.message",
			raw:      `{"kind":"task","id":"t3","status":{"state":"completed","message":{"role":"agent","parts":[{"kind":"text","text":"状态文本"}]}},"artifacts":[{"artifactId":"a2","parts":[{"kind":"text","text":"产物文本"}]}]}`,
			wantTask: true,
			wantText: "产物文本",
		},
		{
			// artifact 只有空字符串文本（提不出内容）时也要回退。
			name:     "task artifact 文本为空时回退 status.message",
			raw:      `{"kind":"task","id":"t4","status":{"state":"input-required","message":{"role":"agent","parts":[{"kind":"text","text":"请补充参数"}]}},"artifacts":[{"artifactId":"a3","parts":[{"kind":"text","text":""}]}]}`,
			wantTask: true,
			wantText: "请补充参数",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseA2AResult(json.RawMessage(tt.raw))
			if err != nil {
				t.Fatalf("parseA2AResult() 错误: %v", err)
			}
			if (result.Task != nil) != tt.wantTask {
				t.Errorf("Task = %v, want %v", result.Task != nil, tt.wantTask)
			}
			if (result.Message != nil) != tt.wantMsg {
				t.Errorf("Message = %v, want %v", result.Message != nil, tt.wantMsg)
			}
			if tt.wantText != "" {
				if got := result.ExtractText(); got != tt.wantText {
					t.Errorf("ExtractText() = %q, want %q", got, tt.wantText)
				}
			}
		})
	}
}

func TestA2AClientValidatesTaskReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		valid        bool
	}{
		{"task", `{"kind":"task","id":"t1","status":{"state":"canceled"}}`, true},
		{"legacy", `{"id":"t1","status":{"state":"canceled"}}`, true},
		{"other task", `{"kind":"task","id":"other","status":{"state":"completed"}}`, false},
		{"wrong kind", `{"kind":"message","id":"t1","status":{"state":"completed"}}`, false},
		{"missing state", `{"kind":"task","id":"t1"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewA2AClient(time.Second)
			client.httpClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var rpcReq A2AJSONRPCRequest
				if err := json.NewDecoder(req.Body).Decode(&rpcReq); err != nil {
					return nil, err
				}
				return jsonResponse(`{"jsonrpc":"2.0","id":"` + rpcReq.ID + `","result":` + tc.result + `}`), nil
			})
			for _, call := range []struct {
				name   string
				invoke func(context.Context, string, string) (*A2ATask, error)
			}{
				{"tasks/get", client.GetTask},
				{"tasks/cancel", client.CancelTask},
			} {
				task, err := call.invoke(t.Context(), "https://remote.example/rpc", "t1")
				if (err == nil) != tc.valid || (task != nil) != tc.valid {
					t.Errorf("%s receipt: task=%+v err=%v", call.name, task, err)
				}
			}
		})
	}
}

func TestA2ADirectMessageRequiresContent(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{`{"kind":"message"}`, false},
		{`{"kind":"message","parts":[]}`, false},
		{`{"kind":"message","parts":[{"kind":"text","text":" "}]}`, false},
		{`{"kind":"message","parts":[{"kind":"data","data":null}]}`, false},
		{`{"kind":"message","parts":[{"kind":"file","file":{"name":"report.csv"}}]}`, false},
		{`{"kind":"message","parts":[{"kind":"data","data":{"count":0}}]}`, true},
		{`{"kind":"message","parts":[{"kind":"file","file":{"bytes":"YQ=="}}]}`, true},
		{`{"kind":"message","parts":[{"kind":"file","file":{"uri":"https://remote.example/report.csv"}}]}`, true},
	} {
		result, err := parseA2AResult(json.RawMessage(tc.raw))
		if (err == nil) != tc.valid || (result != nil) != tc.valid {
			t.Errorf("response=%s result=%+v err=%v", tc.raw, result, err)
		}
	}
}

func TestParseA2AResultRejectsUnknownKindOrMissingTaskID(t *testing.T) {
	for _, raw := range []string{
		`{"kind":"unknown","id":"t1"}`,
		`{"id":"legacy-task","status":{"state":"working"}}`,
		`{"kind":"task","status":{"state":"completed"}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			if _, err := parseA2AResult(json.RawMessage(raw)); err == nil {
				t.Fatal("parseA2AResult() accepted invalid result")
			}
		})
	}
}

func TestA2AClientManagerUsesConfiguredTimeout(t *testing.T) {
	manager := NewA2AClientManager()
	want := 250 * time.Millisecond

	if err := manager.Initialize(context.Background(), &A2AClientManagerConfig{Timeout: want}); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	if got := manager.client.httpClient.Timeout; got != want {
		t.Fatalf("HTTP timeout = %s, want %s", got, want)
	}
}

func TestA2AClientManagerRejectsInvalidServerConfig(t *testing.T) {
	tests := []struct {
		name    string
		servers []A2AServerConfig
		want    string
	}{
		{name: "empty id", servers: []A2AServerConfig{{BaseURL: "https://remote.example"}}, want: "ID 不能为空"},
		{name: "empty url", servers: []A2AServerConfig{{ID: "remote"}}, want: "地址不能为空"},
		{name: "duplicate id", servers: []A2AServerConfig{
			{ID: "remote", BaseURL: "https://one.example"},
			{ID: "remote", BaseURL: "https://two.example"},
		}, want: "ID 重复"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := NewA2AClientManager()
			err := manager.Initialize(context.Background(), &A2AClientManagerConfig{Servers: tt.servers})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Initialize() error = %v, want message containing %q", err, tt.want)
			}
		})
	}
}

func TestA2AClientManagerCleanupInvalidatesInFlightInitialize(t *testing.T) {
	manager := NewA2AClientManager()
	requestStarted := make(chan struct{})
	releaseResponse := make(chan struct{})
	var once sync.Once
	manager.client.httpClient.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		once.Do(func() { close(requestStarted) })
		<-releaseResponse
		return jsonResponse(`{"name":"remote","url":"https://remote.example/rpc"}`), nil
	})

	initErr := make(chan error, 1)
	go func() {
		initErr <- manager.Initialize(context.Background(), &A2AClientManagerConfig{
			Servers: []A2AServerConfig{{ID: "remote", BaseURL: "https://remote.example"}},
		})
	}()

	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("Initialize() did not start the Agent Card request")
	}
	if err := manager.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	close(releaseResponse)

	select {
	case err := <-initErr:
		if !errors.Is(err, ErrA2AInitializationSuperseded) {
			t.Fatalf("Initialize() error = %v, want %v", err, ErrA2AInitializationSuperseded)
		}
	case <-time.After(time.Second):
		t.Fatal("Initialize() did not return after its response was released")
	}
	if got := len(manager.GetAgentCards()); got != 0 {
		t.Fatalf("GetAgentCards() count = %d, want 0 after Cleanup", got)
	}
}

func TestA2AClientManagerAgentCardsAreIsolatedSnapshots(t *testing.T) {
	manager := NewA2AClientManager()
	manager.agents["remote"] = &A2ARemoteAgent{Card: &A2AAgentCard{
		Name:     "remote",
		Metadata: map[string]interface{}{"owner": "original"},
	}}

	first := manager.GetAgentCards()
	first["remote"].Name = "mutated"
	first["remote"].Metadata["owner"] = "mutated"

	second := manager.GetAgentCards()
	if second["remote"].Name != "remote" {
		t.Fatalf("card name = %q, want isolated original", second["remote"].Name)
	}
	if second["remote"].Metadata["owner"] != "original" {
		t.Fatalf("card metadata = %v, want isolated original", second["remote"].Metadata)
	}
}

func TestA2AClientManagerAuthRequiredDoesNotPoll(t *testing.T) {
	manager := NewA2AClientManager()
	task := &A2ATask{Status: A2ATaskStatus{State: a2aTaskStateAuthRequired}}

	got, err := manager.pollUntilSettled(context.Background(), manager.client, "https://remote.example/rpc", task)
	if err != nil {
		t.Fatalf("pollUntilSettled() error = %v, want nil", err)
	}
	if got != task {
		t.Fatalf("pollUntilSettled() returned a different task: got %+v, want %+v", got, task)
	}
}

func TestA2AClientManagerUnknownTaskStateFailsFast(t *testing.T) {
	manager := NewA2AClientManager()
	task := &A2ATask{Status: A2ATaskStatus{State: "future-state"}}
	var requests int
	manager.client.httpClient.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected tasks/get request")
	})

	_, err := manager.pollUntilSettled(context.Background(), manager.client, "https://remote.example/rpc", task)
	if err == nil {
		t.Fatal("pollUntilSettled() error = nil, want unknown state error")
	}
	if !strings.Contains(err.Error(), "未知任务状态") {
		t.Fatalf("pollUntilSettled() error = %q, want unknown state context", err)
	}
	if requests != 0 {
		t.Fatalf("tasks/get requests = %d, want 0 for unknown state", requests)
	}
}

func TestA2AClientManagerPollRejectsNilTask(t *testing.T) {
	manager := NewA2AClientManager()
	if _, err := manager.pollUntilSettled(context.Background(), manager.client, "https://remote.example/rpc", nil); err == nil {
		t.Fatal("pollUntilSettled() error = nil, want nil task error")
	}
}

func TestA2AClientManagerPollCancelsRemoteTaskOnContextCancellation(t *testing.T) {
	manager := NewA2AClientManager()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var methods []string
	manager.client.httpClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var rpcReq A2AJSONRPCRequest
		if err := sonic.ConfigDefault.NewDecoder(req.Body).Decode(&rpcReq); err != nil {
			t.Fatalf("decode cancellation request: %v", err)
		}
		methods = append(methods, rpcReq.Method)
		body, err := sonic.Marshal(map[string]interface{}{
			"jsonrpc": a2aJSONRPCVersion,
			"id":      rpcReq.ID,
			"result": map[string]interface{}{
				"kind":   a2aKindTask,
				"id":     "task-1",
				"status": map[string]string{"state": a2aTaskStateCanceled},
			},
		})
		if err != nil {
			t.Fatalf("marshal cancellation response: %v", err)
		}
		return jsonResponse(string(body)), nil
	})

	_, err := manager.pollUntilSettled(ctx, manager.client, "https://remote.example/rpc", &A2ATask{
		ID: "task-1", Status: A2ATaskStatus{State: a2aTaskStateWorking},
	})
	if err == nil {
		t.Fatal("pollUntilSettled() error = nil, want local cancellation error")
	}
	if !reflect.DeepEqual(methods, []string{a2aMethodTasksCancel}) {
		t.Fatalf("remote methods = %v, want only %q", methods, a2aMethodTasksCancel)
	}
}

func TestA2AClientManagerCancelRejectsMissingEndpoint(t *testing.T) {
	manager := NewA2AClientManager()
	manager.agents["remote"] = &A2ARemoteAgent{Card: &A2AAgentCard{Name: "remote"}}
	if _, err := manager.CancelTask(context.Background(), "remote", "task-1"); err == nil {
		t.Fatal("CancelTask() error = nil, want missing endpoint error")
	}
}

// TestA2AJSONRPCError_CodeIsInt 守护 JSON-RPC 2.0 错误 code 必须是整数解析。
// 旧实现用 string 承载，遇到规范返回的整数 code 会反序列化失败。
func TestA2AJSONRPCError_CodeIsInt(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0","id":"1","error":{"code":-32600,"message":"Invalid Request"}}`)
	var resp A2AJSONRPCResponse
	if err := sonic.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("解析 JSON-RPC 错误响应失败: %v", err)
	}
	if resp.Error == nil {
		t.Fatal("期望解析出 Error，实际为 nil")
	}
	if resp.Error.Code != -32600 {
		t.Errorf("Error.Code = %d, want -32600", resp.Error.Code)
	}
	if resp.Error.Message != "Invalid Request" {
		t.Errorf("Error.Message = %q, want %q", resp.Error.Message, "Invalid Request")
	}
}
