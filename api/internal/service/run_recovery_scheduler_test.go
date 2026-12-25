package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Huang131/go-manus/api/internal/repository"
)

type recoverySchedulerStub struct {
	calls  atomic.Int32
	called chan struct{}
}

func (s *recoverySchedulerStub) RecoverExpiredExecutions(context.Context) (repository.RunRecoveryStats, error) {
	s.calls.Add(1)
	select {
	case s.called <- struct{}{}:
	default:
	}
	return repository.RunRecoveryStats{}, nil
}

func TestRunRecoverySchedulerRunsPeriodicallyAndStops(t *testing.T) {
	recoverer := &recoverySchedulerStub{called: make(chan struct{}, 1)}
	scheduler := NewRunRecoveryScheduler(recoverer, 5*time.Millisecond)
	scheduler.Start()
	for range 2 {
		select {
		case <-recoverer.called:
		case <-time.After(time.Second):
			t.Fatal("recovery scheduler did not run periodically")
		}
	}
	scheduler.Stop()
	if got := recoverer.calls.Load(); got < 2 {
		t.Fatalf("recovery scheduler calls = %d, want at least 2", got)
	}
}
