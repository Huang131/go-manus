package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"

	"github.com/Huang131/go-manus/api/pkg/httpconst"
)

// newA2ARequestID 生成 JSON-RPC 请求 ID。
func newA2ARequestID() string {
	return uuid.New().String()
}

// ============================================================================
// A2A 协议模型（JSON-RPC 2.0 over HTTP）
// ============================================================================

// A2APart 消息部分。
type A2APart struct {
	Kind     string                 `json:"kind"`               // "text" | "file" | "data"
	Text     string                 `json:"text,omitempty"`     // kind == "text"
	File     *A2AFilePart           `json:"file,omitempty"`     // kind == "file"
	Data     json.RawMessage        `json:"data,omitempty"`     // kind == "data"
	Metadata map[string]interface{} `json:"metadata,omitempty"` // 可选元数据
}

// A2AFilePart 文件部分。
type A2AFilePart struct {
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Bytes    string `json:"bytes,omitempty"` // base64 内容，与 URI 二选一
	URI      string `json:"uri,omitempty"`   // 远程地址，与 Bytes 二选一
}

// A2AMessage A2A 消息。
type A2AMessage struct {
	MessageID string                 `json:"messageId,omitempty"`
	ContextID string                 `json:"contextId,omitempty"`
	TaskID    string                 `json:"taskId,omitempty"`
	Role      string                 `json:"role"`           // "user" | "agent"
	Parts     []A2APart              `json:"parts"`          // 消息内容
	Kind      string                 `json:"kind,omitempty"` // message/send 直接响应时为 "message"
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
}

// 直接回复也可能只包含文件或结构化数据，不能只检查文本。
func (m A2AMessage) hasContent() bool {
	for _, part := range m.Parts {
		switch part.Kind {
		case a2aPartKindText:
			if strings.TrimSpace(part.Text) != "" {
				return true
			}
		case a2aPartKindFile:
			if file := part.File; file != nil && (strings.TrimSpace(file.URI) != "" || strings.TrimSpace(file.Bytes) != "") {
				return true
			}
		case a2aPartKindData:
			if data := bytes.TrimSpace(part.Data); len(data) != 0 && !bytes.Equal(data, []byte("null")) {
				return true
			}
		}
	}
	return false
}

// A2ATaskStatus 任务状态。
type A2ATaskStatus struct {
	State     string      `json:"state"`             // 见 A2A task state 常量
	Message   *A2AMessage `json:"message,omitempty"` // 伴随状态的消息（如 input-required 提问）
	Timestamp string      `json:"timestamp,omitempty"`
}

// A2AArtifact 任务工件。
type A2AArtifact struct {
	ArtifactID string                 `json:"artifactId,omitempty"` // 产物唯一标识（一个任务可产出多个）
	Name       string                 `json:"name,omitempty"`       // 产物名，如 "analysis-report.md"
	Parts      []A2APart              `json:"parts,omitempty"`      // 内容（复用 text/file/data 三态）
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
}

// A2ATask A2A 任务对象。
type A2ATask struct {
	ID        string                 `json:"id"`                  // 任务主键，轮询/取消的凭据
	ContextID string                 `json:"contextId,omitempty"` // 会话上下文分组
	Status    A2ATaskStatus          `json:"status"`
	Artifacts []A2AArtifact          `json:"artifacts,omitempty"` // 任务的"产出物"
	History   []A2AMessage           `json:"history,omitempty"`   // 消息历史
	Kind      string                 `json:"kind,omitempty"`      // "task"
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
}

// Completed 表示任务已成功完成。
func (t *A2ATask) Completed() bool {
	return t.Status.State == a2aTaskStateCompleted
}

// Terminal 包括成功、失败、取消和拒绝，不含等待输入或授权。
func (t *A2ATask) Terminal() bool {
	return isTerminalA2AState(t.Status.State)
}

// A2AResult message/send 的二选一结果：Task 或 Message。
type A2AResult struct {
	Task    *A2ATask    // kind == "task"
	Message *A2AMessage // kind == "message"
}

// ExtractText 从结果中提取纯文本内容（用于对齐工具层返回给 LLM 的可见文本）。
func (r *A2AResult) ExtractText() string {
	if r == nil {
		return ""
	}

	if r.Message != nil {
		return extractTextParts(r.Message.Parts)
	}
	if r.Task == nil {
		return ""
	}

	// 失败原因或等待输入的提问比中间产物更重要，成功时才优先展示产物。
	var statusText string
	if r.Task.Status.Message != nil {
		statusText = extractTextParts(r.Task.Status.Message.Parts)
		if !r.Task.Completed() && statusText != "" {
			return statusText
		}
	}
	artifactParts := make([]A2APart, 0, len(r.Task.Artifacts))
	for _, a := range r.Task.Artifacts {
		artifactParts = append(artifactParts, a.Parts...)
	}
	if text := extractTextParts(artifactParts); text != "" {
		return text
	}
	return statusText
}

// extractTextParts 拼接 parts 中所有非空 text 部分，忽略 file/data 等非文本类型。
func extractTextParts(parts []A2APart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Kind == a2aPartKindText && p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// ============================================================================
// JSON-RPC 2.0 信封
// ============================================================================

// A2AJSONRPCRequest JSON-RPC 2.0 请求。
type A2AJSONRPCRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      string      `json:"id"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params,omitempty"`
}

// A2AJSONRPCError JSON-RPC 2.0 错误对象。
// code 是整数（JSON-RPC 2.0 规范），不是字符串。
type A2AJSONRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error 实现 error 接口。
func (e *A2AJSONRPCError) Error() string {
	if e == nil {
		return "A2A JSON-RPC 错误"
	}
	return fmt.Sprintf("A2A JSON-RPC 错误 %d: %s", e.Code, e.Message)
}

// A2AJSONRPCResponse JSON-RPC 2.0 响应。
// id 用 RawMessage 承载，因为规范允许 string 或 number 两种形式。
type A2AJSONRPCResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *A2AJSONRPCError `json:"error,omitempty"`
}

// A2ARequestParams message/send 请求参数。
type A2ARequestParams struct {
	Message       A2AMessage             `json:"message"`
	Configuration map[string]interface{} `json:"configuration,omitempty"` // 发送控制参数
	Metadata      map[string]interface{} `json:"metadata,omitempty"`
}

// A2ATaskParams tasks/get、tasks/cancel 共用的请求参数。
type A2ATaskParams struct {
	ID       string                 `json:"id"`
	Metadata map[string]interface{} `json:"metadata,omitempty"`
}

// ============================================================================
// A2A JSON-RPC 客户端
// ============================================================================

// A2AClient 面向单个远程 Agent 的 A2A JSON-RPC 客户端。
// 持有 HTTP client，负责协议编码、发送与错误映射；不管理 Agent 卡片与路由。
type A2AClient struct {
	httpClient *http.Client
}

// NewA2AClient 创建 A2A 客户端。timeout 仅作兜底上限，实际以请求 ctx 的 deadline 为准。
func NewA2AClient(timeout time.Duration) *A2AClient {
	if timeout <= 0 {
		timeout = defaultA2AHTTPTimeout
	}
	return &A2AClient{
		httpClient: &http.Client{Timeout: timeout},
	}
}

// SendMessage 同步发送消息（message/send）。
// endpoint 为 JSON-RPC 调用端点；返回 Task 或 Message 二选一结果。
func (c *A2AClient) SendMessage(ctx context.Context, endpoint string, message A2AMessage) (*A2AResult, error) {
	resp, err := c.doRPC(ctx, endpoint, a2aMethodMessageSend, A2ARequestParams{Message: message})
	if err != nil {
		return nil, err
	}
	return parseA2AResult(resp.Result)
}

// GetTask 查询任务状态（tasks/get）。
func (c *A2AClient) GetTask(ctx context.Context, endpoint string, taskID string) (*A2ATask, error) {
	return c.requestTask(ctx, endpoint, a2aMethodTasksGet, taskID)
}

// CancelTask 取消任务（tasks/cancel）。
func (c *A2AClient) CancelTask(ctx context.Context, endpoint string, taskID string) (*A2ATask, error) {
	return c.requestTask(ctx, endpoint, a2aMethodTasksCancel, taskID)
}

func (c *A2AClient) requestTask(ctx context.Context, endpoint, method, taskID string) (*A2ATask, error) {
	resp, err := c.doRPC(ctx, endpoint, method, A2ATaskParams{ID: taskID})
	if err != nil {
		return nil, err
	}
	var task A2ATask
	if err := sonic.Unmarshal(resp.Result, &task); err != nil {
		return nil, fmt.Errorf("解析任务失败: %w", err)
	}
	// 兼容未声明 kind 的旧版任务回执，但明确返回其他类型时不能采信其状态。
	if task.Kind != "" && task.Kind != a2aKindTask {
		return nil, fmt.Errorf("%s 返回了无效的任务类型 %q", method, task.Kind)
	}
	if strings.TrimSpace(task.ID) == "" || task.ID != taskID {
		return nil, fmt.Errorf("远程任务 ID 不匹配: 请求 %q，收到 %q", taskID, task.ID)
	}
	if strings.TrimSpace(task.Status.State) == "" {
		return nil, fmt.Errorf("远程任务 %s 缺少状态", taskID)
	}
	return &task, nil
}

// doRPC 发送非流式 JSON-RPC 请求并返回已校验的响应。
func (c *A2AClient) doRPC(ctx context.Context, endpoint, method string, params interface{}) (*A2AJSONRPCResponse, error) {
	req := A2AJSONRPCRequest{
		JSONRPC: a2aJSONRPCVersion,
		ID:      newA2ARequestID(),
		Method:  method,
		Params:  params,
	}

	body, err := sonic.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("序列化请求失败: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("创建 HTTP 请求失败: %w", err)
	}
	httpReq.Header.Set("Content-Type", httpconst.ContentTypeJSON)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("调用远程 Agent 失败: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxA2AResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("调用远程 Agent 出错: HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	var rpcResp A2AJSONRPCResponse
	if err := sonic.Unmarshal(respBody, &rpcResp); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}
	if rpcResp.JSONRPC != a2aJSONRPCVersion {
		return nil, fmt.Errorf("响应 JSON-RPC 版本无效: %q", rpcResp.JSONRPC)
	}
	var responseID string
	if len(rpcResp.ID) == 0 || sonic.Unmarshal(rpcResp.ID, &responseID) != nil || responseID != req.ID {
		return nil, fmt.Errorf("响应 JSON-RPC 请求 ID 不匹配")
	}

	// JSON-RPC 层的错误应作为 error 返回（而非塞进结果），这是本次重构的关键修正。
	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	if len(rpcResp.Result) == 0 {
		return nil, fmt.Errorf("远程 Agent 返回空结果")
	}
	return &rpcResp, nil
}

// parseA2AResult 依据 kind 字段将 result 解析为 Task 或 Message。
func parseA2AResult(raw json.RawMessage) (*A2AResult, error) {
	var kind struct {
		Kind string `json:"kind"`
	}
	if err := sonic.Unmarshal(raw, &kind); err != nil {
		return nil, fmt.Errorf("解析响应结果失败: %w", err)
	}

	switch kind.Kind {
	case a2aKindMessage:
		var msg A2AMessage
		if err := sonic.Unmarshal(raw, &msg); err != nil {
			return nil, fmt.Errorf("解析消息失败: %w", err)
		}
		if !msg.hasContent() {
			return nil, fmt.Errorf("远程 Agent 返回的消息缺少有效内容")
		}
		return &A2AResult{Message: &msg}, nil
	case a2aKindTask:
		var task A2ATask
		if err := sonic.Unmarshal(raw, &task); err != nil {
			return nil, fmt.Errorf("解析任务失败: %w", err)
		}
		if strings.TrimSpace(task.ID) == "" {
			return nil, fmt.Errorf("远程 Agent 返回的任务缺少 ID")
		}
		return &A2AResult{Task: &task}, nil
	default:
		return nil, fmt.Errorf("不支持的 A2A 响应类型: %q", kind.Kind)
	}
}
