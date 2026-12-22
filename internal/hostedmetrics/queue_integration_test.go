// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package hostedmetrics

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
)

func TestQueueOutage(t *testing.T) {
	ctx := t.Context()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	defer pool.Close()
	count := func(query string, want int) {
		t.Helper()
		var n int
		require.NoError(t, pool.QueryRow(ctx, query).Scan(&n))
		require.Equal(t, want, n)
	}
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO ohs_core.tenants(name) VALUES ('synthetic') RETURNING id").Scan(&id))
	at := time.Date(2026, 12, 21, 1, 0, 0, 0, time.FixedZone("east", 7200))
	q := New(pool, false)
	q.ObserveRead(id, at, 200, true, true, false)
	q.Close()
	count("SELECT count(*) FROM ohs_core.hosted_read_events", 0)
	count("SELECT count(*) FROM ohs_core.hosted_counters", 0)
	count("SELECT count(*) FROM ohs_core.hosted_gaps", 0)
	q = New(pool, true)
	q.ObserveRead(id, at, 200, true, true, true)
	q.ObserveRead(id, at.Add(-time.Hour), 200, true, true, false)
	q.ObserveRead(id, at, 200, true, true, true)
	q.ObserveRead(id, at, 200, false, true, true)
	q.ObserveRead(uuid.Nil, at, 401, false, false, false)
	q.ObserveRead(id, at, 500, false, true, false)
	q.ObserveRead(id, at.Add(time.Hour), 200, true, true, false)
	q.Close()
	count("SELECT count(*) FROM ohs_core.hosted_read_events", 2)
	count("SELECT count(*) FROM ohs_core.hosted_read_events WHERE occurred_at='2026-12-20 22:00Z' AND day='2026-12-20'", 1)
	count("SELECT value FROM ohs_core.hosted_counters WHERE day='2026-12-20' AND dimension='2xx'", 4)
	count("SELECT value FROM ohs_core.hosted_counters WHERE dimension='4xx'", 1)
	count("SELECT value FROM ohs_core.hosted_counters WHERE dimension='5xx'", 1)
	count("SELECT value FROM ohs_core.hosted_counters WHERE day='2026-12-20' AND dimension='empty'", 1)
	count("SELECT value FROM ohs_core.hosted_counters WHERE dimension='nonempty'", 2)
	count("SELECT count(*) FROM ohs_core.hosted_gaps WHERE reason='loss'", 0)
	var first uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT event_id FROM ohs_core.hosted_read_events WHERE day='2026-12-20'").Scan(&first))
	require.Equal(t, uuid.Version(4), first.Version())
	q = New(pool, true)
	q.ObserveRead(id, at.Add(-2*time.Hour), 200, true, true, false)
	q.Close()
	var same bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT event_id=$1 FROM ohs_core.hosted_read_events WHERE occurred_at='2026-12-20 21:00Z'", first).Scan(&same))
	require.True(t, same)
	// Hold the writer before its first dequeue, overflowing a healthy outbox.
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "LOCK TABLE ohs_core.hosted_gaps IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	q = New(pool, true)
	for range cap(q.pending) + 1 {
		q.ObserveRead(uuid.Nil, at, 401, false, false, false)
	}
	require.NoError(t, tx.Commit(ctx))
	q.Close()
	count("SELECT count(*) FROM ohs_core.hosted_gaps WHERE reason='loss'", 1)
	_, err = pool.Exec(ctx, "ALTER TABLE ohs_core.hosted_counters RENAME TO offline")
	require.NoError(t, err)
	q = New(pool, true)
	q.ObserveRead(id, at.Add(48*time.Hour), 200, true, true, true)
	q.Close()
	count("SELECT count(*) FROM ohs_core.hosted_gaps WHERE reason='restart'", 4)
	count("SELECT count(*) FROM ohs_core.hosted_gaps WHERE reason='loss'", 2)
	count("SELECT count(*) FROM ohs_core.hosted_read_events", 2)
}
