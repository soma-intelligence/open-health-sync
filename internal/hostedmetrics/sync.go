// SPDX-License-Identifier: AGPL-3.0-only

package hostedmetrics

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/demo"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
)

const (
	// settleEvery is how often the notes of the etl workers are settled.
	settleEvery = 5 * time.Second
	// settleTimeout bounds one try at one project, searchTimeout one step of
	// the search.
	settleTimeout = 5 * time.Second
	searchTimeout = 30 * time.Second
	// markBatch is how many projects one step of the search marks.
	markBatch = 100
	// searchEvery is how often objects without a note are looked for, and how
	// far each search goes back before the last one: a write that lasted
	// longer than that is not found. searchRetry is the wait after a failure.
	searchEvery = 30 * time.Minute
	searchRetry = 15 * time.Second
	// offAfter is how long nobody may have searched before the setting is
	// taken to have been off, so that collection starts over.
	offAfter = 24 * time.Hour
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

const (
	// objects are the raw objects o with their end user u, and the pull job j
	// of those that a pull stored. The batch names it, but an app chooses its
	// own: only a job of the same user and provider counts.
	objects = `ohs_core.end_users u
		JOIN ohs_sync.raw_objects o ON o.tenant_id = u.tenant_id AND o.user_id = u.id
		LEFT JOIN ohs_sync.pull_jobs j ON j.id = substring(o.batch FROM '^pull([0-9]{1,18})-[0-9]+$')::bigint
			AND j.tenant_id = o.tenant_id AND j.user_id = o.user_id AND j.provider = o.provider`

	// live says that o came from a real source. $1 is demoRefs, $2
	// sandboxSlug. A demo user has no other mark than its external_ref.
	live = `o.provider <> $2 AND NOT o.imported AND coalesce(u.external_ref, '') <> ALL ($1)`

	// unnoted says that no note is about o.
	unnoted = `NOT EXISTS (SELECT FROM ohs_core.hosted_live_sync_notes n WHERE n.tenant_id = o.tenant_id AND n.raw_object_id = o.id)`

	// storedAt is when a write first stored records of o, by the log of the
	// ETL, or NULL. Deletions are no records, nor are the daily summaries
	// they made the ETL compute again.
	storedAt = `(SELECT min(w.at) FROM (
			SELECT l.created_at AS at FROM ohs_sync.sync_log l
			WHERE l.tenant_id = o.tenant_id AND l.user_id = o.user_id AND l.raw_key = o.key AND l.stage = 'etl'
			GROUP BY l.created_at
			HAVING coalesce(sum(l.records_written) FILTER (WHERE l.metric_type = 'all'), 0) >
				CASE WHEN bool_or(l.metric_type = 'deleted_records' AND l.records_written > 0)
				THEN sum(l.records_written) FILTER (WHERE l.metric_type IN ('deleted_records', 'daily_summaries')) ELSE 0 END) w)`

	// unlogged says that neither the log nor the jobs of the ETL know o any
	// more: both are deleted some months after it was processed.
	unlogged = `NOT EXISTS (SELECT FROM ohs_sync.sync_log l WHERE l.tenant_id = o.tenant_id AND l.user_id = o.user_id AND l.raw_key = o.key AND l.stage = 'etl')
		AND NOT EXISTS (SELECT FROM ohs_sync.etl_jobs e WHERE e.tenant_id = o.tenant_id AND e.user_id = o.user_id AND e.key = o.key)`

	// pullJob says that j is the pull job of the note n.
	pullJob = `j.id = n.pull_job_id AND j.tenant_id = n.tenant_id AND j.user_id = n.user_id`

	// since is when collection started.
	since = `(SELECT since FROM ohs_core.hosted_live_sync_search)`

	// insertGap goes before what gives the two ends of a gap that an etl
	// process found: it has no run. What may be missing is a first live sync
	// that nobody could look for in time.
	insertGap = `INSERT INTO ohs_core.hosted_gaps (run_id, reason, gap_from, gap_through)
		SELECT '00000000-0000-0000-0000-000000000000'::uuid, 'cut_off', `
)

// LiveSyncs notes the first live sync of each project: the first time that a
// real source stored records for it, in a pull that succeeded or an upload.
// Nil is disabled.
//
// The etl workers only write that an object stored records (Stored). Run
// decides from these notes, outside of any write of health data: nothing here
// may cost one, or hold up a start.
type LiveSyncs struct {
	pool *pgxpool.Pool
	now  func() time.Time
	// started is when this process began to count.
	started time.Time
	// synced are the tenants known to have a committed row.
	synced sync.Map
	// missed is set when a note could not be written.
	missed atomic.Bool

	// The rest belongs to the goroutine of Run.

	// opened is true once the row of the search is there.
	opened bool
	// searchAt is when the next search is due, searches how many are due one
	// after the other, searchErr how the last one ended.
	searchAt  time.Time
	searches  int
	searchErr error
	// marked is the last project looked at, batch how many the next step
	// looks at, for at most searchIn.
	marked   uuid.UUID
	batch    int
	searchIn time.Duration
	// failed counts the ticks that failed in a row.
	failed int
}

// NewLiveSyncs returns what the etl workers tell, or nil when it is off. It
// does not touch the database: Run does.
func NewLiveSyncs(pool *pgxpool.Pool, enabled bool) *LiveSyncs {
	if !enabled {
		return nil
	}
	return newLiveSyncs(pool, time.Now)
}

func newLiveSyncs(pool *pgxpool.Pool, now func() time.Time) *LiveSyncs {
	return &LiveSyncs{pool: pool, now: now, started: instant(now()), batch: markBatch, searchIn: searchTimeout}
}

// Hook is what the etl workers call (etl.WithStored): wanted says, without the
// database, whether a job may be worth a note, and stored writes it. Both are
// nil when it is off.
func (s *LiveSyncs) Hook() (wanted func(queue.ETLJob) bool, stored func(context.Context, pgx.Tx, queue.ETLJob) error) {
	if s == nil {
		return nil, nil
	}
	return s.wanted, s.Stored
}

func (s *LiveSyncs) wanted(job queue.ETLJob) bool {
	_, synced := s.synced.Load(job.TenantID)
	return !synced && job.Provider != sandboxSlug
}

// Stored notes a raw object that stored records, in the transaction that
// stored them (etl.Options.Stored). It reads and appends, and waits for no
// other transaction. When it fails, the note is written later from the log of
// the ETL, with the instant it has there.
func (s *LiveSyncs) Stored(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
	var known bool
	if err := tx.QueryRow(ctx, `
		WITH noted AS (
			INSERT INTO ohs_core.hosted_live_sync_notes (tenant_id, user_id, raw_object_id, pull_job_id, stored_at)
			SELECT o.tenant_id, o.user_id, o.id, j.id, $6::timestamptz FROM `+objects+`
			WHERE u.tenant_id = $3 AND u.id = $4 AND o.key = $5 AND `+live+`
				AND NOT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = $3))
		SELECT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = $3)`,
		demoRefs, sandboxSlug, job.TenantID, job.UserID, job.Key, instant(s.now())).Scan(&known); err != nil {
		s.missed.Store(true)
		slog.DebugContext(ctx, "hostedmetrics: a live sync is stored without its note", "cause", cause(err))
		return err
	}
	if known {
		s.synced.Store(job.TenantID, nil)
	}
	return nil
}

// Run settles the notes until ctx ends. Every etl process runs it, at the same
// time as the others. A failure is logged and tried again.
func (s *LiveSyncs) Run(ctx context.Context) {
	if s == nil {
		return
	}
	t := time.NewTicker(settleEvery)
	defer t.Stop()
	for {
		s.tick(ctx)
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}

func (s *LiveSyncs) tick(ctx context.Context) {
	err := s.open(ctx)
	if err == nil {
		// Twice after a failed note: the write it belongs to may not have
		// committed yet the first time.
		if s.searchErr == nil && s.missed.Swap(false) {
			s.searches, s.searchAt = 2, time.Time{}
		}
		if !s.now().Before(s.searchAt) {
			s.searchErr = s.search(ctx)
		}
		err = errors.Join(s.searchErr, s.settle(ctx))
	}
	if ctx.Err() != nil {
		return
	}
	switch {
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

// open says when collection started, unless another process has. It starts
// over when nobody has searched for a day: a project may have synced since
// then without a trace here. The first syncs of that time have no event, which
// leaves a gap.
func (s *LiveSyncs) open(ctx context.Context) error {
	if s.opened {
		return nil
	}
	err := s.exec(ctx, settleTimeout, `
		WITH before AS (
			SELECT searched_through FROM ohs_core.hosted_live_sync_search
		), started AS (
			INSERT INTO ohs_core.hosted_live_sync_search AS s (since, searched_through) VALUES ($1, $1)
			ON CONFLICT (only_row) DO UPDATE SET since = excluded.since, searched_through = excluded.since, marked = false
			WHERE s.searched_through < $2 RETURNING since)
		`+insertGap+`before.searched_through, started.since FROM before, started`, s.started, s.started.Add(-offAfter))
	s.opened = err == nil
	return err
}

// search looks for what no worker noted, in small steps and for no longer than
// a tick at once. First, and once only, the projects that had real data
// before collection started: the raw objects that tell may be deleted before
// they sync again. Then what was stored since the last search: a worker may
// have failed to note it, or have run without the setting.
func (s *LiveSyncs) search(ctx context.Context) (err error) {
	began := instant(s.now())
	defer func() {
		if err != nil {
			s.searchAt, s.batch = began.Add(searchRetry), max(s.batch/2, 1)
		}
	}()
	for budget := time.Now().Add(settleEvery); ; {
		more, err := s.mark(ctx)
		if err != nil {
			return err
		}
		if !more {
			break
		}
		if time.Now().After(budget) {
			return nil
		}
	}
	tenants, err := s.ids(ctx, `
		SELECT DISTINCT l.tenant_id FROM ohs_sync.sync_log l
		JOIN ohs_core.end_users u ON u.tenant_id = l.tenant_id AND u.id = l.user_id
		JOIN ohs_sync.raw_objects o ON o.tenant_id = l.tenant_id AND o.user_id = l.user_id AND o.key = l.raw_key
		WHERE l.created_at >= (SELECT searched_through FROM ohs_core.hosted_live_sync_search) - make_interval(secs => $3)
			AND l.stage = 'etl' AND l.metric_type = 'all' AND l.records_written > 0 AND `+live+` AND `+unnoted+`
			AND NOT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = l.tenant_id)`,
		demoRefs, sandboxSlug, searchEvery.Seconds())
	if err != nil {
		return err
	}
	for _, id := range tenants {
		if err := s.exec(ctx, s.searchIn, noteMissed, demoRefs, sandboxSlug, id); err != nil {
			return err
		}
	}
	if err := s.exec(ctx, s.searchIn, noteLost, demoRefs, sandboxSlug, searchEvery.Seconds(), began); err != nil {
		return err
	}
	if err := s.exec(ctx, s.searchIn, `UPDATE ohs_core.hosted_live_sync_search SET searched_through = greatest(searched_through, $1)`, began); err != nil {
		return err
	}
	if s.searches--; s.searches <= 0 {
		s.searches, s.searchAt = 0, began.Add(searchEvery)
	}
	return nil
}

// mark is one step of the search for the projects that had real data before
// collection started, in the order of their ids. It says whether there is
// more to do.
func (s *LiveSyncs) mark(ctx context.Context) (more bool, err error) {
	tenants, err := s.ids(ctx, `
		SELECT id FROM ohs_core.tenants t
		WHERE NOT (SELECT marked FROM ohs_core.hosted_live_sync_search) AND id > $1
			AND NOT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = t.id)
		ORDER BY id LIMIT $2`, s.marked, s.batch)
	if err != nil {
		return false, err
	}
	if len(tenants) == 0 {
		s.marked = uuid.Nil
		return false, s.exec(ctx, s.searchIn, `UPDATE ohs_core.hosted_live_sync_search SET marked = true WHERE NOT marked`)
	}
	if err := s.exec(ctx, s.searchIn, markPrior, demoRefs, sandboxSlug, tenants); err != nil {
		return false, err
	}
	s.marked, s.batch = tenants[len(tenants)-1], min(s.batch*2, markBatch)
	return true, nil
}

// markPrior marks those of the projects $3 that had real data before
// collection started. The log of the ETL tells. It is pruned after some
// months, not before the job of the object: an object from before that has
// neither was processed long ago. One from after is no earlier data, whatever
// became of it, and one that has a job and no log was skipped, its user was not
// active. Nor does a pull that has not succeeded count, as far as its job, kept
// for 30 days, tells. A batch named ahx- or mif- is an import from before `ohs
// import` marked what it sends.
//
// A project locked by a deletion is left out: it goes, or settling it looks
// again.
const markPrior = `
	INSERT INTO ohs_core.hosted_live_syncs (tenant_id)
	SELECT t.id FROM ohs_core.tenants t
	CROSS JOIN LATERAL (
		SELECT FROM (
			SELECT o.tenant_id, o.user_id, o.key, o.created_at, j.finished_at FROM ` + objects + `
			WHERE u.tenant_id = t.id AND ` + live + ` AND ` + unnoted + `
				AND o.batch !~ '^(ahx|mif)-' AND coalesce(j.status, 'done') = 'done' OFFSET 0) o
		CROSS JOIN LATERAL (SELECT ` + storedAt + ` AS at) stored
		WHERE CASE WHEN stored.at IS NOT NULL THEN greatest(stored.at, o.finished_at) < ` + since + `
			ELSE o.created_at < ` + since + ` AND ` + unlogged + ` END
		LIMIT 1) earlier
	WHERE t.id = ANY ($3) AND NOT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = t.id)
	ORDER BY t.id
	FOR KEY SHARE OF t SKIP LOCKED
	ON CONFLICT DO NOTHING`

// noteMissed writes the notes that the project $3 lacks, with the instant the
// log of the ETL has: a note failed, or the worker ran without the setting.
// Objects of a pull that was given up have none, as long as it is not tried
// again and succeeds.
const noteMissed = `
	INSERT INTO ohs_core.hosted_live_sync_notes (tenant_id, user_id, raw_object_id, pull_job_id, stored_at)
	SELECT o.tenant_id, o.user_id, o.id, o.pull_job_id, stored.at
	FROM (
		SELECT o.tenant_id, o.user_id, o.id, o.key, o.batch, j.id AS pull_job_id, j.status, j.finished_at FROM ` + objects + `
		WHERE u.tenant_id = $3 AND ` + live + ` AND ` + unnoted + `
			AND NOT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = $3) OFFSET 0) o
	CROSS JOIN LATERAL (SELECT ` + storedAt + ` AS at) stored
	WHERE stored.at IS NOT NULL AND CASE
		WHEN o.pull_job_id IS NULL THEN stored.at >= ` + since + ` AND o.batch !~ '^pull[0-9]+-[0-9]+$'
		WHEN o.status = 'done' THEN greatest(stored.at, o.finished_at) >= ` + since + `
		ELSE o.status <> 'parked' END`

// noteLost leaves a gap, up to $4, for the objects stored since the last search
// that can no longer be noted: their log went before anybody looked there. That
// takes searches that failed for as long as the log is kept.
const noteLost = insertGap + `least(min(o.created_at), $4), $4 FROM ` + objects + `
	WHERE o.created_at >= (SELECT greatest(since, searched_through - make_interval(secs => $3)) FROM ohs_core.hosted_live_sync_search)
		AND ` + live + ` AND ` + unnoted + ` AND ` + unlogged + ` AND j.status IS DISTINCT FROM 'parked'
		AND NOT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = o.tenant_id)
	HAVING count(*) > 0`

// settle decides for the projects that have a note to decide on: of an
// upload, or of a pull that is over.
func (s *LiveSyncs) settle(ctx context.Context) error {
	tenants, err := s.ids(ctx, `
		SELECT DISTINCT n.tenant_id FROM ohs_core.hosted_live_sync_notes n
		LEFT JOIN ohs_sync.pull_jobs j ON `+pullJob+`
		WHERE j.id IS NULL OR j.status IN ('done', 'parked')`)
	if err != nil {
		return err
	}
	var failed error
	for _, id := range tenants {
		if err := s.settleOne(ctx, id); err != nil && failed == nil {
			failed = err
		}
	}
	return failed
}

// settleOne notes the first live sync of a project, or that it had real data
// before, once it has a note of a sync that succeeded: an upload did when its
// records were stored, a pull when its job was done with them stored. The
// notes that are of no more use go with it.
func (s *LiveSyncs) settleOne(ctx context.Context, tenant uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, settleTimeout)
	defer cancel()
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Held through every step: with the project locked for one of them and
		// free for the next, its earlier data would be missed.
		held, err := tx.Exec(ctx, `SELECT FROM ohs_core.tenants WHERE id = $1 FOR KEY SHARE SKIP LOCKED`, tenant)
		if err != nil {
			return err
		}
		if held.RowsAffected() == 0 {
			// Gone, or a deletion is under way: the next time tells.
			_, err := tx.Exec(ctx, `DELETE FROM ohs_core.hosted_live_sync_notes
				WHERE tenant_id = $1 AND NOT EXISTS (SELECT FROM ohs_core.tenants WHERE id = $1)`, tenant)
			return err
		}
		for _, step := range []struct {
			sql  string
			args []any
		}{
			// Of its own: it may be decided before the search gets there.
			{markPrior, []any{demoRefs, sandboxSlug, []uuid.UUID{tenant}}},
			// An earlier object may have no note yet.
			{noteMissed, []any{demoRefs, sandboxSlug, tenant}},
			{`INSERT INTO ohs_core.hosted_live_syncs (tenant_id, synced_at)
				SELECT $1::uuid, min(greatest(n.stored_at, j.finished_at)) FROM ohs_core.hosted_live_sync_notes n
				LEFT JOIN ohs_sync.pull_jobs j ON ` + pullJob + `
				WHERE n.tenant_id = $1 AND (n.pull_job_id IS NULL OR j.status = 'done')
				HAVING count(*) > 0
				ON CONFLICT DO NOTHING`, []any{tenant}},
			// Known now, or of a pull that was given up. With the pull job
			// deleted, and the object not, nobody can say how the pull ended:
			// that leaves a gap.
			{`WITH gone AS (
					DELETE FROM ohs_core.hosted_live_sync_notes n WHERE n.tenant_id = $1 AND (
						EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = $1)
						OR n.pull_job_id IS NOT NULL AND NOT EXISTS (SELECT FROM ohs_sync.pull_jobs j WHERE ` + pullJob + ` AND j.status <> 'parked'))
					RETURNING n.*)
				` + insertGap + `least(min(n.stored_at), $2), $2 FROM gone n
				JOIN ohs_sync.raw_objects o ON o.tenant_id = n.tenant_id AND o.user_id = n.user_id AND o.id = n.raw_object_id
				WHERE n.pull_job_id IS NOT NULL AND NOT EXISTS (SELECT FROM ohs_sync.pull_jobs j WHERE ` + pullJob + `)
					AND NOT EXISTS (SELECT FROM ohs_core.hosted_live_syncs s WHERE s.tenant_id = $1)
				HAVING count(*) > 0`, []any{tenant, instant(s.now())}},
		} {
			if _, err := tx.Exec(ctx, step.sql, step.args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// exec is one statement of its own, for at most limit.
func (s *LiveSyncs) exec(ctx context.Context, limit time.Duration, sql string, args ...any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	_, err := s.pool.Exec(ctx, sql, args...)
	return err
}

// ids reads the tenants sql gives.
func (s *LiveSyncs) ids(ctx context.Context, sql string, args ...any) ([]uuid.UUID, error) {
	ctx, cancel := context.WithTimeout(ctx, s.searchIn)
	defer cancel()
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}
