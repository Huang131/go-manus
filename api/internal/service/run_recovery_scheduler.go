package service

import (
	"context"
	"sync"
	"time"

	"github.com/Huang131/go-manus/api/internal/repository"
	"github.com/Huang131/go-manus/api/pkg/logger"
)

const (
	defaultRunRecoveryInterval = 10 * time.Second
	runRecoveryTimeout         = 10 * time.Second
)

type staleRunRecoverer interface {
	RecoverExpiredExecutions(ctx context.Context) (repository.RunRecoveryStats, error)
}

// RunRecoveryScheduler periodically marks runs interrupted after their execution lease expires.
// Recovery does not restart work because the persisted snapshot may not describe an external action's outcome.
type RunRecoveryScheduler struct {
	recoverer staleRunRecoverer
	interval  time.Duration
	ctx       context.Context
	cancel    context.CancelFunc
	startOnce sync.Once
	stopOnce  sync.Once
	wg        sync.WaitGroup
}

func NewRunRecoveryScheduler(recoverer staleRunRecoverer, interval time.Duration) *RunRecoveryScheduler {
	if interval <= 0 {
		interval = defaultRunRecoveryInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &RunRecoveryScheduler{recoverer: recoverer, interval: interval, ctx: ctx, cancel: cancel}
}

func (s *RunRecoveryScheduler) Start() {
	if s == nil || s.recoverer == nil {
		return
	}
	s.startOnce.Do(func() {
		s.wg.Add(1)
		go s.run()
	})
}

func (s *RunRecoveryScheduler) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(s.cancel)
	s.wg.Wait()
}

func (s *RunRecoveryScheduler) run() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(s.ctx, runRecoveryTimeout)
			stats, err := s.recoverer.RecoverExpiredExecutions(ctx)
			cancel()
			if err != nil {
				logger.Warn("Run 过期租约恢复扫描失败", logger.Err(err))
				continue
			}
			if stats.Interrupted != 0 || stats.Cancelled != 0 {
				logger.Warn("Run 过期租约已收敛",
					logger.Int("interrupted", stats.Interrupted),
					logger.Int("cancelled", stats.Cancelled),
					logger.Int("invalid_waiting_input", stats.InvalidWaitingInput))
			}
		}
	}
}
