// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/queue"
)

// Options.Stored may fail in any way: the records of the object are stored,
// the job succeeds, and what the hook wrote is undone.
func TestProcess_StoredHookNeverCostsTheWrite(t *testing.T) {
	e := newEnv(t)
	e.register("apple_health", quantityMap)
	ctx := context.Background()
	e.exec(`CREATE TABLE ohs_core.stored_hook_test (note text); INSERT INTO ohs_core.stored_hook_test VALUES ('held')`)
	t.Cleanup(func() { e.exec(`DROP TABLE ohs_core.stored_hook_test`) })
	held, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = held.Rollback(ctx) }()
	_, err = held.Exec(ctx, `SELECT FROM ohs_core.stored_hook_test FOR UPDATE`)
	require.NoError(t, err)

	sql := func(q string) func(context.Context, pgx.Tx, queue.ETLJob) error {
		return func(ctx context.Context, tx pgx.Tx, _ queue.ETLJob) error {
			if _, err := tx.Exec(ctx, `INSERT INTO ohs_core.stored_hook_test VALUES ('note')`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, q)
			return err
		}
	}
	at := recent()
	notes := 0
	for i, tc := range []struct {
		name string
		hook func(context.Context, pgx.Tx, queue.ETLJob) error
		kept bool
	}{
		{"succeeds", sql(`SELECT 1`), true},
		{"returns an error", func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
			return errors.Join(sql(`SELECT 1`)(ctx, tx, job), errors.New("synthetic failure"))
		}, false},
		{"runs a statement that fails", sql(`SELECT FROM ohs_core.no_such_table`), false},
		{"hides a statement that failed", func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
			_ = sql(`SELECT FROM ohs_core.no_such_table`)(ctx, tx, job)
			return nil
		}, false},
		{"waits for a lock", sql(`UPDATE ohs_core.stored_hook_test SET note = 'taken' WHERE note = 'held'`), false},
		{"takes too long", sql(`SELECT pg_sleep(60)`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := e.opts()
			var limits string
			opts.Stored = func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
				require.NoError(t, tx.QueryRow(ctx, `SELECT current_setting('lock_timeout') || ' ' || current_setting('statement_timeout')`).Scan(&limits))
				return tc.hook(ctx, tx, job)
			}
			job := e.upload(e.tenant, e.user, "apple_health", "heart_rate", q("heart_rate", 60, "bpm", at.Add(time.Duration(i)*time.Minute)))
			began := time.Now()
			counts, err := ProcessWith(ctx, e.pool, e.rs, job, opts)
			require.NoError(t, err)
			assert.Equal(t, 1, counts["quantity_samples"].Written)
			assert.Equal(t, i+1, e.count("quantity_samples"), "the records are stored")
			assert.Less(t, time.Since(began), 30*time.Second)
			assert.Equal(t, "100ms 2s", limits)
			if tc.kept {
				notes++
			}
			var got int
			require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM ohs_core.stored_hook_test WHERE note = 'note'`).Scan(&got))
			assert.Equal(t, notes, got)
		})
	}
}

func TestTellStoredLeavesTheLimitsOfTheSession(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, fail := range []error{nil, errors.New("synthetic failure")} {
		tx, err := e.pool.Begin(ctx)
		require.NoError(t, err)
		var before, after string
		const limits = `SELECT current_setting('lock_timeout') || ' ' || current_setting('statement_timeout')`
		require.NoError(t, tx.QueryRow(ctx, limits).Scan(&before))
		require.NoError(t, tellStored(ctx, tx, queue.ETLJob{}, func(context.Context, pgx.Tx, queue.ETLJob) error { return fail }))
		require.NoError(t, tx.QueryRow(ctx, limits).Scan(&after))
		assert.Equal(t, before, after)
		require.NoError(t, tx.Rollback(ctx))
	}
}

// A job that Options.StoredWanted turns down costs no savepoint and no call.
func TestProcess_StoredHookOnlyWhenWanted(t *testing.T) {
	e := newEnv(t)
	e.register("apple_health", quantityMap)
	at := recent()
	var called []bool
	for i, wanted := range []func(queue.ETLJob) bool{
		func(queue.ETLJob) bool { return false },
		func(job queue.ETLJob) bool { return job.TenantID == e.tenant },
		nil,
	} {
		opts, was := e.opts(), false
		opts.StoredWanted = wanted
		opts.Stored = func(context.Context, pgx.Tx, queue.ETLJob) error {
			was = true
			return nil
		}
		job := e.upload(e.tenant, e.user, "apple_health", "heart_rate", q("heart_rate", 60, "bpm", at.Add(time.Duration(i)*time.Minute)))
		counts, err := ProcessWith(context.Background(), e.pool, e.rs, job, opts)
		require.NoError(t, err)
		assert.Equal(t, 1, counts["quantity_samples"].Written)
		called = append(called, was)
	}
	assert.Equal(t, []bool{false, true, true}, called)
}
