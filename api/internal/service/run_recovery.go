package service

import (
	"fmt"
	"strings"

	"github.com/Huang131/go-manus/api/internal/llmcore"
	"github.com/Huang131/go-manus/api/internal/model"
)

// BuildResumeMessages 从持久化的等待输入事实重建继续当前步骤所需的 LLM 上下文。
//
// 它不读取数据库、不获取工具，也不改变 Run 状态，因此同一输入总会得到同一角色和顺序。
func BuildResumeMessages(initialInput model.RunMessage, snapshot model.RunExecutionSnapshot, question model.RunMessage, answer model.RunMessage, history ...*model.RunMessage) ([]llmcore.Message, error) {
	if err := snapshot.ValidateWaitingInput(); err != nil {
		return nil, fmt.Errorf("invalid execution snapshot: %w", err)
	}
	if initialInput.Role != model.RoleUser {
		return nil, fmt.Errorf("initial input role must be user")
	}
	if question.ID != snapshot.WaitingCheckpoint.QuestionMessageID {
		return nil, fmt.Errorf("question message %q does not match checkpoint %q", question.ID, snapshot.WaitingCheckpoint.QuestionMessageID)
	}
	if question.Role != model.RoleAssistant {
		return nil, fmt.Errorf("waiting question role must be assistant")
	}
	if strings.TrimSpace(question.Content) == "" {
		return nil, fmt.Errorf("waiting question content is required")
	}
	if answer.Role != model.RoleUser {
		return nil, fmt.Errorf("waiting answer role must be user")
	}
	if answer.ReplyToMessageID != question.ID {
		return nil, fmt.Errorf("answer reply_to_message_id %q does not match question %q", answer.ReplyToMessageID, question.ID)
	}

	messages := make([]llmcore.Message, 0, len(snapshot.Steps)+3)
	messages = append(messages, resumeMessage(initialInput))
	for _, step := range snapshot.Steps {
		if step.Status != model.RunStepStatusCompleted {
			continue
		}
		messages = append(messages, llmcore.Message{
			Role:        model.RoleAssistant,
			ContentText: fmt.Sprintf("已完成步骤 %s：%s", step.ID, step.ResultSummary),
			Attachments: append([]string(nil), step.ArtifactRefs...),
		})
	}
	// 同一步骤可能反复等待。只恢复已提交且配对的历史问答，当前问答始终在末尾。
	// 时间戳有并列或跨节点偏差，不能假设一条回答的前一行一定是其问题。
	replies := make(map[string]*model.RunMessage)
	for _, item := range history {
		if item != nil && item.Role == model.RoleUser && item.ReplyToMessageID != "" {
			replies[item.ReplyToMessageID] = item
		}
	}
	for _, prior := range history {
		if prior == nil || prior.Role != model.RoleAssistant || prior.ID == question.ID {
			continue
		}
		if reply := replies[prior.ID]; reply != nil {
			messages = append(messages, resumeMessage(*prior), resumeMessage(*reply))
		}
	}
	return append(messages, resumeMessage(question), resumeMessage(answer)), nil
}

// 恢复的记忆不能共享持久化消息的附件切片。
func resumeMessage(message model.RunMessage) llmcore.Message {
	return llmcore.Message{
		Role:        message.Role,
		ContentText: message.Content,
		Attachments: append([]string(nil), message.Attachments...),
	}
}
