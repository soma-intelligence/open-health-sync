// SPDX-License-Identifier: AGPL-3.0-only

package hostedmetrics

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/demo"
	"github.com/soma-intelligence/open-health-sync/internal/etl/automation"
)

const (
	// lookEvery is the wait between two looks at the sync log, lookRetry the
	// one after a look that failed, lookTimeout the longest one may take.
	lookEvery   = 5 * time.Second
	lookRetry   = 15 * time.Second
	lookTimeout = time.Minute
	// lookBack is how far a look goes back before the end of the last one. A
	// row shows when its transaction commits: an ETL job has 9 minutes for
	// that (queue.VisibilityTimeout), and a pull job is done within 5 minutes
	// of its row. The rest is for clocks that differ.
	lookBack = 15 * time.Minute
	// lookSpan is the most of the log one look reads, after a pause.
	lookSpan = 6 * time.Hour
	// markBatch is how many projects one look checks for data from before
	// collection started, until it was done for all.
	markBatch = 100
	// logKept is how long the log is kept whatever the operator sets.
	logKept = automation.MinTrackingRetentionDays * 24 * time.Hour
)

// sandboxSlug is the provider of connectors/sandbox, which cannot be imported
// here: that would register it.
const sandboxSlug = "sandbox"

// demoRefs are the external_ref of the users `ohs seed --demo` and the console
// create, unless they are told another.
var demoRefs = func() (refs []string) {
	for _, p := range demo.Personas {
		refs = append(refs, demo.DefaultExternalRef(p.Name))
	}
	return refs
}()

// The parts of the statements below. $1 is demoRefs, $2 sandboxSlug.
//
// OFFSET 0 makes PostgreSQL look up a key by its own index. Left to choose, it
// reads all rows of the user for each key: minutes for one with 20,000 objects.
const (
	// objects are the raw objects o with their end user u, and the pull job j
	// of those that a pull stored: only they have captured_at.
	objects = `ohs_core.end_users u
		JOIN ohs_sync.raw_objects o ON o.tenant_id = u.tenant_id AND o.user_id = u.id
		LEFT JOIN ohs_sync.pull_jobs j ON o.captured_at IS NOT NULL AND j.id = substring(o.batch FROM '^pull([0-9]{1,18})-')::bigint
			AND j.tenant_id = o.tenant_id AND j.user_id = o.user_id`

	// live says that o came from a real source. A demo user has no other mark
	// than its external_ref.
	live = `o.provider <> $2 AND NOT o.imported AND coalesce(u.external_ref, '') <> ALL ($1)`

	// etlLog and etlJobs are what the ETL logged about o, and its jobs.
	etlLog = `(SELECT * FROM ohs_sync.sync_log WHERE raw_key = o.key AND stage = 'etl' OFFSET 0) l
			WHERE l.tenant_id = o.tenant_id AND l.user_id = o.user_id`
	etlJobs = `(SELECT * FROM ohs_sync.etl_jobs WHERE key = o.key OFFSET 0) e
			WHERE e.tenant_id = o.tenant_id AND e.user_id = o.user_id`

	// stored gives at, when a write first stored records of o, or NULL.
	// Deletions are no records, nor are the daily summaries they made the ETL
	// compute again.
	stored = `CROSS JOIN LATERAL (SELECT min(w.at) AS at FROM (
			SELECT l.created_at AS at FROM ` + etlLog + `
			GROUP BY l.created_at
			HAVING coalesce(sum(l.records_written) FILTER (WHERE l.metric_type = 'all'), 0) >
				CASE WHEN bool_or(l.metric_type = 'deleted_records' AND l.records_written > 0)
				THEN sum(l.records_written) FILTER (WHERE l.metric_type IN ('deleted_records', 'daily_summaries')) ELSE 0 END) w
		OFFSET 0) stored`

	// unlogged says that neither the log nor the jobs of the ETL know o any
	// more: both are deleted some time after it was processed.
	unlogged = `NOT EXISTS (SELECT FROM ` + etlLog + `) AND NOT EXISTS (SELECT FROM ` + etlJobs + `)`

	// since is when collection started.
	since = `(SELECT since FROM ohs_core.hosted_live_sync_search)`
)

// startSearch starts collection at $1, once for the instance. When nobody has
// looked since $2, the log no longer shows all of that time: collection starts
// over at $3. What came before is a gap: its events expired unseen.
const startSearch = `
	WITH before AS (
		SELECT searched_through FROM ohs_core.hosted_live_sync_search
	), started AS (
		INSERT INTO ohs_core.hosted_live_sync_search AS s (since, searched_through) VALUES ($1, $1)
		ON CONFLICT (only_row) DO UPDATE SET since = $3, searched_through = $3, marked_through = DEFAULT
		WHERE s.searched_through < $2 RETURNING since)
	INSERT INTO ohs_core.hosted_gaps (run_id, reason, gap_from, gap_through)
	SELECT '00000000-0000-0000-0000-000000000000', 'expired', before.searched_through, started.since FROM before, started`

// changed are the projects not known to have synced for which the log has,
// between $3 and $4, records that were stored or a pull that succeeded.
const changed = `
	SELECT DISTINCT l.tenant_id FROM ohs_sync.sync_log l
	JOIN ohs_core.end_users u ON u.tenant_id = l.tenant_id AND u.id = l.user_id
	LEFT JOIN LATERAL (SELECT * FROM ohs_sync.raw_objects WHERE key = l.raw_key OFFSET 0) o ON o.tenant_id = l.tenant_id AND o.user_id = l.user_id
	WHERE l.created_at >= $3 AND l.created_at < $4
		AND (l.stage = 'etl' AND l.metric_type = 'all' AND l.records_written > 0 OR l.stage = 'pull' AND l.status = 'completed')
		AND l.provider <> $2 AND o.imported IS NOT TRUE AND coalesce(u.external_ref, '') <> ALL ($1)
		AND NOT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = l.tenant_id)`

// markPrior marks the project $3 as synced, without an event, when it had real
// data before collection started:
//   - records that the log says were stored, in a pull that had succeeded by
//     then or an upload. A pull whose job is deleted, after 30 days, did;
//   - an object that the log and the jobs have forgotten. One with a job and
//     no log was skipped, its user was not active.
//
// A batch named ahx- or mif- is an import from before `ohs import` marked what
// it sends.
const markPrior = `
	INSERT INTO ohs_core.hosted_live_syncs (tenant_id)
	SELECT $3::uuid WHERE EXISTS (
		SELECT FROM ` + objects + ` ` + stored + `
		WHERE u.tenant_id = $3 AND ` + live + ` AND o.batch !~ '^(ahx|mif)-' AND coalesce(j.status, 'done') = 'done'
			AND CASE WHEN stored.at IS NOT NULL THEN greatest(stored.at, j.finished_at) < ` + since + `
				ELSE o.created_at < ` + since + ` AND ` + unlogged + ` END)
	ON CONFLICT DO NOTHING`

// markFirst marks the project $3 as synced and writes the event, once it has a
// sync that succeeded: an upload did when its records were stored, a pull when
// its job was done with them stored. The primary key of hosted_live_syncs
// decides between two processes.
const markFirst = `
	WITH first AS (
		SELECT min(greatest(stored.at, j.finished_at)) AS at FROM ` + objects + ` ` + stored + `
		WHERE u.tenant_id = $3 AND ` + live + ` AND (o.captured_at IS NULL OR j.status = 'done')
			AND stored.at IS NOT NULL AND greatest(stored.at, j.finished_at) >= ` + since + `
	), synced AS (
		INSERT INTO ohs_core.hosted_live_syncs (tenant_id) SELECT $3::uuid FROM first WHERE at IS NOT NULL
		ON CONFLICT DO NOTHING RETURNING tenant_id)
	INSERT INTO ohs_core.hosted_events (tenant_id, kind, day, occurred_at)
	SELECT tenant_id, 'first_live_sync', (at AT TIME ZONE 'UTC')::date, at FROM first, synced`

// LiveSyncs finds the first live sync of each project: the first time that a
// real source stored records for it, in a pull that succeeded or an upload.
// Nil is disabled.
//
// It reads what the collectors and the ETL log anyway. They know nothing of
// it, so it can neither fail nor hold up a write of health data.
type LiveSyncs struct {
	pool *pgxpool.Pool
	now  func() time.Time
	// started is when this process began to count.
	started time.Time
	// limit is lookTimeout, but for tests.
	limit time.Duration
	// failed counts the looks that failed in a row.
	failed int
}

// NewLiveSyncs returns nil when it is off. It does not touch the database: Run
// does.
func NewLiveSyncs(pool *pgxpool.Pool, enabled bool) *LiveSyncs {
	if !enabled {
		return nil
	}
	return newLiveSyncs(pool, time.Now)
}

func newLiveSyncs(pool *pgxpool.Pool, now func() time.Time) *LiveSyncs {
	return &LiveSyncs{pool: pool, now: now, started: instant(now()), limit: lookTimeout}
}

// Run looks for first live syncs until ctx ends. Several etl processes may do
// it at the same time. A failure is logged and tried again.
func (s *LiveSyncs) Run(ctx context.Context) {
	if s == nil {
		return
	}
	for {
		wait := lookEvery
		if s.tick(ctx); s.failed > 0 {
			wait = lookRetry
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
	}
}

func (s *LiveSyncs) tick(ctx context.Context) {
	err := s.look(ctx)
	switch {
	case ctx.Err() != nil:
	case err != nil:
		if s.failed == 0 {
			slog.WarnContext(ctx, "hostedmetrics: the first live syncs are not all noted, tried again", "cause", cause(err))
		}
		s.failed++
	case s.failed > 0:
		slog.InfoContext(ctx, "hostedmetrics: the first live syncs are noted again", "failed_tries", s.failed)
		s.failed = 0
	}
}

// look decides on the projects for which something was logged since the last
// look of any process. Until that is done, it also decides on the next few of
// all projects, once for the instance: the raw objects that tell of data from
// before collection may be deleted before the project syncs again. What fails
// is looked at again.
func (s *LiveSyncs) look(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.limit)
	defer cancel()
	now := instant(s.now())
	if _, err := s.pool.Exec(ctx, startSearch, s.started, now.Add(-logKept), now.AddDate(0, 0, -retentionDays)); err != nil {
		return err
	}
	var (
		from   time.Time
		marked uuid.UUID
	)
	if err := s.pool.QueryRow(ctx, `SELECT searched_through, marked_through FROM ohs_core.hosted_live_sync_search`).Scan(&from, &marked); err != nil {
		return err
	}
	through := from.Add(lookSpan)
	if through.After(now) {
		through = now
	}
	projects, err := s.projects(ctx, changed, demoRefs, sandboxSlug, from.Add(-lookBack), through)
	if err != nil {
		return err
	}
	next, err := s.projects(ctx, `SELECT id FROM ohs_core.tenants WHERE id > $1 ORDER BY id LIMIT $2`, marked, markBatch)
	if err != nil {
		return err
	}
	if len(next) > 0 {
		marked = next[len(next)-1]
	}
	for _, id := range append(projects, next...) {
		err = errors.Join(err, s.decide(ctx, id))
	}
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `UPDATE ohs_core.hosted_live_sync_search
		SET searched_through = greatest(searched_through, $1), marked_through = greatest(marked_through, $2)`, through, marked)
	return err
}

// decide marks a project that has synced. It fails while a deletion holds the
// project, instead of waiting for it.
func (s *LiveSyncs) decide(ctx context.Context, tenant uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var synced bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = t.id)
			FROM ohs_core.tenants t WHERE t.id = $1 FOR KEY SHARE OF t NOWAIT`, tenant).Scan(&synced)
		if synced || errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		prior, err := tx.Exec(ctx, markPrior, demoRefs, sandboxSlug, tenant)
		if err != nil || prior.RowsAffected() > 0 {
			return err
		}
		_, err = tx.Exec(ctx, markFirst, demoRefs, sandboxSlug, tenant)
		return err
	})
}

func (s *LiveSyncs) projects(ctx context.Context, sql string, args ...any) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}
