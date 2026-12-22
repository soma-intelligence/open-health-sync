// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package queue

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Defer puts a claimed job back for later and burns no attempt, however
// often it happens, and keeps the cause for an operator to read. A lost
// claim is refused like any other settle.
func TestETLDefer(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	var outcomes []string
	q := NewETL(pool)
	q.Hooks.Settled = func(_ ETLJob, outcome string) { outcomes = append(outcomes, outcome) }
	enqueueETL(t, pool, etlJob(1, TierStandard))

	for range MaxAttempts + 2 {
		j := claimOne(t, q)
		require.Zero(t, j.Attempts)
		require.NoError(t, q.Defer(ctx, j, time.Minute, errors.New("store down")))
		var status, cause string
		var attempts int
		var wait time.Duration
		require.NoError(t, pool.QueryRow(ctx, `SELECT status, attempts, last_error, not_before - now() FROM ohs_sync.etl_jobs`).
			Scan(&status, &attempts, &cause, &wait))
		require.Equal(t, "pending", status)
		require.Zero(t, attempts)
		require.Equal(t, "store down", cause)
		require.InDelta(t, time.Minute, wait, float64(10*time.Second))
		require.Equal(t, "deferred", outcomes[len(outcomes)-1])
		mustExec(t, pool, `UPDATE ohs_sync.etl_jobs SET not_before = now()`)
	}

	j := claimOne(t, q)
	mustExec(t, pool, `UPDATE ohs_sync.etl_jobs SET claimed_at = claimed_at + interval '1 second'`)
	require.ErrorIs(t, q.Defer(ctx, j, time.Minute, errors.New("store down")), ErrNotRunning)
	require.Equal(t, "claim_lost", outcomes[len(outcomes)-1])
}
