package mq

import (
	"context"
	"fmt"
	"time"

	"github.com/bytedance/sonic"
	"github.com/redis/go-redis/v9"

	"github.com/Huang131/go-manus/api/pkg/logger"
)

// 消息队列相关常量
const (
	// DefaultBlockTimeout 是 Redis 阻塞读取的默认超时，供上层（如任务流读取）引用。
	DefaultBlockTimeout = 3 * time.Second
	maxBlockTimeout     = 5 * time.Second
	// 保留足够的增量事件，避免短时断线时 token 前缀被过早裁剪。
	streamMaxLen             = 10000
	streamRetention          = 24 * time.Hour
	completedStreamRetention = 30 * time.Minute
)

// CompletedStreamRetention 返回任务完成后 SSE 续读所需的保留窗口。
func CompletedStreamRetention() time.Duration {
	return completedStreamRetention
}

// resolveBlockTimeout 解析单次阻塞超时：默认 DefaultBlockTimeout，
// 调用方显式传入正数时优先，且最大不超过 maxBlockTimeout。
func resolveBlockTimeout(timeout ...time.Duration) time.Duration {
	blockTimeout := DefaultBlockTimeout
	if len(timeout) > 0 && timeout[0] > 0 {
		blockTimeout = timeout[0]
	}
	if blockTimeout > maxBlockTimeout {
		blockTimeout = maxBlockTimeout
	}
	return blockTimeout
}

// decodeStreamData 把 Redis Stream 消息里的 data 字段（JSON 字符串）反序列化为 interface{}。
// 反序列化失败时降级为原始字符串，保证后续处理不中断。
func decodeStreamData(raw interface{}) (interface{}, error) {
	dataStr, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("invalid message format")
	}
	var data interface{}
	if err := sonic.Unmarshal([]byte(dataStr), &data); err != nil {
		data = dataStr
	}
	return data, nil
}

// RedisStreamMessageQueue 基于 Redis Stream 的消息队列
type RedisStreamMessageQueue struct {
	client *redis.Client
}

// NewRedisStreamMessageQueue 创建 Redis Stream 消息队列
func NewRedisStreamMessageQueue(client *redis.Client) *RedisStreamMessageQueue {
	return &RedisStreamMessageQueue{client: client}
}

// Put 往消息队列中添加一条消息
func (q *RedisStreamMessageQueue) Put(ctx context.Context, streamName string, message interface{}) (string, error) {
	// 序列化消息
	data, err := sonic.Marshal(message)
	if err != nil {
		return "", fmt.Errorf("failed to marshal message: %w", err)
	}

	result, err := q.client.XAdd(ctx, &redis.XAddArgs{
		Stream: streamName,
		MaxLen: streamMaxLen,
		Approx: true,
		Values: map[string]interface{}{
			"data": string(data),
		},
	}).Result()

	if err != nil {
		logger.Error("添加消息到队列失败",
			logger.String("stream", streamName),
			logger.Err(err))
		return "", fmt.Errorf("failed to add message: %w", err)
	}
	// 每次写入刷新运行期 TTL，保证超长任务不会在执行过程中丢失事件流。
	if err := q.client.Expire(ctx, streamName, streamRetention).Err(); err != nil {
		logger.WarnContext(ctx, "设置消息流过期时间失败",
			logger.String("stream", streamName),
			logger.Err(err))
	}

	logger.Debug("添加消息到队列成功",
		logger.String("stream", streamName),
		logger.String("message_id", result))

	return result, nil
}

// SetRetention 设置消息流保留时间，由任务生命周期在完成或取消时调用。
func (q *RedisStreamMessageQueue) SetRetention(ctx context.Context, streamName string, retention time.Duration) error {
	if retention <= 0 {
		return fmt.Errorf("stream retention must be positive")
	}
	if err := q.client.Expire(ctx, streamName, retention).Err(); err != nil {
		logger.WarnContext(ctx, "设置消息流保留时间失败",
			logger.String("stream", streamName),
			logger.Err(err))
		return fmt.Errorf("set stream retention: %w", err)
	}
	return nil
}

// GetBlocking 阻塞获取消息，支持 context 取消和超时
// timeout: 单次阻塞超时，建议 3-5 秒，最大不超过 5 秒
func (q *RedisStreamMessageQueue) GetBlocking(ctx context.Context, streamName string, startID string, timeout ...time.Duration) (string, interface{}, error) {
	blockTimeout := resolveBlockTimeout(timeout...)

	// startID 为空时从最新消息开始
	if startID == "" {
		startID = "$"
	}

	for {
		// 使用短超时 BLOCK，定期检查 context
		result, err := q.client.XRead(ctx, &redis.XReadArgs{
			Streams: []string{streamName, startID},
			Count:   1,
			Block:   blockTimeout,
		}).Result()

		// 关键：先检查 context 是否已取消
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		default:
		}

		// redis.Nil 表示超时（BLOCK 时间到但无新消息）
		if err == redis.Nil {
			// 超时但 context 仍有效，继续等待
			continue
		}

		if err != nil {
			// 其他错误（如连接断开、context 取消等）
			return "", nil, fmt.Errorf("XRead failed: %w", err)
		}

		// 处理消息
		if len(result) > 0 && len(result[0].Messages) > 0 {
			msg := result[0].Messages[0]
			data, err := decodeStreamData(msg.Values["data"])
			if err != nil {
				return "", nil, err
			}
			return msg.ID, data, nil
		}
	}
}

// GetBlockingBatch 阻塞读取一批消息，返回严格位于 startID 之后的事件。
// COUNT 限制单次响应大小，避免 token 增量积压时产生过大的 SSE 批次。
func (q *RedisStreamMessageQueue) GetBlockingBatch(ctx context.Context, streamName string, startID string, count int, timeout ...time.Duration) ([]StreamMessage, error) {
	return q.readBatch(ctx, streamName, startID, count, resolveBlockTimeout(timeout...))
}

// ReadAvailableBatch 仅读取已到达的事件，用于终态回放。
func (q *RedisStreamMessageQueue) ReadAvailableBatch(ctx context.Context, streamName string, startID string, count int) ([]StreamMessage, error) {
	return q.readBatch(ctx, streamName, startID, count, -1)
}

func (q *RedisStreamMessageQueue) readBatch(ctx context.Context, streamName string, startID string, count int, block time.Duration) ([]StreamMessage, error) {
	if startID == "" {
		startID = "$"
	}
	if count <= 0 {
		count = 1
	}
	result, err := q.client.XRead(ctx, &redis.XReadArgs{
		Streams: []string{streamName, startID},
		Count:   int64(count),
		Block:   block,
	}).Result()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("XRead batch failed: %w", err)
	}
	messages := make([]StreamMessage, 0, count)
	for _, stream := range result {
		for _, msg := range stream.Messages {
			data, err := decodeStreamData(msg.Values["data"])
			if err != nil {
				return nil, err
			}
			messages = append(messages, StreamMessage{ID: msg.ID, Data: data})
		}
	}
	return messages, nil
}

// Clear 清空消息队列
func (q *RedisStreamMessageQueue) Clear(ctx context.Context, streamName string) error {
	// 使用 DEL 命令删除整个流
	if err := q.client.Del(ctx, streamName).Err(); err != nil {
		logger.Error("清空队列失败",
			logger.String("stream", streamName),
			logger.Err(err))
		return fmt.Errorf("failed to clear stream: %w", err)
	}
	return nil
}

// IsEmpty 判断消息队列是否为空
func (q *RedisStreamMessageQueue) IsEmpty(ctx context.Context, streamName string) (bool, error) {
	size, err := q.Size(ctx, streamName)
	if err != nil {
		return false, err
	}
	return size == 0, nil
}

// Size 获取消息队列长度
func (q *RedisStreamMessageQueue) Size(ctx context.Context, streamName string) (int64, error) {
	size, err := q.client.XLen(ctx, streamName).Result()
	if err != nil {
		logger.Error("获取队列长度失败",
			logger.String("stream", streamName),
			logger.Err(err))
		return 0, fmt.Errorf("failed to get stream length: %w", err)
	}
	return size, nil
}

// GetStreamBounds 返回 Stream 当前保留窗口的首尾游标。
// XRange 在 key 不存在时返回空结果，因此不存在与已过期的判断由上层结合 Last-Event-ID 完成。
func (q *RedisStreamMessageQueue) GetStreamBounds(ctx context.Context, streamName string) (StreamBounds, error) {
	if q == nil || q.client == nil {
		return StreamBounds{}, fmt.Errorf("message queue client is nil")
	}
	first, err := q.client.XRangeN(ctx, streamName, "-", "+", 1).Result()
	if err != nil {
		return StreamBounds{}, fmt.Errorf("get stream first message: %w", err)
	}
	if len(first) == 0 {
		return StreamBounds{}, nil
	}
	last, err := q.client.XRevRangeN(ctx, streamName, "+", "-", 1).Result()
	if err != nil {
		return StreamBounds{}, fmt.Errorf("get stream last message: %w", err)
	}
	if len(last) == 0 {
		return StreamBounds{}, nil
	}
	return StreamBounds{Exists: true, FirstID: first[0].ID, LastID: last[0].ID}, nil
}
