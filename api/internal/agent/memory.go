package agent

import (
	"sync"

	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
)

// Memory 记忆接口
type Memory interface {
	// Add 添加消息到记忆
	Add(msg llmcore.Message) error
	// MergeMessages 批量合并消息到记忆（用于把一轮 ReAct 循环的完整对话写入记忆）
	MergeMessages(msgs []llmcore.Message) error
	// GetMessages 获取消息列表
	GetMessages() []llmcore.Message
	// Clear 清空记忆
	Clear()
}

// 只限制运行期缓存的长度，不改变已持久化的对话和检查点。
const maxMemoryMessages = 256

// SimpleMemory 简单记忆实现
type SimpleMemory struct {
	mu       sync.RWMutex
	messages []llmcore.Message
}

// NewSimpleMemory 创建简单记忆
func NewSimpleMemory() *SimpleMemory {
	return &SimpleMemory{
		messages: make([]llmcore.Message, 0),
	}
}

func (m *SimpleMemory) Add(msg llmcore.Message) error {
	return m.MergeMessages([]llmcore.Message{msg})
}

func (m *SimpleMemory) MergeMessages(msgs []llmcore.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = append(m.messages, msgs...)
	if start := len(m.messages) - maxMemoryMessages; start > 0 {
		// 切点落在工具组中间时，去掉已失去对应 assistant 调用的结果。
		for start < len(m.messages) && m.messages[start].Role == model.RoleTool {
			start++
		}
		m.messages = append([]llmcore.Message(nil), m.messages[start:]...)
	}
	return nil
}

func (m *SimpleMemory) GetMessages() []llmcore.Message {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]llmcore.Message, len(m.messages))
	copy(result, m.messages)
	return result
}

func (m *SimpleMemory) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = make([]llmcore.Message, 0)
}
