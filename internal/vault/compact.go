// SPDX-License-Identifier: AGPL-3.0-only

package vault

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Compacting what Seal left behind (docs/self-hosting.md, "Remove the clear values
// from disk").
//
// Seal nulls the clear columns of a row in an UPDATE, which in Postgres
// writes a new version of the row and leaves the old one, values included,
// in the table's files until VACUUM reuses the space, which can take a long
// time and never shrinks the files. On a TimescaleDB hypertable a sealed row
// of a compressed chunk is decompressed first: the old compressed batch
// stays in the compressed chunk's files the same way. Compact rewrites every
// relation that held a clear value, so the old versions are gone from the
// live files:
//
//   - a partially compressed chunk is compressed again first, so its rows
//     are back in compressed batches and nothing is left in the
//     uncompressed part;
//   - every chunk, its compressed chunk, and every plain table is then
//     rewritten with VACUUM FULL, one relation at a time, which also writes
//     the columns a migration dropped as NULL;
//   - the continuous aggregate of the hours, which holds statistics of the
//     clear samples, is refreshed from the sealed ones, then rewritten.
//
// A rewrite keeps the versions a transaction that is still open may read, so
// Compact first waits for every transaction older than the run to end.
//
// VACUUM FULL holds an ACCESS EXCLUSIVE lock on the relation it rewrites
// (one chunk at a time on a hypertable) and needs the free disk space of a
// copy of it. Nothing here touches the WAL already written, a replica, or a
// backup: those keep what they hold until they are recycled or expire.

// compactPlain are the tables outside ohs_data that held a value Seal or
// this release seals: a stored API response, a share label, a user's
// metadata (dropped by migration 0060).
var compactPlain = []string{"ohs_core.idempotency_keys", "ohs_sync.shares", "ohs_core.end_users"}

// hourlyAggregate is the continuous aggregate of migration 0035: its chunks
// hold the clear sums, minimums and maximums of the hours it materialized.
const hourlyAggregate = "ohs_data.quantity_hourly"

// CompactTarget is one relation Compact rewrites.
type CompactTarget struct {
	// Table is the table it belongs to, schema qualified.
	Table string
	// Relation is the relation rewritten: the table itself, one chunk of
	// it, or one compressed chunk of it, schema qualified and quoted.
	Relation string
	// Kind is "table", "chunk" or "compressed chunk".
	Kind string
	// Recompress is a compressed chunk, compressed again first: an update
	// may have moved rows of it out of their compressed batches.
	Recompress bool
	// Bytes is the relation's size on disk (pg_total_relation_size, its
	// TOAST and indexes included) before the rewrite, and After once
	// rewritten (0 in a dry run).
	Bytes, After int64
	// DeadRows is the dead rows Postgres counts on it before the rewrite
	// (an estimate).
	DeadRows int64
}

// CompactOptions configure Compact.
type CompactOptions struct {
	// DryRun lists what a run would rewrite, changing nothing.
	DryRun bool
	// Force runs even while Status reports something still clear (a run
	// then leaves the clear values in place, rewritten).
	Force bool
	// Tables limits the run to these tables of ohs_data or of compactPlain
	// (names as in Schema, or schema qualified); empty means all of them.
	Tables []string
	// LockTimeout bounds the wait for each relation's lock, and the wait for
	// the transactions open when the run started (0: 30 seconds). A relation
	// that stays locked, or a transaction that stays open, fails the run;
	// running it again rewrites everything again.
	LockTimeout time.Duration
	// Progress, when set, is called after each relation with its position
	// in the plan (n relations; compressing again can change the
	// compressed chunks, so the last count may differ by a few).
	Progress func(i, n int, t CompactTarget)
}

// CompactReport is what a run rewrote (or would).
type CompactReport struct {
	Targets       []CompactTarget
	Before, After int64
}

// ErrNotSealed is Compact on an instance that still stores something clear.
var ErrNotSealed = errors.New("vault: health data is still stored clear; run `ohs vault seal` first (or compact --force)")

// ErrOlderTransaction is Compact giving up on a transaction that was open
// before the run and still is: a rewrite would keep what it may read.
var ErrOlderTransaction = errors.New("vault: compact: a transaction older than this run is still open, so a rewrite would keep the old values; " +
	"end it (pg_stat_activity, column backend_xmin) and run it again")

// waitForOlder returns once every transaction that was open when it was
// called has ended, on any database of the server: their snapshots bound what
// VACUUM FULL may remove.
func waitForOlder(ctx context.Context, db Querier, timeout time.Duration) error {
	var now string
	if err := db.QueryRow(ctx, `SELECT pg_current_xact_id()::text`).Scan(&now); err != nil {
		return fmt.Errorf("vault: compact: %w", err)
	}
	deadline := time.Now().Add(timeout)
	for {
		var ended bool
		if err := db.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot()) > $1::text::xid8`, now).Scan(&ended); err != nil {
			return fmt.Errorf("vault: compact: %w", err)
		}
		if ended {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrOlderTransaction
		}
		if !sleep(ctx, 50*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// compactTables lists the tables to rewrite, schema qualified, that exist.
func compactTables(ctx context.Context, pool *pgxpool.Pool, only []string) ([]string, error) {
	var all []string
	for name := range Schema {
		all = append(all, "ohs_data."+name)
	}
	slices.Sort(all)
	all = append(all, hourlyAggregate)
	all = append(all, compactPlain...)
	if len(only) > 0 {
		want := map[string]bool{}
		for _, t := range only {
			if !strings.Contains(t, ".") {
				t = "ohs_data." + t
			}
			if !slices.Contains(all, t) {
				return nil, fmt.Errorf("vault: compact: %s is not a table compact rewrites", t)
			}
			want[t] = true
		}
		all = slices.DeleteFunc(all, func(t string) bool { return !want[t] })
	}
	var out []string
	for _, t := range all {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, t).Scan(&exists); err != nil {
			return nil, fmt.Errorf("vault: compact: %w", err)
		}
		if exists {
			out = append(out, t)
		}
	}
	return out, nil
}

// compactQuerier is what the plan reads through: the pool or the run's
// connection.
type compactQuerier interface {
	Querier
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// hypertable reports whether table is a TimescaleDB hypertable. It reads
// only the public information views, which keep their shape across
// TimescaleDB releases.
func hypertable(ctx context.Context, db compactQuerier, table string) (bool, error) {
	var ok bool
	err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb')`).Scan(&ok)
	if err != nil || !ok {
		return false, err
	}
	schema, name, _ := strings.Cut(table, ".")
	err = db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM timescaledb_information.hypertables
		WHERE hypertable_schema = $1 AND hypertable_name = $2)`, schema, name).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("vault: compact: %w", err)
	}
	return ok, nil
}

// aggregateStore is the hypertable a continuous aggregate keeps its
// materialized rows in, schema qualified, or "" when table is not one.
func aggregateStore(ctx context.Context, db compactQuerier, table string) (string, error) {
	if table != hourlyAggregate {
		return "", nil
	}
	schema, name, _ := strings.Cut(table, ".")
	var store string
	err := db.QueryRow(ctx, `SELECT materialization_hypertable_schema || '.' || materialization_hypertable_name
		FROM timescaledb_information.continuous_aggregates WHERE view_schema = $1 AND view_name = $2`, schema, name).Scan(&store)
	if err != nil {
		return "", fmt.Errorf("vault: compact: %s: %w", table, err)
	}
	return store, nil
}

// aggregateTargets lists the chunks of a continuous aggregate's store.
func aggregateTargets(ctx context.Context, db compactQuerier, table, store string) ([]CompactTarget, error) {
	ts, err := chunkTargets(ctx, db, store)
	for i := range ts {
		ts[i].Table = table
	}
	return ts, err
}

// chunkTargets lists the chunks of a hypertable, oldest first.
func chunkTargets(ctx context.Context, db compactQuerier, table string) ([]CompactTarget, error) {
	schema, name, _ := strings.Cut(table, ".")
	rows, err := db.Query(ctx, `SELECT format('%I.%I', chunk_schema, chunk_name), coalesce(is_compressed, false)
		FROM timescaledb_information.chunks WHERE hypertable_schema = $1 AND hypertable_name = $2
		ORDER BY range_start, chunk_name`, schema, name)
	if err != nil {
		return nil, fmt.Errorf("vault: compact: chunks of %s: %w", table, err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CompactTarget, error) {
		t := CompactTarget{Table: table, Kind: "chunk"}
		return t, r.Scan(&t.Relation, &t.Recompress)
	})
}

// compressedTargets lists the compressed chunks of a hypertable: the
// children of its internal compressed hypertable. It is read again after the
// chunks are compressed again, which can replace them.
func compressedTargets(ctx context.Context, db compactQuerier, table string) ([]CompactTarget, error) {
	schema, name, _ := strings.Cut(table, ".")
	rows, err := db.Query(ctx, `SELECT i.inhrelid::regclass::text
		FROM _timescaledb_catalog.hypertable h
		JOIN _timescaledb_catalog.hypertable c ON c.id = h.compressed_hypertable_id
		JOIN pg_inherits i ON i.inhparent = format('%I.%I', c.schema_name, c.table_name)::regclass
		WHERE h.schema_name = $1 AND h.table_name = $2
		ORDER BY i.inhrelid`, schema, name)
	if err != nil {
		return nil, fmt.Errorf("vault: compact: compressed chunks of %s: %w", table, err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CompactTarget, error) {
		t := CompactTarget{Table: table, Kind: "compressed chunk"}
		return t, r.Scan(&t.Relation)
	})
}

// sizeOf reads a relation's bytes on disk and its dead rows.
func sizeOf(ctx context.Context, db Querier, rel string) (size, dead int64, err error) {
	err = db.QueryRow(ctx, `SELECT pg_total_relation_size($1::regclass),
		coalesce((SELECT n_dead_tup FROM pg_stat_all_tables WHERE relid = $1::regclass), 0)`, rel).Scan(&size, &dead)
	if err != nil {
		return 0, 0, fmt.Errorf("vault: compact: size of %s: %w", rel, err)
	}
	return size, dead, nil
}

// tableTargets lists the relations of one table, in the order Compact
// rewrites them: a plain table alone; a hypertable's chunks, then its
// compressed chunks.
func tableTargets(ctx context.Context, db compactQuerier, table string) ([]CompactTarget, error) {
	store, err := aggregateStore(ctx, db, table)
	if err != nil {
		return nil, err
	}
	if store != "" {
		return aggregateTargets(ctx, db, table, store)
	}
	hyper, err := hypertable(ctx, db, table)
	if err != nil {
		return nil, err
	}
	if !hyper {
		return []CompactTarget{{Table: table, Relation: quoteQualified(table), Kind: "table"}}, nil
	}
	chunks, err := chunkTargets(ctx, db, table)
	if err != nil {
		return nil, err
	}
	compressed, err := compressedTargets(ctx, db, table)
	if err != nil {
		return nil, err
	}
	return append(chunks, compressed...), nil
}

// CompactPlan lists the relations Compact rewrites, in order, with their
// size now.
func CompactPlan(ctx context.Context, pool *pgxpool.Pool, only []string) ([]CompactTarget, error) {
	tables, err := compactTables(ctx, pool, only)
	if err != nil {
		return nil, err
	}
	var out []CompactTarget
	for _, table := range tables {
		ts, err := tableTargets(ctx, pool, table)
		if err != nil {
			return nil, err
		}
		out = append(out, ts...)
	}
	for i := range out {
		if out[i].Bytes, out[i].DeadRows, err = sizeOf(ctx, pool, out[i].Relation); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func quoteQualified(table string) string {
	schema, name, _ := strings.Cut(table, ".")
	return pgx.Identifier{schema, name}.Sanitize()
}

// Compact rewrites the relations of CompactPlan, one by one, each on its
// own (VACUUM FULL cannot run in a transaction): per table, a plain table
// alone, or a hypertable's chunks (each compressed one compressed again
// first) and then its compressed chunks, listed again at that point. It
// refuses to run while Status reports something still clear, unless
// o.Force. It stops at the first error, or when ctx ends between two
// relations, and reports what it did until then.
func Compact(ctx context.Context, pool *pgxpool.Pool, o CompactOptions) (CompactReport, error) {
	if !o.Force && !o.DryRun {
		st, err := Status(ctx, pool)
		if err != nil {
			return CompactReport{}, err
		}
		if !st.Sealed() {
			return CompactReport{}, ErrNotSealed
		}
	}
	plan, err := CompactPlan(ctx, pool, o.Tables)
	if err != nil {
		return CompactReport{}, err
	}
	if o.DryRun {
		r := CompactReport{Targets: plan}
		for _, t := range plan {
			r.Before += t.Bytes
		}
		return r, nil
	}
	timeout := o.LockTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return CompactReport{}, fmt.Errorf("vault: compact: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, fmt.Sprintf(`SET lock_timeout = %d`, timeout.Milliseconds())); err != nil {
		return CompactReport{}, fmt.Errorf("vault: compact: %w", err)
	}
	defer func() {
		// The connection goes back to the pool: leave it as it found it.
		_, _ = conn.Exec(context.WithoutCancel(ctx), `RESET lock_timeout`)
	}()

	var r CompactReport
	rewrite := func(t CompactTarget) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := time.Now()
		var exists bool
		if err := conn.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, t.Relation).Scan(&exists); err != nil {
			return fmt.Errorf("vault: compact: %w", err)
		}
		if !exists {
			// A chunk dropped since it was listed (retention): nothing to do.
			return nil
		}
		var err error
		if t.Bytes, t.DeadRows, err = sizeOf(ctx, conn, t.Relation); err != nil {
			return err
		}
		if t.Recompress {
			if _, err := conn.Exec(ctx, `SELECT compress_chunk($1::regclass, if_not_compressed => true, recompress => true)`,
				t.Relation); err != nil {
				return fmt.Errorf("vault: compact: compress %s again: %w", t.Relation, err)
			}
		}
		if _, err := conn.Exec(ctx, `VACUUM (FULL, ANALYZE) `+t.Relation, pgx.QueryExecModeSimpleProtocol); err != nil {
			return fmt.Errorf("vault: compact: rewrite %s: %w", t.Relation, err)
		}
		if t.After, _, err = sizeOf(ctx, conn, t.Relation); err != nil {
			return err
		}
		r.Targets = append(r.Targets, t)
		r.Before += t.Bytes
		r.After += t.After
		slog.InfoContext(ctx, "vault_compact_relation_done", "table", t.Table, "kind", t.Kind,
			"bytes_before", t.Bytes, "bytes_after", t.After, "duration_ms", time.Since(start).Milliseconds())
		if o.Progress != nil {
			o.Progress(len(r.Targets), max(len(plan), len(r.Targets)), t)
		}
		return nil
	}
	tables, err := compactTables(ctx, pool, o.Tables)
	if err != nil {
		return r, err
	}
	if slices.Contains(tables, hourlyAggregate) {
		// Its rows of the hours sealed since the last refresh still hold the
		// clear statistics: computed again first.
		if _, err := conn.Exec(ctx, `CALL refresh_continuous_aggregate('`+hourlyAggregate+`', NULL, NULL)`, pgx.QueryExecModeSimpleProtocol); err != nil {
			return r, fmt.Errorf("vault: compact: refresh %s: %w", hourlyAggregate, err)
		}
	}
	if err := waitForOlder(ctx, conn, timeout); err != nil {
		return r, err
	}
	for _, table := range tables {
		store, err := aggregateStore(ctx, conn, table)
		if err != nil {
			return r, err
		}
		if store != "" {
			chunks, err := aggregateTargets(ctx, conn, table, store)
			if err != nil {
				return r, err
			}
			for _, c := range chunks {
				if err := rewrite(c); err != nil {
					return r, err
				}
			}
			continue
		}
		hyper, err := hypertable(ctx, conn, table)
		if err != nil {
			return r, err
		}
		if !hyper {
			if err := rewrite(CompactTarget{Table: table, Relation: quoteQualified(table), Kind: "table"}); err != nil {
				return r, err
			}
			continue
		}
		chunks, err := chunkTargets(ctx, conn, table)
		if err != nil {
			return r, err
		}
		for _, c := range chunks {
			if err := rewrite(c); err != nil {
				return r, err
			}
		}
		// Listed again: compressing a chunk again can replace its
		// compressed chunk.
		compressed, err := compressedTargets(ctx, conn, table)
		if err != nil {
			return r, err
		}
		for _, c := range compressed {
			if err := rewrite(c); err != nil {
				return r, err
			}
		}
	}
	return r, nil
}
