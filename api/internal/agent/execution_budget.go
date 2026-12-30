package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/service"
	"github.com/Huang131/go-manus/api/internal/settings"
)

// ErrRunBudgetExceeded 表示一次 Run 的累计资源预算已用尽。
var ErrRunBudgetExceeded = service.ErrRunBudgetExceeded

var errRunDurationExceeded = fmt.Errorf("%w: execution duration exceeded", ErrRunBudgetExceeded)

const (
	defaultMaxRunLLMCalls  = 100
	defaultMaxRunToolCalls = 50
	defaultMaxRunTokens    = 500_000
	defaultMaxRunDuration  = 30 * time.Minute
)

type executionBudget struct {
	mu          sync.Mutex
	llmCalls    int
	toolCalls   int
	totalTokens int
	elapsed     time.Duration
	startedAt   time.Time
	limits      budgetLimits
}

type executionBudgetContextKey struct{}

func withExecutionBudget(ctx context.Context, budget *executionBudget) context.Context {
	if budget == nil {
		return ctx
	}
	return context.WithValue(ctx, executionBudgetContextKey{}, budget)
}

func executionBudgetFromContext(ctx context.Context) *executionBudget {
	if budget, ok := ctx.Value(executionBudgetContextKey{}).(*executionBudget); ok {
		return budget
	}
	return nil
}

type budgetLimits struct {
	llmCalls  int
	toolCalls int
	tokens    int
	duration  time.Duration
}

func newExecutionBudget(snapshot model.RunExecutionSnapshot, cfg settings.AgentSettings) *executionBudget {
	limits := budgetLimits{llmCalls: cfg.MaxRunLLMCalls, toolCalls: cfg.MaxRunToolCalls, tokens: cfg.MaxRunTokens}
	if limits.llmCalls <= 0 {
		limits.llmCalls = defaultMaxRunLLMCalls
	}
	if limits.toolCalls <= 0 {
		limits.toolCalls = defaultMaxRunToolCalls
	}
	if limits.tokens <= 0 {
		limits.tokens = defaultMaxRunTokens
	}
	limits.duration = time.Duration(cfg.MaxRunDurationSeconds) * time.Second
	if limits.duration <= 0 {
		limits.duration = defaultMaxRunDuration
	}
	started := time.Now()
	return &executionBudget{llmCalls: snapshot.Budget.LLMCalls, toolCalls: snapshot.Budget.ToolCalls, totalTokens: snapshot.Budget.TotalTokens, elapsed: time.Duration(snapshot.Budget.ElapsedMilliseconds) * time.Millisecond, startedAt: started, limits: limits}
}

// deadline 只扣除前几轮实际执行的时间，等待用户回复不占用预算。
func (b *executionBudget) deadline() time.Time {
	return b.startedAt.Add(b.limits.duration - b.elapsed)
}

func (b *executionBudget) checkContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(b.deadline()) {
		return errRunDurationExceeded
	}
	return nil
}

func (b *executionBudget) beforeLLM(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkContext(ctx); err != nil {
		return err
	}
	if b.llmCalls >= b.limits.llmCalls {
		return fmt.Errorf("%w: LLM calls exceeded (%d)", ErrRunBudgetExceeded, b.limits.llmCalls)
	}
	if b.totalTokens >= b.limits.tokens {
		return fmt.Errorf("%w: tokens exhausted (%d)", ErrRunBudgetExceeded, b.limits.tokens)
	}
	b.llmCalls++
	return nil
}

func (b *executionBudget) beforeTool(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkContext(ctx); err != nil {
		return err
	}
	if b.toolCalls >= b.limits.toolCalls {
		return fmt.Errorf("%w: tool calls exceeded (%d)", ErrRunBudgetExceeded, b.limits.toolCalls)
	}
	b.toolCalls++
	return nil
}

func (b *executionBudget) addTokens(tokens int) error {
	if tokens <= 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// 即使输出不能被采用，模型已经消耗的 Token 也要进入快照。
	b.totalTokens += tokens
	if b.totalTokens > b.limits.tokens {
		return fmt.Errorf("%w: tokens exceeded (%d)", ErrRunBudgetExceeded, b.limits.tokens)
	}
	return nil
}

func (b *executionBudget) snapshot() model.RunExecutionBudget {
	b.mu.Lock()
	defer b.mu.Unlock()
	elapsed := b.elapsed + time.Since(b.startedAt)
	started := b.startedAt.UTC()
	return model.RunExecutionBudget{LLMCalls: b.llmCalls, ToolCalls: b.toolCalls, TotalTokens: b.totalTokens, ElapsedMilliseconds: elapsed.Milliseconds(), StartedAt: &started}
}
