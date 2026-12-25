// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package restate_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/restate"
)

func TestRequest(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	defer pool.Close()
	var tenant, user uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ohs_core.tenants (name) VALUES ('t') RETURNING id`).Scan(&tenant))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ohs_core.end_users (tenant_id) VALUES ($1) RETURNING id`, tenant).Scan(&user))
	rows := func() (n int) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM ohs_sync.restates`).Scan(&n))
		return n
	}

	// The first request makes the row, under no rules yet.
	require.NoError(t, restate.Request(ctx, pool, tenant, user))
	var rules int
	var first, second time.Time
	const read = `SELECT rules, requested_at FROM ohs_sync.restates WHERE tenant_id = $1 AND user_id = $2`
	require.NoError(t, pool.QueryRow(ctx, read, tenant, user).Scan(&rules, &first))
	assert.Zero(t, rules)

	// A later one moves the time alone. It is the time of the request, not of the
	// transaction it is in: a pass that started in between did not see the change.
	_, err = pool.Exec(ctx, `UPDATE ohs_sync.restates SET rules = 3, step = 's', after = 'a'`)
	require.NoError(t, err)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	var began, between time.Time
	require.NoError(t, tx.QueryRow(ctx, `SELECT now()`).Scan(&began))
	require.NoError(t, pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&between))
	require.NoError(t, restate.Request(ctx, tx, tenant, user))
	require.NoError(t, tx.Commit(ctx))
	require.NoError(t, pool.QueryRow(ctx, read, tenant, user).Scan(&rules, &second))
	assert.Equal(t, 3, rules)
	assert.True(t, second.After(between), "after what happened since the transaction began")

	// Nobody else gets a row: not a user of another tenant, nor one being deleted.
	require.NoError(t, restate.Request(ctx, pool, uuid.New(), user))
	require.NoError(t, restate.Request(ctx, pool, tenant, uuid.New()))
	_, err = pool.Exec(ctx, `DELETE FROM ohs_sync.restates`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE ohs_core.end_users SET status = 'deleting' WHERE id = $1`, user)
	require.NoError(t, err)
	require.NoError(t, restate.Request(ctx, pool, tenant, user))
	assert.Zero(t, rows())
}

// A request that meets the deletion of the user waits for it and leaves no row.
func TestRequestDuringADeletion(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	defer pool.Close()
	var tenant, user uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ohs_core.tenants (name) VALUES ('t') RETURNING id`).Scan(&tenant))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ohs_core.end_users (tenant_id) VALUES ($1) RETURNING id`, tenant).Scan(&user))
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	_, err = tx.Exec(ctx, `DELETE FROM ohs_core.end_users WHERE id = $1`, user)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- restate.Request(ctx, pool, tenant, user) }()
	select {
	case err := <-done:
		require.NoError(t, err)
		t.Error("the request did not wait for the deletion")
	case <-time.After(300 * time.Millisecond):
		require.NoError(t, tx.Commit(ctx))
		require.NoError(t, <-done)
	}
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM ohs_sync.restates`).Scan(&n))
	assert.Zero(t, n)
}
