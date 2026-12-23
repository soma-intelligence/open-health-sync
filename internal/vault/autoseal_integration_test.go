// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package vault

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// tagRows is a RowSealer over the time tags alone, one row a batch, which
// fails for the users in broken. It stands for etl.Sealer, which this package
// cannot import.
type tagRows struct {
	noRows
	broken map[uuid.UUID]bool
	calls  *atomic.Int64
}

func (tagRows) Tables() []string { return []string{"time_tags"} }

func (s tagRows) SealClear(ctx context.Context, tx pgx.Tx, _ *UserVault, tenant, user uuid.UUID, _ string, _ Cursor, _ int) (SealCount, error) {
	if s.calls != nil {
		s.calls.Add(1)
	}
	if s.broken[user] {
		return SealCount{}, errors.New("a row that does not convert")
	}
	tag, err := tx.Exec(ctx, `UPDATE ohs_data.time_tags SET sealed = 'x'::bytea, kind = NULL WHERE id = (
		SELECT id FROM ohs_data.time_tags WHERE tenant_id = $1 AND user_id = $2 AND sealed IS NULL LIMIT 1)`, tenant, user)
	return SealCount{Rows: int(tag.RowsAffected())}, err
}

func (e *storeEnv) clearTags(user uuid.UUID, n int) {
	e.t.Helper()
	_, err := e.pool.Exec(context.Background(), `INSERT INTO ohs_data.time_tags (tenant_id, user_id, start_at, kind)
		SELECT $1, $2, now(), 'illness' FROM generate_series(1, $3)`, e.tenant, user, n)
	require.NoError(e.t, err)
}

func (e *storeEnv) clearTagsLeft() int {
	return e.count(`SELECT count(*) FROM ohs_data.time_tags WHERE sealed IS NULL`)
}

// newAutoSealer returns a sealer that waits for nothing.
func (e *storeEnv) newAutoSealer(v *Vault, rows RowSealer) *AutoSealer {
	return &AutoSealer{Vault: v, Pool: e.pool, Rows: rows, Delay: time.Millisecond, Retry: 5 * time.Millisecond, Recheck: 5 * time.Millisecond}
}

// What an instance stored before the vault is sealed without a command: Run
// converts it, sets the gauge to zero and returns, since nothing is stored
// clear after.
func TestAutoSealerSealsAndEnds(t *testing.T) {
	e := newStoreEnv(t)
	v := e.vault(newCountingProvider(t), Options{CanOpen: true})
	a, b, idle := e.user("a"), e.user("b"), e.user("idle")
	for _, u := range []uuid.UUID{a, b, idle} {
		require.NoError(t, e.ensure(v, u))
	}
	e.clearTags(a, 3)
	e.clearTags(b, 2)
	_, err := e.pool.Exec(context.Background(), `INSERT INTO ohs_core.idempotency_keys (tenant_id, key, request_hash, status_code, response_body)
		VALUES ($1, 'k', 'h', 201, '{"note":"knee"}'::bytea)`, e.tenant)
	require.NoError(t, err)

	calls := &atomic.Int64{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	require.NoError(t, e.newAutoSealer(v, tagRows{calls: calls}).Run(ctx))
	require.NoError(t, ctx.Err(), "Run ends by itself once nothing is left")
	require.Zero(t, e.clearTagsLeft())
	st, err := Status(ctx, e.pool)
	require.NoError(t, err)
	require.True(t, st.Sealed())
	require.EqualValues(t, 0, v.metrics.clearStatus().ClearRows())
	require.EqualValues(t, 3+1+2+1, calls.Load(), "a user with nothing stored clear is not visited")
}

// Two processes: one seals at a time, the other leaves the work to it.
func TestAutoSealerRunsInOneProcess(t *testing.T) {
	ctx := context.Background()
	e := newStoreEnv(t)
	v := e.vault(newCountingProvider(t), Options{CanOpen: true})
	u := e.user("a")
	require.NoError(t, e.ensure(v, u))
	e.clearTags(u, 1)
	conn, err := e.pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, autoSealLock)
	require.NoError(t, err)

	s := e.newAutoSealer(v, tagRows{})
	_, err = s.Pass(ctx)
	require.ErrorIs(t, err, ErrSealBusy)
	require.Equal(t, 1, e.clearTagsLeft())

	_, err = conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, autoSealLock)
	require.NoError(t, err)
	for range 2 {
		_, err = s.Pass(ctx)
		require.NoError(t, err, "a pass gives the lock back")
	}
	require.Zero(t, e.clearTagsLeft())
}

// A user whose rows do not convert keeps nobody else's clear.
func TestAutoSealerGoesOnPastAUser(t *testing.T) {
	ctx := context.Background()
	e := newStoreEnv(t)
	v := e.vault(newCountingProvider(t), Options{CanOpen: true})
	broken := map[uuid.UUID]bool{}
	for i, ref := range []string{"a", "b", "c", "d"} {
		u := e.user(ref)
		require.NoError(t, e.ensure(v, u))
		e.clearTags(u, 1)
		broken[u] = i%2 == 0
	}
	r, err := e.newAutoSealer(v, tagRows{broken: broken}).Pass(ctx)
	require.ErrorContains(t, err, "a row that does not convert")
	require.Equal(t, 2, r.TotalRows())
	require.Equal(t, 2, e.clearTagsLeft())
}

// An unreachable key provider ends the pass at the first user: it would
// refuse every other one the same way.
func TestAutoSealerStopsOnAProviderOutage(t *testing.T) {
	ctx := context.Background()
	e := newStoreEnv(t)
	p := newCountingProvider(t)
	v := e.vault(p, Options{CanOpen: true})
	for _, ref := range []string{"a", "b", "c"} {
		u := e.user(ref)
		require.NoError(t, e.ensure(v, u))
		e.clearTags(u, 1)
	}
	fresh := e.vault(p, Options{CanOpen: true})
	p.down.Store(true)
	before := p.calls()
	_, err := e.newAutoSealer(fresh, tagRows{}).Pass(ctx)
	require.ErrorIs(t, err, ErrProviderUnavailable)
	require.LessOrEqual(t, p.calls()-before, int64(1))

	// It comes back: Run goes on where it was.
	time.AfterFunc(50*time.Millisecond, func() { p.down.Store(false) })
	runCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	require.NoError(t, e.newAutoSealer(fresh, tagRows{}).Run(runCtx))
	require.Zero(t, e.clearTagsLeft())
}

// A stop during a pause between two batches ends Run at once, without an
// error: the process is shutting down.
func TestAutoSealerStopsWithTheProcess(t *testing.T) {
	e := newStoreEnv(t)
	v := e.vault(newCountingProvider(t), Options{CanOpen: true})
	u := e.user("a")
	require.NoError(t, e.ensure(v, u))
	e.clearTags(u, 50)
	ctx, cancel := context.WithCancel(context.Background())
	calls := &atomic.Int64{}
	s := e.newAutoSealer(v, tagRows{calls: calls})
	s.Share = 0.0001 // ten thousand times the batch: the longest pause
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	require.Eventually(t, func() bool { return calls.Load() > 0 }, 30*time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	require.Positive(t, e.clearTagsLeft())
}
