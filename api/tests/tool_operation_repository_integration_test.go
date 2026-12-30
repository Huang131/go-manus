//go:build integration

package integration

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Huang131/go-manus/api/internal/repository"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestToolOperationRepositoryRegistersOnceUnderLease(t *testing.T) {
	ctx := context.Background()
	runs := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })
	run := newRunForTest(sessionID, "tool-operation-"+uuid.NewString())
	_, inserted, err := runs.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)
	claimed, ok, err := runs.(repository.ExecutionLeaseRepository).ClaimExecution(ctx, run.ExecutionTarget(), "worker-a", 30*time.Second)
	require.NoError(t, err)
	require.True(t, ok)

	store := repository.NewToolOperationRepository(testDB)
	first, err := store.BeginToolOperation(ctx, run.ID, claimed.ExecutionOwner, claimed.ExecutionFence, "call-1", "shell", "sha256:abc")
	require.NoError(t, err)
	require.True(t, first)
	second, err := store.BeginToolOperation(ctx, run.ID, claimed.ExecutionOwner, claimed.ExecutionFence, "call-1", "shell", "sha256:abc")
	require.NoError(t, err)
	require.False(t, second)

	var functionName, fingerprint, outcome string
	require.NoError(t, testDB.Pool.QueryRow(ctx, `
		SELECT function_name, arguments_fingerprint, outcome
		FROM tool_operations WHERE run_id = $1 AND call_id = $2
	`, run.ID, "call-1").Scan(&functionName, &fingerprint, &outcome))
	require.Equal(t, "shell", functionName)
	require.Equal(t, "sha256:abc", fingerprint)
	require.Equal(t, "outcome_unknown", outcome)

	require.NoError(t, store.FinishToolOperation(ctx, run.ID, "call-1", "succeeded"))
	var finished string
	require.NoError(t, testDB.Pool.QueryRow(ctx, `SELECT outcome FROM tool_operations WHERE run_id = $1 AND call_id = $2`, run.ID, "call-1").Scan(&finished))
	require.Equal(t, "succeeded", finished)
	require.Error(t, store.FinishToolOperation(ctx, run.ID, "call-1", "failed"), "a completed operation must not be overwritten")
}

func TestToolOperationRepositoryRejectsLostLeaseAndNeverStoresRawArguments(t *testing.T) {
	ctx := context.Background()
	runs := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })
	run := newRunForTest(sessionID, "tool-operation-lease-"+uuid.NewString())
	_, inserted, err := runs.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)
	claimed, ok, err := runs.(repository.ExecutionLeaseRepository).ClaimExecution(ctx, run.ExecutionTarget(), "worker-a", 30*time.Second)
	require.NoError(t, err)
	require.True(t, ok)

	store := repository.NewToolOperationRepository(testDB)
	_, err = store.BeginToolOperation(ctx, run.ID, "worker-b", claimed.ExecutionFence, "call-lost", "shell", `{"command":"cat secret"}`)
	require.ErrorIs(t, err, repository.ErrExecutionLeaseLost)

	var count int
	require.NoError(t, testDB.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM tool_operations WHERE run_id = $1`, run.ID).Scan(&count))
	require.Zero(t, count)
}

func TestToolOperationRepositoryDuplicateWinsAfterLeaseExpires(t *testing.T) {
	ctx := context.Background()
	runs := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })
	run := newRunForTest(sessionID, "tool-operation-expired-"+uuid.NewString())
	_, inserted, err := runs.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)
	claimed, ok, err := runs.(repository.ExecutionLeaseRepository).ClaimExecution(ctx, run.ExecutionTarget(), "worker-a", 30*time.Second)
	require.NoError(t, err)
	require.True(t, ok)
	store := repository.NewToolOperationRepository(testDB)
	created, err := store.BeginToolOperation(ctx, run.ID, claimed.ExecutionOwner, claimed.ExecutionFence, "call-expired", "shell", "sha256:abc")
	require.NoError(t, err)
	require.True(t, created)
	_, err = testDB.Pool.Exec(ctx, `UPDATE runs SET execution_lease_until = NOW() - INTERVAL '1 second' WHERE id = $1`, run.ID)
	require.NoError(t, err)
	duplicate, err := store.BeginToolOperation(ctx, run.ID, "another-worker", claimed.ExecutionFence+1, "call-expired", "", "")
	require.NoError(t, err)
	require.False(t, duplicate)
}

func TestToolOperationRepositoryConcurrentBeginOnlyOneWins(t *testing.T) {
	ctx := context.Background()
	runs := testRunRepository(t)
	sessionID := createSessionForTest(t)
	t.Cleanup(func() { CleanupSession(t, sessionID) })
	run := newRunForTest(sessionID, "tool-operation-concurrent-"+uuid.NewString())
	_, inserted, err := runs.CreateWithInitialMessage(ctx, run, initialRunMessage(run))
	require.NoError(t, err)
	require.True(t, inserted)
	claimed, ok, err := runs.(repository.ExecutionLeaseRepository).ClaimExecution(ctx, run.ExecutionTarget(), "worker-a", 30*time.Second)
	require.NoError(t, err)
	require.True(t, ok)
	store := repository.NewToolOperationRepository(testDB)

	start := make(chan struct{})
	results := make(chan bool, 2)
	errors := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			created, beginErr := store.BeginToolOperation(ctx, run.ID, claimed.ExecutionOwner, claimed.ExecutionFence, "call-concurrent", "shell", "sha256:abc")
			results <- created
			errors <- beginErr
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	close(errors)
	createdCount := 0
	for created := range results {
		if created {
			createdCount++
		}
	}
	for beginErr := range errors {
		require.NoError(t, beginErr)
	}
	require.Equal(t, 1, createdCount)
}

func TestToolOperationRepositoryFinishRequiresUnknownOutcome(t *testing.T) {
	store := repository.NewToolOperationRepository(testDB)
	err := store.FinishToolOperation(context.Background(), uuid.NewString(), "missing", "succeeded")
	require.Error(t, err)
	require.False(t, errors.Is(err, repository.ErrExecutionLeaseLost))
}
