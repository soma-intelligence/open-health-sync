// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package db

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Migration 0062 adds the tables of the hosted counts, the ohs_hosted schema
// over them, the mark of an import on the raw objects and nothing else: no
// role, and no privilege for PUBLIC. Deleting a
// tenant takes its events and leaves the counters, and down then up again
// works on tables that hold rows.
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

	objects := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT format('%s.%s', n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE c.relkind IN ('r', 'v') AND (n.nspname = 'ohs_hosted' OR n.nspname = 'ohs_core' AND c.relname LIKE 'hosted%')
			UNION ALL SELECT p.oid::regprocedure::text FROM pg_proc p WHERE p.pronamespace = to_regnamespace('ohs_hosted')
			UNION ALL SELECT nspname FROM pg_namespace WHERE nspname = 'ohs_hosted'
			UNION ALL SELECT format('raw_objects.%s', attname) FROM pg_attribute
				WHERE attrelid = 'ohs_sync.raw_objects'::regclass AND attname = 'imported' AND NOT attisdropped`)
		if err != nil {
			t.Fatal(err)
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(names)
		return names
	}
	want := []string{"ohs_core.hosted_counters", "ohs_core.hosted_events", "ohs_core.hosted_gaps",
		"ohs_core.hosted_live_sync_notes", "ohs_core.hosted_live_sync_search", "ohs_core.hosted_live_syncs", "ohs_core.hosted_runs", "ohs_hosted", "ohs_hosted.acknowledge(uuid[])",
		"ohs_hosted.counters", "ohs_hosted.events", "ohs_hosted.gaps", "ohs_hosted.state", "raw_objects.imported"}
	if got := objects(); !slices.Equal(got, want) {
		t.Fatalf("objects %v, want %v", got, want)
	}
	var public bool
	if err := pool.QueryRow(ctx, `SELECT has_schema_privilege('public', 'ohs_hosted', 'USAGE')
		OR has_function_privilege('public', 'ohs_hosted.acknowledge(uuid[])', 'EXECUTE')
		OR (SELECT bool_or(has_table_privilege('public', oid, 'SELECT')) FROM pg_class WHERE relnamespace = 'ohs_hosted'::regnamespace)`).Scan(&public); err != nil || public {
		t.Fatalf("PUBLIC has a privilege on ohs_hosted = %v, %v", public, err)
	}
	var keyColumn bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'ohs_core' AND table_name = 'api_keys' AND column_name = 'hosted_external')`).Scan(&keyColumn); err != nil || keyColumn {
		t.Fatalf("api_keys.hosted_external present = %v, %v", keyColumn, err)
	}

	if _, err := pool.Exec(ctx, `WITH t AS (INSERT INTO ohs_core.tenants (name) VALUES ('synthetic') RETURNING id),
		e AS (INSERT INTO ohs_core.hosted_events (tenant_id, kind, day, occurred_at)
			SELECT id, 'api_read_succeeded', '2026-12-20', '2026-12-20 23:59Z' FROM t)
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
		"a gap for an unknown reason": `INSERT INTO ohs_core.hosted_gaps (run_id, gap_from, gap_through, reason)
			VALUES (gen_random_uuid(), '2026-12-20 10:00Z', '2026-12-20 10:00Z', 'late')`,
		"an event of another day": `INSERT INTO ohs_core.hosted_events (tenant_id, kind, day, occurred_at)
			SELECT id, 'api_read_succeeded', '2026-12-21', '2026-12-20 23:59Z' FROM ohs_core.tenants`,
		"an event of an unknown kind": `INSERT INTO ohs_core.hosted_events (tenant_id, kind, day, occurred_at)
			SELECT id, 'synthetic', '2026-12-20', '2026-12-20 23:59Z' FROM ohs_core.tenants`,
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
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ohs_core.hosted_events),
		(SELECT sum(value) FROM ohs_core.hosted_counters)`).Scan(&events, &reads); err != nil {
		t.Fatal(err)
	}
	if events != 0 || reads != 3 {
		t.Fatalf("after the tenant went: %d events and %d counted, want 0 and 3", events, reads)
	}

	if err := m.Migrate(61); err != nil {
		t.Fatalf("down to 61: %v", err)
	}
	if got := objects(); len(got) != 0 {
		t.Fatalf("after down: %v", got)
	}
	if err := m.Migrate(62); err != nil {
		t.Fatalf("up to 62: %v", err)
	}
	if got := objects(); !slices.Equal(got, want) {
		t.Fatalf("after up again: %v, want %v", got, want)
	}
}
