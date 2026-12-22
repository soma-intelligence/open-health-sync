// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package db

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Migration 0061 adds the four tables of the hosted read counts and nothing
// else. Deleting a tenant takes its events and leaves the counters, and down
// then up again works on tables that hold rows.
func TestHostedMetricsMigration(t *testing.T) {
	ctx := context.Background()
	url := TestDB(t)
	m, err := newMigrator(url)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	pool, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	tables := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT table_name::text FROM information_schema.tables
			WHERE table_schema = 'ohs_core' AND table_name LIKE 'hosted%' ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	want := []string{"hosted_counters", "hosted_gaps", "hosted_read_events", "hosted_runs"}
	if got := tables(); !slices.Equal(got, want) {
		t.Fatalf("tables %v, want %v", got, want)
	}
	var keyColumn bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'ohs_core' AND table_name = 'api_keys' AND column_name = 'hosted_external')`).Scan(&keyColumn); err != nil || keyColumn {
		t.Fatalf("api_keys.hosted_external present = %v, %v", keyColumn, err)
	}

	if _, err := pool.Exec(ctx, `WITH t AS (INSERT INTO ohs_core.tenants (name) VALUES ('synthetic') RETURNING id),
		e AS (INSERT INTO ohs_core.hosted_read_events (tenant_id, day, occurred_at) SELECT id, '2026-12-20', '2026-12-20 23:59Z' FROM t)
		INSERT INTO ohs_core.hosted_counters (day, tenant_id, metric, operation, dimension, value)
		SELECT '2026-12-20', id, 'api_requests', 'samples_read', '2xx', 3 FROM t`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `WITH r AS (INSERT INTO ohs_core.hosted_runs (run_id, started_at, flushed_through)
			VALUES (gen_random_uuid(), '2026-12-20 10:00Z', '2026-12-20 10:00Z') RETURNING run_id)
		INSERT INTO ohs_core.hosted_gaps (run_id, gap_from, gap_through, reason, dropped)
		SELECT run_id, '2026-12-20 10:00Z', '2026-12-20 10:00Z', 'dropped', 1 FROM r`); err != nil {
		t.Fatal(err)
	}
	for what, sql := range map[string]string{
		"a gap that ends before it starts": `INSERT INTO ohs_core.hosted_gaps (run_id, gap_from, gap_through, reason)
			VALUES (gen_random_uuid(), '2026-12-20 10:01Z', '2026-12-20 10:00Z', 'abandoned')`,
		"an event of another day": `INSERT INTO ohs_core.hosted_read_events (tenant_id, day, occurred_at)
			SELECT id, '2026-12-21', '2026-12-20 23:59Z' FROM ohs_core.tenants`,
		"an unknown dimension": `INSERT INTO ohs_core.hosted_counters (day, tenant_id, metric, operation, dimension, value)
			VALUES ('2026-12-20', gen_random_uuid(), 'api_requests', 'samples_read', 'empty', 1)`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s must be refused", what)
		}
	}

	if _, err := pool.Exec(ctx, `DELETE FROM ohs_core.tenants`); err != nil {
		t.Fatal(err)
	}
	var events, reads int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ohs_core.hosted_read_events),
		(SELECT sum(value) FROM ohs_core.hosted_counters)`).Scan(&events, &reads); err != nil {
		t.Fatal(err)
	}
	if events != 0 || reads != 3 {
		t.Fatalf("after the tenant went: %d events and %d counted, want 0 and 3", events, reads)
	}

	if err := m.Migrate(60); err != nil {
		t.Fatalf("down to 60: %v", err)
	}
	if got := tables(); len(got) != 0 {
		t.Fatalf("after down: %v", got)
	}
	if err := m.Migrate(61); err != nil {
		t.Fatalf("up to 61: %v", err)
	}
	if got := tables(); !slices.Equal(got, want) {
		t.Fatalf("after up again: %v, want %v", got, want)
	}
}
