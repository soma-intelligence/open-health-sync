// SPDX-License-Identifier: AGPL-3.0-only

package hostedmetrics

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/demo"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
)

// ImportBatch matches the batch of a part that `ohs import` sent: an operator
// moving files in, not a source that syncs.
const ImportBatch = `^(ahx|mif|af1)-`

// sandboxSlug is the provider of connectors/sandbox, which cannot be imported
// here: that would register it.
const sandboxSlug = "sandbox"

// liveObject says that the raw object o of the end user u came from a real
// source. $1 is demoRefs, $2 sandboxSlug, $3 ImportBatch. A demo user has no
// other mark than its external_ref.
const liveObject = `o.provider <> $2 AND o.batch !~ $3 AND coalesce(u.external_ref, '') <> ALL ($1)`

// storedObject says that a write that is over stored records of the raw
// object o, whether or not anything counted live syncs then. The log of the
// ETL tells. It is pruned after some months, with the jobs that are done: an
// object that has neither a log nor a job left was processed before that.
const storedObject = `coalesce((
		SELECT sum(CASE l.metric_type WHEN 'all' THEN l.records_written WHEN 'deleted_records' THEN -l.records_written ELSE 0 END)
		FROM ohs_sync.sync_log l
		WHERE l.tenant_id = o.tenant_id AND l.user_id = o.user_id AND l.raw_key = o.key AND l.stage = 'etl') > 0,
	NOT EXISTS (
		SELECT FROM ohs_sync.etl_jobs j
		WHERE j.tenant_id = o.tenant_id AND j.user_id = o.user_id AND j.key = o.key AND j.status <> 'done'))`

// demoRefs are the external_ref of the users `ohs seed --demo` and the console
// create, unless they are told another.
var demoRefs = func() (refs []string) {
	for _, p := range demo.Personas {
		refs = append(refs, demo.DefaultExternalRef(p.Name))
	}
	return refs
}()

// LiveSyncs notes the first live sync of each project: the first time a real
// source stored records for it. Nil is disabled.
type LiveSyncs struct {
	now func() time.Time
	// synced are the tenants known to have a committed row.
	synced sync.Map
}

// NewLiveSyncs returns what the etl workers tell, or nil when it is off. The
// projects that already have real data are marked first, so that none of their
// syncs passes for the first one. Call it before the first job runs. Several
// processes may do it at once, and every start does: the setting may have been
// off for a while.
func NewLiveSyncs(ctx context.Context, pool *pgxpool.Pool, enabled bool) (*LiveSyncs, error) {
	if !enabled {
		return nil, nil
	}
	return openLiveSyncs(ctx, pool, time.Now)
}

func openLiveSyncs(ctx context.Context, pool *pgxpool.Pool, now func() time.Time) (*LiveSyncs, error) {
	// The LIMIT stops at the first such object of each tenant.
	_, err := pool.Exec(ctx, `
		INSERT INTO ohs_core.hosted_live_syncs (tenant_id)
		SELECT t.id FROM ohs_core.tenants t
		CROSS JOIN LATERAL (
			SELECT FROM ohs_core.end_users u JOIN ohs_sync.raw_objects o ON o.tenant_id = u.tenant_id AND o.user_id = u.id
			WHERE u.tenant_id = t.id AND `+liveObject+` AND `+storedObject+`
			LIMIT 1) earlier
		WHERE NOT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = t.id)
		ORDER BY t.id
		FOR KEY SHARE OF t
		ON CONFLICT DO NOTHING`, demoRefs, sandboxSlug, ImportBatch)
	if err != nil {
		return nil, err
	}
	return &LiveSyncs{now: now}, nil
}

// Stored is told of each raw object that stored records, in the transaction
// that stored them (etl.Options.Stored), so the two are kept or lost
// together. The first one of a tenant writes its row, with the instant, or
// without one when a worker that was not counting had stored records before.
// The primary key decides between two at the same time: the second waits for
// the first, which is about to commit.
func (s *LiveSyncs) Stored(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
	if s == nil {
		return nil
	}
	if _, ok := s.synced.Load(job.TenantID); ok {
		return nil
	}
	var known bool
	if err := tx.QueryRow(ctx, `
		WITH live AS (
			SELECT o.tenant_id FROM ohs_core.end_users u JOIN ohs_sync.raw_objects o ON o.tenant_id = u.tenant_id AND o.user_id = u.id
			WHERE u.tenant_id = $4 AND u.id = $5 AND o.key = $6 AND `+liveObject+`
		), first AS (
			INSERT INTO ohs_core.hosted_live_syncs (tenant_id, synced_at)
			SELECT tenant_id, CASE WHEN NOT EXISTS (
				SELECT FROM ohs_core.end_users u JOIN ohs_sync.raw_objects o ON o.tenant_id = u.tenant_id AND o.user_id = u.id
				WHERE u.tenant_id = $4 AND o.key <> $6 AND `+liveObject+` AND `+storedObject+`) THEN $7::timestamptz END
			FROM live
			ON CONFLICT DO NOTHING RETURNING 1)
		SELECT EXISTS (SELECT FROM live) AND NOT EXISTS (SELECT FROM first)`,
		demoRefs, sandboxSlug, ImportBatch, job.TenantID, job.UserID, job.Key, instant(s.now())).Scan(&known); err != nil {
		return err
	}
	// Not after its own insert, which may still be rolled back.
	if known {
		s.synced.Store(job.TenantID, nil)
	}
	return nil
}

// queueLiveSyncs moves the first live syncs that wait into hosted_events. The
// write that noted one may have committed long after its instant, so none
// lands before floor: a reader may have taken everything until then for
// complete. nil is no floor. A tenant that is being deleted is left for the
// next time.
func queueLiveSyncs(ctx context.Context, tx pgx.Tx, floor *time.Time) error {
	_, err := tx.Exec(ctx, `
		WITH waiting AS (
			SELECT s.tenant_id, greatest(s.synced_at, $1::timestamptz) AS occurred_at
			FROM ohs_core.hosted_live_syncs s JOIN ohs_core.tenants t ON t.id = s.tenant_id
			WHERE s.synced_at IS NOT NULL
			FOR UPDATE OF s SKIP LOCKED
			FOR KEY SHARE OF t SKIP LOCKED
		), queued AS (
			INSERT INTO ohs_core.hosted_events (tenant_id, kind, day, occurred_at)
			SELECT tenant_id, 'first_live_sync', (occurred_at AT TIME ZONE 'UTC')::date, occurred_at FROM waiting
			ON CONFLICT DO NOTHING)
		UPDATE ohs_core.hosted_live_syncs s SET synced_at = NULL FROM waiting w WHERE s.tenant_id = w.tenant_id`, floor)
	return err
}
