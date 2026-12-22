// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package vault

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// onDisk reports whether the files of relation (its main fork, after a
// checkpoint) hold needle. The test database user is a superuser.
func (e *storeEnv) onDisk(relation string, needle []byte) bool {
	e.t.Helper()
	ctx := context.Background()
	_, err := e.pool.Exec(ctx, `CHECKPOINT`)
	require.NoError(e.t, err)
	var data []byte
	require.NoError(e.t, e.pool.QueryRow(ctx, `SELECT coalesce(pg_read_binary_file(pg_relation_filepath($1::regclass)), ''::bytea)`,
		relation).Scan(&data))
	return bytes.Contains(data, needle)
}

// chunksOf lists the chunks of a hypertable of ohs_data and its compressed
// chunks.
func (e *storeEnv) chunksOf(table string) []string {
	e.t.Helper()
	ts, err := tableTargets(context.Background(), e.pool, "ohs_data."+table)
	require.NoError(e.t, err)
	var out []string
	for _, t := range ts {
		out = append(out, t.Relation)
	}
	return out
}

// uncompressedRows counts the rows of a chunk outside its compressed
// batches.
func (e *storeEnv) uncompressedRows(chunk string) int {
	return e.count(`SELECT count(*) FROM ONLY ` + chunk)
}

// After an update replaced a value, the old row version still sits in the
// table's files (and, on a compressed chunk, in the old compressed batch).
// Compact rewrites every relation, so the old value is gone from the live
// files, and it compresses a partly decompressed chunk again.
func TestCompactRemovesOldRowVersions(t *testing.T) {
	ctx := context.Background()
	e := newStoreEnv(t)
	u := e.user("u-1")
	old := []byte("canary-compact-sample-1")
	at := time.Date(2025, 1, 2, 3, 0, 0, 0, time.UTC)
	for i, rows := range []int{3, 1} {
		for j := range rows {
			_, err := e.pool.Exec(ctx, `INSERT INTO ohs_data.quantity_samples
				(tenant_id, user_id, provider, quantity_type, unit, start_date, content_hash, sealed)
				VALUES ($1, $2, 'oura', 'heart_rate', 'bpm', $3, $4, $5)`,
				e.tenant, u, at.AddDate(0, i, 0).Add(time.Duration(j)*time.Minute), "h-"+string(rune('a'+i))+string(rune('a'+j)), old)
			require.NoError(t, err)
		}
	}
	// The first month's chunk is compressed, then one of its rows updated:
	// the chunk becomes partly compressed and the old batch is dead.
	var first string
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT format('%I.%I', chunk_schema, chunk_name)
		FROM timescaledb_information.chunks WHERE hypertable_name = 'quantity_samples' ORDER BY range_start LIMIT 1`).Scan(&first))
	_, err := e.pool.Exec(ctx, `SELECT compress_chunk($1::regclass)`, first)
	require.NoError(t, err)
	require.Zero(t, e.uncompressedRows(first))
	_, err = e.pool.Exec(ctx, `UPDATE ohs_data.quantity_samples SET sealed = 'replaced'::bytea WHERE user_id = $1`, u)
	require.NoError(t, err)
	require.Positive(t, e.uncompressedRows(first), "the update moved rows out of their batches")

	// A plain table: an idempotency response replaced by one of the shape
	// of a sealed value.
	_, err = e.pool.Exec(ctx, `INSERT INTO ohs_core.idempotency_keys (tenant_id, key, request_hash, status_code, response_body)
		VALUES ($1, 'k', 'h', 201, 'canary-compact-idem-1'::bytea)`, e.tenant)
	require.NoError(t, err)
	_, err = e.pool.Exec(ctx, `UPDATE ohs_core.idempotency_keys SET response_body = decode('02' || repeat('00', 60), 'hex') WHERE tenant_id = $1`, e.tenant)
	require.NoError(t, err)

	hyper := e.chunksOf("quantity_samples")
	require.GreaterOrEqual(t, len(hyper), 2, "a chunk and its compressed chunk")
	foundBefore := false
	for _, rel := range hyper {
		foundBefore = foundBefore || e.onDisk(rel, old)
	}
	require.True(t, foundBefore, "the old version is on disk before compact")
	require.True(t, e.onDisk("ohs_core.idempotency_keys", []byte("canary-compact-idem-1")))

	// Still clear rows: refused unless forced; a dry run changes nothing.
	_, err = e.pool.Exec(ctx, `INSERT INTO ohs_data.time_tags (tenant_id, user_id, start_at, kind) VALUES ($1, $2, now(), 'illness')`, e.tenant, u)
	require.NoError(t, err)
	_, err = Compact(ctx, e.pool, CompactOptions{})
	require.ErrorIs(t, err, ErrNotSealed)
	_, err = e.pool.Exec(ctx, `DELETE FROM ohs_data.time_tags WHERE user_id = $1`, u)
	require.NoError(t, err)

	// The hours materialized before, so the refresh of the run adds no chunk
	// to the plan.
	_, err = e.pool.Exec(ctx, `CALL refresh_continuous_aggregate('ohs_data.quantity_hourly', NULL, NULL)`)
	require.NoError(t, err)

	dry, err := Compact(ctx, e.pool, CompactOptions{DryRun: true})
	require.NoError(t, err)
	var partial *CompactTarget
	for i, tgt := range dry.Targets {
		if tgt.Relation == first {
			partial = &dry.Targets[i]
		}
		require.Zero(t, tgt.After, "a dry run rewrites nothing")
	}
	require.NotNil(t, partial)
	require.True(t, partial.Recompress, "a compressed chunk is compressed again")
	require.Positive(t, dry.Before)

	var steps []string
	r, err := Compact(ctx, e.pool, CompactOptions{Progress: func(i, n int, tgt CompactTarget) {
		steps = append(steps, tgt.Relation)
	}})
	require.NoError(t, err)
	require.Len(t, steps, len(r.Targets), "progress after every relation")
	require.Len(t, r.Targets, len(dry.Targets))

	for _, rel := range e.chunksOf("quantity_samples") {
		require.False(t, e.onDisk(rel, old), "the old version is gone from %s", rel)
	}
	require.False(t, e.onDisk("ohs_core.idempotency_keys", []byte("canary-compact-idem-1")))
	require.Zero(t, e.uncompressedRows(first), "compressed again")
	var n int
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM ohs_data.quantity_samples WHERE user_id = $1 AND sealed = 'replaced'::bytea`, u).Scan(&n))
	require.Equal(t, 4, n, "every row is still there")

	// Limited to one table.
	only, err := CompactPlan(ctx, e.pool, []string{"ohs_core.idempotency_keys"})
	require.NoError(t, err)
	require.Len(t, only, 1)
	_, err = CompactPlan(ctx, e.pool, []string{"ohs_core.tenants"})
	require.Error(t, err)
}

// The hourly continuous aggregate keeps sums, minimums and maximums of the
// clear samples. Once the samples are sealed, compact refreshes it and rewrites
// its chunks, so the old statistics are gone from the live files as well.
func TestCompactRewritesTheHourlyAggregate(t *testing.T) {
	ctx := context.Background()
	e := newStoreEnv(t)
	u := e.user("u-1")
	const canary = 173.4567
	needle := binary.LittleEndian.AppendUint64(nil, math.Float64bits(canary))
	_, err := e.pool.Exec(ctx, `INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, unit, value, start_date, content_hash)
		VALUES ($1, $2, 'oura', 'heart_rate', 'bpm', $3, now() - interval '3 days', 'h')`, e.tenant, u, canary)
	require.NoError(t, err)
	_, err = e.pool.Exec(ctx, `CALL refresh_continuous_aggregate('ohs_data.quantity_hourly', NULL, NULL)`)
	require.NoError(t, err)
	stored := func() (n int) {
		rows, err := e.pool.Query(ctx, `SELECT c::text FROM show_chunks('ohs_data.quantity_hourly') c`)
		require.NoError(t, err)
		chunks, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		for _, c := range chunks {
			if e.onDisk(c, needle) {
				n++
			}
		}
		return n
	}
	require.Equal(t, 1, stored(), "the aggregate holds the value")
	_, err = e.pool.Exec(ctx, `UPDATE ohs_data.quantity_samples SET value = NULL, sealed = 'x'::bytea WHERE user_id = $1`, u)
	require.NoError(t, err)

	plan, err := CompactPlan(ctx, e.pool, []string{"quantity_hourly"})
	require.NoError(t, err)
	require.Len(t, plan, 1)
	r, err := Compact(ctx, e.pool, CompactOptions{})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(r.Targets, func(c CompactTarget) bool { return c.Table == hourlyAggregate }))
	require.Zero(t, stored(), "the old statistics are gone")
}

// A transaction that started before the values were replaced may still read
// the old row versions, so a rewrite keeps them. Compact waits for it, and
// says so instead of reporting a rewrite that removed nothing.
func TestCompactWaitsForOlderTransactions(t *testing.T) {
	ctx := context.Background()
	e := newStoreEnv(t)
	_, err := e.pool.Exec(ctx, `INSERT INTO ohs_core.idempotency_keys (tenant_id, key, request_hash, status_code, response_body)
		VALUES ($1, 'k', 'h', 201, 'canary-compact-wait'::bytea)`, e.tenant)
	require.NoError(t, err)
	old, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = old.Rollback(ctx) }()
	_, err = old.Exec(ctx, `SELECT pg_current_xact_id()`)
	require.NoError(t, err)
	_, err = e.pool.Exec(ctx, `UPDATE ohs_core.idempotency_keys SET response_body = decode('02' || repeat('00', 60), 'hex') WHERE tenant_id = $1`, e.tenant)
	require.NoError(t, err)

	only := []string{"ohs_core.idempotency_keys"}
	r, err := Compact(ctx, e.pool, CompactOptions{Tables: only, LockTimeout: 200 * time.Millisecond})
	require.ErrorIs(t, err, ErrOlderTransaction)
	require.Empty(t, r.Targets)

	done := make(chan error, 1)
	go func() {
		_, err := Compact(ctx, e.pool, CompactOptions{Tables: only})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("compact did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, old.Rollback(ctx))
	require.NoError(t, <-done)
	require.False(t, e.onDisk("ohs_core.idempotency_keys", []byte("canary-compact-wait")))
}
