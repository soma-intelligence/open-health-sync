// SPDX-License-Identifier: AGPL-3.0-only

package hostedmetrics

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// cutOffError means that the run cannot go on: another process closed it, or
// the database is back at an earlier flush. What it stored ends at stored.
type cutOffError struct{ stored time.Time }

func (cutOffError) Error() string { return "hostedmetrics: the run is cut off" }

// register writes the row of the run and, when it follows one that was cut
// off, closes that one with its gap. Sent twice, it writes both once.
//
// Only what is observed once the row is there keeps its time, the rest
// counts from this instant: a reader that did not see the run may have taken
// everything until then for complete.
func (r *Recorder) register(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, r.opts.writeIn)
	defer cancel()
	r.mu.Lock()
	r.floor = later(r.now(), r.floor)
	started := r.floor
	r.mu.Unlock()
	g := r.run.cutOff
	if g == nil {
		g = &gap{}
	}
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// Before the row of the run, which moves the watermark past what
		// synced while no run was open.
		var flushed *time.Time
		if err := tx.QueryRow(ctx, `SELECT max(flushed_through) FROM ohs_core.hosted_runs`).Scan(&flushed); err != nil {
			return err
		}
		if err := queueLiveSyncs(ctx, tx, r.run.id, flushed); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			WITH started AS (
				INSERT INTO ohs_core.hosted_runs (run_id, started_at, flushed_through) VALUES ($1, $2, $2)
				ON CONFLICT DO NOTHING RETURNING 1
			), over AS (
				UPDATE ohs_core.hosted_runs SET closed_at = $2 WHERE run_id = $3 AND closed_at IS NULL)
			INSERT INTO ohs_core.hosted_gaps (run_id, gap_from, gap_through, reason, dropped)
			SELECT $3, $4, $5, 'cut_off', $6 FROM started WHERE $7`,
			r.run.id, started, g.run, g.from, g.through, g.dropped, r.run.cutOff != nil)
		return err
	})
	if err != nil {
		return err
	}
	r.run.registered, r.run.started, r.run.through = true, started, started
	r.mu.Lock()
	defer r.mu.Unlock()
	r.floor = later(r.now(), r.floor)
	r.cur.clamp(r.floor)
	return nil
}

// write stores b, once however often it is sent: the sequence of the run
// moves by one in the same transaction. A cutOffError means it will never be.
func (r *Recorder) write(ctx context.Context, b *batch) error {
	ctx, cancel := context.WithTimeout(ctx, r.opts.writeIn)
	defer cancel()
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE ohs_core.hosted_runs
			SET flush_seq = $2, flushed_through = $3, closed_at = CASE WHEN $4 THEN $3::timestamptz END
			WHERE run_id = $1 AND flush_seq = $2 - 1 AND closed_at IS NULL`, r.run.id, b.seq, b.through, b.last)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var (
				seq     int64
				through time.Time
			)
			err := tx.QueryRow(ctx, `SELECT flush_seq, flushed_through FROM ohs_core.hosted_runs WHERE run_id = $1`, r.run.id).Scan(&seq, &through)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				return cutOffError{r.run.started}
			case err == nil && seq != b.seq:
				return cutOffError{instant(through)}
			}
			return err
		}
		if err := writeCounters(ctx, tx, b.counters); err != nil {
			return err
		}
		if err := writeFirsts(ctx, tx, b.firsts); err != nil {
			return err
		}
		if err := queueLiveSyncs(ctx, tx, r.run.id, &r.run.through); err != nil {
			return err
		}
		if b.dropped > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO ohs_core.hosted_gaps (run_id, gap_from, gap_through, reason, dropped)
				VALUES ($1, $2, $3, 'dropped', $4)`, r.run.id, r.run.through, b.through, b.dropped); err != nil {
				return err
			}
		}
		if b.through.Sub(r.unsettled) < settleAfter {
			return nil
		}
		return closeAbandoned(ctx, tx, b.through)
	})
}

// writeCounters adds the counts, in the order of the key so that two
// processes never wait for each other.
func writeCounters(ctx context.Context, tx pgx.Tx, counters map[counterKey]int64) error {
	if len(counters) == 0 {
		return nil
	}
	var (
		days                           []time.Time
		tenants                        []uuid.UUID
		metrics, operations, dimension []string
		values                         []int64
	)
	for k, n := range counters {
		days, tenants, values = append(days, k.day), append(tenants, k.tenant), append(values, n)
		metrics, operations, dimension = append(metrics, k.metric), append(operations, k.operation), append(dimension, k.dimension)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO ohs_core.hosted_counters AS c (day, tenant_id, metric, operation, dimension, value)
		SELECT * FROM unnest($1::date[], $2::uuid[], $3::text[], $4::text[], $5::text[], $6::bigint[])
		ORDER BY 1, 2, 3, 4, 5
		ON CONFLICT (day, tenant_id, metric, operation, dimension) DO UPDATE SET value = c.value + excluded.value`,
		days, tenants, metrics, operations, dimension, values)
	return err
}

// writeFirsts keeps the earliest read of each project and day, and the id it
// was given first. A tenant deleted meanwhile is left out: the lock on its
// row makes a deletion under way and this transaction wait for each other.
func writeFirsts(ctx context.Context, tx pgx.Tx, firsts map[firstKey]time.Time) error {
	if len(firsts) == 0 {
		return nil
	}
	var (
		tenants    []uuid.UUID
		days, read []time.Time
	)
	for k, at := range firsts {
		tenants, days, read = append(tenants, k.tenant), append(days, k.day), append(read, at)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO ohs_core.hosted_events AS e (tenant_id, kind, day, occurred_at)
		SELECT f.tenant_id, 'api_read_succeeded', f.day, f.occurred_at
		FROM unnest($1::uuid[], $2::date[], $3::timestamptz[]) AS f (tenant_id, day, occurred_at)
		JOIN ohs_core.tenants t ON t.id = f.tenant_id
		ORDER BY 1, 3
		FOR KEY SHARE OF t
		ON CONFLICT (tenant_id, kind, day) DO UPDATE SET occurred_at = excluded.occurred_at
		WHERE excluded.occurred_at < e.occurred_at`, tenants, days, read)
	return err
}

// queueLiveSyncs moves the first live syncs that wait into hosted_events, each
// with its own instant. A reader may have taken everything a minute before
// flushed, the last flush, for complete (ohs_hosted.state): one that is
// earlier leaves a gap of that instant. nil is no flush. A tenant that is
// being deleted is left for the next time.
func queueLiveSyncs(ctx context.Context, tx pgx.Tx, run uuid.UUID, flushed *time.Time) error {
	_, err := tx.Exec(ctx, `
		WITH waiting AS (
			SELECT s.tenant_id, s.synced_at FROM ohs_core.hosted_live_syncs s JOIN ohs_core.tenants t ON t.id = s.tenant_id
			WHERE s.synced_at IS NOT NULL
			FOR UPDATE OF s SKIP LOCKED
			FOR KEY SHARE OF t SKIP LOCKED
		), queued AS (
			INSERT INTO ohs_core.hosted_events (tenant_id, kind, day, occurred_at)
			SELECT tenant_id, 'first_live_sync', (synced_at AT TIME ZONE 'UTC')::date, synced_at FROM waiting
			ON CONFLICT DO NOTHING
		), late AS (
			INSERT INTO ohs_core.hosted_gaps (run_id, gap_from, gap_through, reason, dropped)
			SELECT $1, synced_at, synced_at, 'late', 0 FROM waiting WHERE synced_at < $2::timestamptz - interval '1 minute')
		UPDATE ohs_core.hosted_live_syncs s SET synced_at = NULL FROM waiting w WHERE s.tenant_id = w.tenant_id`, run, flushed)
	return err
}

// closeAbandoned closes the runs that have not flushed for abandonAfter,
// each with one gap from its last flush to now. A run another transaction
// holds is being flushed, or closed by someone else.
func closeAbandoned(ctx context.Context, tx pgx.Tx, now time.Time) error {
	_, err := tx.Exec(ctx, `
		WITH silent AS (
			SELECT run_id, flushed_through FROM ohs_core.hosted_runs
			WHERE closed_at IS NULL AND flushed_through < $1
			FOR UPDATE SKIP LOCKED
		), closed AS (
			UPDATE ohs_core.hosted_runs r SET closed_at = $2 FROM silent s WHERE r.run_id = s.run_id
			RETURNING s.run_id, s.flushed_through)
		INSERT INTO ohs_core.hosted_gaps (run_id, gap_from, gap_through, reason)
		SELECT run_id, flushed_through, $2, 'abandoned' FROM closed`, now.Add(-abandonAfter), now)
	return err
}

// expire deletes what is older than before, midnight of a UTC day. The events
// among it that no forwarder acknowledged leave one gap, all together, which
// is kept as long again: it is old from the start. So is the last run to end
// before that day while no other run reaches into it, or a stop longer than
// anything is kept would leave no trace.
func (r *Recorder) expire(ctx context.Context, before time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, r.opts.writeIn)
	defer cancel()
	_, err := r.pool.Exec(ctx, `
		WITH events AS (
			DELETE FROM ohs_core.hosted_events WHERE day < $1::date RETURNING occurred_at, acknowledged_at
		), counters AS (
			DELETE FROM ohs_core.hosted_counters WHERE day < $1::date
		), gaps AS (
			DELETE FROM ohs_core.hosted_gaps WHERE gap_through < $2 AND (reason <> 'expired' OR gap_through < $3)
		), runs AS (
			DELETE FROM ohs_core.hosted_runs r WHERE r.closed_at < $2 AND EXISTS (
				SELECT 1 FROM ohs_core.hosted_runs o
				WHERE o.started_at < $2 AND coalesce(o.closed_at, 'infinity') > r.closed_at))
		INSERT INTO ohs_core.hosted_gaps (run_id, gap_from, gap_through, reason, dropped)
		SELECT $4, min(occurred_at), max(occurred_at), 'expired', count(*) FROM events
		WHERE acknowledged_at IS NULL HAVING count(*) > 0`,
		before, before, before.AddDate(0, 0, -retentionDays), r.run.id)
	return err
}
