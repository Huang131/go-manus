package mcp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// MCPClientManager 测试
// ============================================================================

func TestMCPClientManager_New(t *testing.T) {
	manager := NewMCPClientManager(nil)
	require.NotNil(t, manager, "NewMCPClientManager should return non-nil manager")
}

func TestMCPClientManager_GetClient(t *testing.T) {
	manager := NewMCPClientManager(nil)
	_, ok := manager.GetClient("nonexistent")
	assert.False(t, ok, "GetClient should return false for nonexistent client")
}

func TestMCPClientManager_ListAllTools_Empty(t *testing.T) {
	manager := NewMCPClientManager(nil)
	tools, err := manager.ListAllTools(nil)
	require.NoError(t, err, "ListAllTools should not return error for nil config")
	assert.Empty(t, tools, "ListAllTools should return empty map")
}

func TestMCPClientManager_Close(t *testing.T) {
	manager := NewMCPClientManager(nil)
	err := manager.Close()
	require.NoError(t, err, "Close should not return error for nil config")
}

func TestMCPClientManagerInitializeReturnsConnectionFailure(t *testing.T) {
	manager := NewMCPClientManager(&model.MCPConfig{Servers: []model.MCPServer{{
		Name:    "missing",
		Command: "/definitely/not/a/mcp-server",
	}}})

	err := manager.Initialize(context.Background())
	require.Error(t, err, "Initialize should expose MCP connection failures")
	assert.Empty(t, manager.clients, "failed initialization must not retain partial clients")
}

func TestMCPClientManagerInitializeRejectsDuplicateServerNames(t *testing.T) {
	manager := NewMCPClientManager(&model.MCPConfig{Servers: []model.MCPServer{
		{Name: "duplicate", Command: "/definitely/not/a/mcp-server"},
		{Name: "duplicate", Command: "/definitely/not/a/mcp-server"},
	}})

	err := manager.Initialize(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), `duplicate MCP server name "duplicate"`)
	assert.Empty(t, manager.clients)
}

func TestMCPClientManagerListAllToolsReturnsDiscoveryFailure(t *testing.T) {
	manager := NewMCPClientManager(nil)
	manager.clients["broken"] = &stubMCPClient{listErr: errors.New("protocol error")}

	_, err := manager.ListAllTools(context.Background())
	require.Error(t, err, "ListAllTools should expose discovery failures")
}

func TestMCPClientManagerListAllToolsDoesNotHoldManagerLockDuringDiscovery(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	manager := NewMCPClientManager(nil)
	manager.clients["slow"] = &stubMCPClient{listStarted: started, listRelease: release}

	done := make(chan error, 1)
	go func() {
		_, err := manager.ListAllTools(context.Background())
		done <- err
	}()
	<-started

	closeDone := make(chan error, 1)
	go func() { closeDone <- manager.Close() }()
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Close blocked while ListTools was in progress")
	}
	close(release)
	require.NoError(t, <-done)
}

type stubMCPClient struct {
	listErr     error
	listStarted chan struct{}
	listRelease chan struct{}
}

func (*stubMCPClient) Connect(context.Context) error { return nil }

func (c *stubMCPClient) ListTools(context.Context) ([]MCPToolInfo, error) {
	if c.listStarted != nil {
		close(c.listStarted)
		<-c.listRelease
	}
	return nil, c.listErr
}

func (*stubMCPClient) CallTool(context.Context, string, map[string]interface{}) (*MCPToolResult, error) {
	return nil, nil
}

func (*stubMCPClient) Close() error { return nil }

// ============================================================================
// 错误类型测试
// ============================================================================

func TestMCPServerError(t *testing.T) {
	err := &MCPServerError{Code: 500, Message: "internal error"}
	assert.Equal(t, "MCP server error [500]: internal error", err.Error())
}

func TestErrClientClosed(t *testing.T) {
	assert.Equal(t, "MCP client is closed", ErrClientClosed.Error())
}

func TestErrClientNotInitialized(t *testing.T) {
	assert.Equal(t, "MCP client not initialized", ErrClientNotInitialized.Error())
}

func TestErrInvalidResponse(t *testing.T) {
	assert.Equal(t, "invalid response format", ErrInvalidResponse.Error())
}

// ============================================================================
// MCPToolResult 测试
// ============================================================================

func TestMCPToolResult_MCPToolError(t *testing.T) {
	tests := []struct {
		name    string
		result  *MCPToolResult
		wantErr bool
		errMsg  string
	}{
		{
			name:    "success result",
			result:  &MCPToolResult{IsError: false, Content: []MCPContent{{Type: "text", Text: "ok"}}},
			wantErr: false,
			errMsg:  "",
		},
		{
			name:    "error result with content",
			result:  &MCPToolResult{IsError: true, Content: []MCPContent{{Type: "text", Text: "tool error"}}},
			wantErr: true,
			errMsg:  "tool error",
		},
		{
			name:    "error result without content",
			result:  &MCPToolResult{IsError: true, Content: []MCPContent{}},
			wantErr: false,
			errMsg:  "",
		},
		{
			name:    "nil result",
			result:  nil,
			wantErr: false,
			errMsg:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.result == nil {
				return // nil receiver test
			}
			err := tt.result.MCPToolError()
			if tt.wantErr {
				require.Error(t, err)
				assert.Equal(t, tt.errMsg, err.Error())
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// ============================================================================
// 解析函数测试
// ============================================================================

func TestParseToolInfos(t *testing.T) {
	tests := []struct {
		name    string
		input   map[string]interface{}
		want    []MCPToolInfo
		wantErr bool
	}{
		{
			name: "valid tools",
			input: map[string]interface{}{
				"tools": []interface{}{
					map[string]interface{}{
						"name":        "read_file",
						"description": "Read a file",
						"inputSchema": map[string]interface{}{"type": "object"},
					},
					map[string]interface{}{
						"name":        "write_file",
						"description": "Write a file",
					},
				},
			},
			want: []MCPToolInfo{
				{Name: "read_file", Description: "Read a file", InputSchema: map[string]interface{}{"type": "object"}},
				{Name: "write_file", Description: "Write a file"},
			},
			wantErr: false,
		},
		{
			name:    "missing tools field",
			input:   map[string]interface{}{},
			want:    []MCPToolInfo{},
			wantErr: false,
		},
		{
			name:    "invalid tools format",
			input:   map[string]interface{}{"tools": "not an array"},
			want:    nil,
			wantErr: true,
		},
		{
			name: "partial tool data",
			input: map[string]interface{}{
				"tools": []interface{}{
					"not a map",
					map[string]interface{}{"name": "valid_tool"},
					nil,
				},
			},
			want: []MCPToolInfo{
				{Name: "valid_tool"},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseToolInfos(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrInvalidResponse))
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestParseToolResult(t *testing.T) {
	tests := []struct {
		name  string
		input map[string]interface{}
		want  *MCPToolResult
	}{
		{
			name: "valid content",
			input: map[string]interface{}{
				"isError": true,
				"content": []interface{}{
					map[string]interface{}{"type": "text", "text": "Hello World"},
					map[string]interface{}{"type": "image", "text": "data:image/png;base64,..."},
				},
			},
			want: &MCPToolResult{
				IsError: true,
				Content: []MCPContent{
					{Type: "text", Text: "Hello World"},
					{Type: "image", Text: "data:image/png;base64,..."},
				},
			},
		},
		{
			name:  "missing content",
			input: map[string]interface{}{},
			want:  &MCPToolResult{Content: []MCPContent{}},
		},
		{
			name:  "invalid content format",
			input: map[string]interface{}{"content": "not an array"},
			want:  &MCPToolResult{Content: []MCPContent{}},
		},
		{
			name: "partial content items",
			input: map[string]interface{}{
				"content": []interface{}{
					"not a map",
					nil,
					map[string]interface{}{"type": "text", "text": "valid"},
				},
			},
			want: &MCPToolResult{
				Content: []MCPContent{
					{Type: "text", Text: "valid"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseToolResult(tt.input)
			assert.Equal(t, tt.want, got)
		})
	}
}

// ============================================================================
// StdioMCPClient 配置测试
// ============================================================================

func TestNewStdioMCPClient(t *testing.T) {
	cfg := StdioMCPClientConfig{
		Command: "node",
		Args:    []string{"server.js"},
		Env:     map[string]string{"KEY": "value"},
	}

	client := NewStdioMCPClient("test-server", cfg)

	require.NotNil(t, client)
	assert.Equal(t, "test-server", client.serverName)
	assert.Equal(t, 1, client.nextID)
	assert.NotNil(t, client.cmd)
	assert.Equal(t, cfg.Env, client.env)
}

func TestStdioMCPClient_Close_Idempotent(t *testing.T) {
	client := &StdioMCPClient{
		serverName: "test",
		nextID:     1,
	}

	// 第一次 Close 应该成功
	err1 := client.Close()
	require.NoError(t, err1)
	assert.True(t, client.closed.Load())

	// 第二次 Close 应该幂等返回 nil
	err2 := client.Close()
	require.NoError(t, err2)
}

// ============================================================================
// JSON-RPC 解析测试
// ============================================================================

func TestMCPResponse_Error(t *testing.T) {
	resp := &MCPResponse{
		JSONRPC: "2.0",
		ID:      1,
		Error: &MCPError{
			Code:    -32600,
			Message: "Invalid Request",
		},
	}

	require.NotNil(t, resp.Error)
	assert.Equal(t, -32600, resp.Error.Code)
	assert.Equal(t, "Invalid Request", resp.Error.Message)
}

func TestMCPResponse_Result(t *testing.T) {
	resp := &MCPResponse{
		JSONRPC: "2.0",
		ID:      1,
		Result: map[string]interface{}{
			"tools": []interface{}{},
		},
	}

	require.NotNil(t, resp.Result)
	result := resp.Result.(map[string]interface{})
	tools := result["tools"].([]interface{})
	assert.Empty(t, tools)
}

// pipeClient 使用真实系统管道，测试代码只保留模拟服务端的两端。
func pipeClient(t *testing.T) (*StdioMCPClient, *os.File, *os.File) {
	t.Helper()
	requests, stdin, err := os.Pipe()
	require.NoError(t, err)
	responses, stdout, err := os.Pipe()
	require.NoError(t, err)
	client := NewStdioMCPClient("pipe", StdioMCPClientConfig{})
	client.stdin, client.stdout, client.reader = stdin, responses, bufio.NewReader(responses)
	t.Cleanup(func() {
		_ = requests.Close()
		_ = stdout.Close()
		_ = client.Close()
	})
	require.NoError(t, requests.SetReadDeadline(time.Now().Add(3*time.Second)))
	return client, requests, stdout
}

func awaitMCPCall(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("MCP request did not finish")
		return nil
	}
}

func TestMCPPipeInterruption(t *testing.T) {
	for _, mode := range []string{"cancel read", "cancel write", "close read", "close write"} {
		t.Run(mode, func(t *testing.T) {
			client, requests, _ := pipeClient(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			args := map[string]interface{}{}
			if strings.HasSuffix(mode, "write") {
				// 只消费一个字节，请求大于管道容量，发送方将阻塞在 Write。
				args["text"] = strings.Repeat("x", 2<<20)
			}
			done := make(chan error, 1)
			go func() {
				_, err := client.CallTool(ctx, "test", args)
				done <- err
			}()
			_, err := io.ReadFull(requests, make([]byte, 1))
			require.NoError(t, err)
			if strings.HasPrefix(mode, "cancel") {
				cancel()
				require.ErrorIs(t, awaitMCPCall(t, done), context.Canceled)
			} else {
				closed := make(chan error, 2)
				for range 2 {
					go func() { closed <- client.Close() }()
				}
				require.NoError(t, awaitMCPCall(t, closed))
				require.NoError(t, awaitMCPCall(t, closed))
				require.Error(t, awaitMCPCall(t, done))
			}
			_, err = client.ListTools(context.Background())
			require.ErrorIs(t, err, ErrClientClosed)
		})
	}
}

func TestMCPQueuedCancellationKeepsActiveRequest(t *testing.T) {
	client, requests, responses := pipeClient(t)
	done := make(chan error, 1)
	go func() {
		_, err := client.ListTools(context.Background())
		done <- err
	}()
	line, err := bufio.NewReader(requests).ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, line, `"id":1`)
	ctx, cancel := context.WithCancel(context.Background())
	queued := make(chan error, 1)
	go func() {
		_, err := client.CallTool(ctx, "cancelled", nil)
		queued <- err
	}()
	cancel()
	require.ErrorIs(t, awaitMCPCall(t, queued), context.Canceled)
	_, err = io.WriteString(responses, `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}
{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}
`)
	require.NoError(t, err)
	require.NoError(t, awaitMCPCall(t, done))
	require.Equal(t, 2, client.nextID)
	require.False(t, client.closed.Load())
}

func TestMCPPipeRejectsUnexpectedResponse(t *testing.T) {
	for _, response := range []string{`{"jsonrpc":"2.0","id":2,"result":{}}`, `{"jsonrpc":"1.0","id":1,"result":{}}`} {
		client, _, responses := pipeClient(t)
		_, err := io.WriteString(responses, response+"\n")
		require.NoError(t, err)
		_, err = client.ListTools(context.Background())
		require.ErrorIs(t, err, ErrInvalidResponse)
	}
}

// 子进程收到初始化请求后不回包，确保 Close 能中断 Connect 并回收进程。
func TestMCPConnectInterruptedByClose(t *testing.T) {
	if ready := os.Getenv("GO_MANUS_MCP_TEST_READY"); ready != "" {
		if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
			os.Exit(2)
		}
		if err := os.WriteFile(ready, nil, 0600); err != nil {
			os.Exit(3)
		}
		time.Sleep(10 * time.Second)
		os.Exit(4)
	}
	ready := t.TempDir() + "/ready"
	client := NewStdioMCPClient("test", StdioMCPClientConfig{
		Command: os.Args[0], Args: []string{"-test.run=^TestMCPConnectInterruptedByClose$"},
		Env: map[string]string{"GO_MANUS_MCP_TEST_READY": ready},
	})
	t.Cleanup(func() { _ = client.Close() })
	cmd := client.cmd
	done := make(chan error, 1)
	go func() { done <- client.Connect(context.Background()) }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, client.Close())
	require.Error(t, awaitMCPCall(t, done))
	require.NotNil(t, cmd.ProcessState)
	require.Nil(t, client.stdin)
	require.Nil(t, client.stdout)
	require.Nil(t, client.reader)
	require.ErrorIs(t, client.Connect(context.Background()), ErrClientClosed)
}
