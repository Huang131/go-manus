package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/pkg/logger"
)

// ErrRunTracePersistence 标识关键回放事件无法持久化。
// 这类失败由发布方告警，不改变执行结果。
var ErrRunTracePersistence = errors.New("run trace persistence failed")

// RunTraceStore 是长期回放事件的最小持久化边界。
type RunTraceStore interface {
	Append(ctx context.Context, runID string, event *model.RunTraceEvent) error
}

// RunTraceEventPublisher 先写入可回放事件，再尽力向短期实时流发送原始事件。
type RunTraceEventPublisher struct {
	store RunTraceStore
	redis RunEventPublisher
}

// NewRunTraceEventPublisher 创建同时服务长期回放与 Redis 实时消费的发布器。
func NewRunTraceEventPublisher(store RunTraceStore, redis RunEventPublisher) *RunTraceEventPublisher {
	return &RunTraceEventPublisher{store: store, redis: redis}
}

// Publish 对白名单事件先持久化；Redis 是旁路，失败只记录告警。
func (p *RunTraceEventPublisher) Publish(ctx context.Context, runID string, event model.BaseEvent) error {
	if p == nil {
		return errors.New("run trace event publisher is nil")
	}
	if event == nil {
		return errors.New("run trace event is nil")
	}
	if model.IsPersistableRunTraceEvent(event.GetType()) {
		sequence, err := p.appendTrace(ctx, runID, event)
		if err != nil {
			return err
		}
		if sequence > 0 && p.redis != nil {
			// 保留原始实时内容，历史和 SSE 共用业务序号，Redis ID 只用作游标。
			var payload map[string]json.RawMessage
			if err := json.Unmarshal([]byte(event.ToJSON()), &payload); err != nil || payload == nil {
				return errors.New("invalid trace event object")
			}
			payload["run_id"], _ = json.Marshal(runID)
			payload["trace_sequence"], _ = json.Marshal(sequence)
			data, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			event = sequencedEvent{BaseEvent: event, data: string(data)}
		}
	}
	if p.redis == nil {
		return nil
	}
	if err := p.redis.Publish(ctx, runID, event); err != nil {
		logger.WarnContext(ctx, "发布 Run Redis 实时事件失败", logger.String("run_id", runID), logger.Err(err))
	}
	return nil
}

// MarkCompleted 保持复合发布器的 Redis 流保留期语义。
func (p *RunTraceEventPublisher) MarkCompleted(ctx context.Context, runID string) error {
	if p == nil || p.redis == nil {
		return nil
	}
	marker, ok := p.redis.(completedRunEventMarker)
	if !ok {
		return nil
	}
	return marker.MarkCompleted(ctx, runID)
}

type sequencedEvent struct {
	model.BaseEvent
	data string
}

func (e sequencedEvent) ToJSON() string { return e.data }

func (p *RunTraceEventPublisher) appendTrace(ctx context.Context, runID string, event model.BaseEvent) (int64, error) {
	if p.store == nil {
		return 0, fmt.Errorf("%w: trace store is nil", ErrRunTracePersistence)
	}
	payload, err := model.SafeRunTracePayload(event)
	if err != nil {
		return 0, fmt.Errorf("%w: build run trace payload: %v", ErrRunTracePersistence, err)
	}
	trace := &model.RunTraceEvent{
		RunID:     runID,
		Type:      event.GetType(),
		Data:      payload,
		CreatedAt: time.Now().UTC(),
	}
	if err := p.store.Append(ctx, runID, trace); err != nil {
		return 0, fmt.Errorf("%w: append run trace event: %w", ErrRunTracePersistence, err)
	}
	return trace.Sequence, nil
}
