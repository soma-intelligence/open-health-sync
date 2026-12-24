// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package hostedmetrics

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/sandbox"
	"github.com/soma-intelligence/open-health-sync/internal/audit"
	"github.com/soma-intelligence/open-health-sync/internal/collect"
	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/crypto"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/demo"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
	"github.com/soma-intelligence/open-health-sync/internal/webhook"
)

// source is a provider that both answers pulls and takes uploads. A line is a
// record ({"n": 1}), a resource of a chart ({"chart": "1"}), a deletion
// ({"gone": "1"}) or something it cannot map.
type source struct {
	slug string
	// A pull gets lines, then during runs, then the pull ends with err.
	lines  []string
	during func()
	err    error
}

func (s *source) Slug() string                                { return s.slug }
func (s *source) Enabled(connector.Config) bool               { return true }
func (s *source) AuthorizeURL(string, string) (string, error) { return "", nil }
func (s *source) Exchange(context.Context, string, string) (connector.Tokens, error) {
	return connector.Tokens{}, nil
}
func (s *source) Refresh(_ context.Context, t connector.Tokens) (connector.Tokens, error) {
	return t, nil
}

func (s *source) Fetch(ctx context.Context, _ connector.Connection, from, _ time.Time, emit connector.RawSink) error {
	var lines [][]byte
	for _, l := range s.lines {
		lines = append(lines, []byte(l))
	}
	if err := emit.Emit(ctx, "synthetic", from, lines); err != nil {
		return err
	}
	if s.during != nil {
		s.during()
	}
	return s.err
}

func (s *source) ParseUpload(_ connector.UploadMeta, body io.Reader, _ connector.RawSink) error {
	_, err := io.Copy(io.Discard, body)
	return err
}

func (s *source) Map(r connector.RawRecord) (model.MapResult, error) {
	if id, ok := r.Fields["gone"].(string); ok {
		return model.MapResult{Deletions: []model.Deletion{{ExternalID: id}}}, nil
	}
	if id, ok := r.Fields["chart"].(string); ok {
		return model.MapResult{ClinicalRecords: []model.ClinicalRecord{{
			TenantID: r.TenantID, UserID: r.UserID, Provider: r.Provider, ResourceType: "Condition", ExternalID: "Condition/" + id,
			Category: model.CategoryClinical, Resource: []byte(`{"resourceType": "Condition"}`),
		}}}, nil
	}
	n, ok := r.Fields["n"].(float64)
	if !ok {
		return model.MapResult{}, errors.New("synthetic")
	}
	at := time.Date(2026, 12, 1, 0, 0, int(n), 0, time.UTC)
	return model.MapResult{QuantitySamples: []model.QuantitySample{{
		TenantID: r.TenantID, UserID: r.UserID, Provider: r.Provider, ExternalID: fmt.Sprint(n),
		QuantityType: "step_count", Value: n, Unit: "count",
		StartDate: at, EndDate: at.Add(time.Second),
		ContentHash: model.ComputeContentHash(map[string]string{"user_id": r.UserID, "n": fmt.Sprint(n)}),
	}}}, nil
}

// pipeline is the real way of a record into the database: the pull scheduler
// or an upload, the queue and the ETL.
type pipeline struct {
	*fixture
	raw rawstore.Store
	box *crypto.Box
	// pulled and pushed are the two real sources.
	pulled, pushed *source
	batch          int
	workers        []*LiveSyncs
}

func (p *pipeline) lookup(slug string) (connector.Connector, bool) {
	for _, s := range []*source{p.pulled, p.pushed, {slug: sandbox.Slug}} {
		if s.slug == slug {
			return s, true
		}
	}
	return nil, false
}

func (p *pipeline) user(tenant uuid.UUID, ref string) (id uuid.UUID) {
	p.Helper()
	require.NoError(p, p.pool.QueryRow(p.Context(),
		`INSERT INTO ohs_core.end_users (tenant_id, external_ref) VALUES ($1, nullif($2, '')) RETURNING id`, tenant, ref).Scan(&id))
	return id
}

// pull runs the scheduler for one connection of src.
func (p *pipeline) pull(tenantID, user uuid.UUID, src *source) {
	p.Helper()
	token, err := p.box.SealFor([]byte("synthetic"), collect.SealAAD(tenantID, user, src.slug))
	require.NoError(p, err)
	p.exec(`INSERT INTO ohs_sync.connections (tenant_id, user_id, provider, access_token_enc, initial_backfill_at)
		VALUES ($1, $2, $3, $4, now()) ON CONFLICT DO NOTHING`, tenantID, user, src.slug, token)
	require.NoError(p, pgx.BeginFunc(p.Context(), p.pool, func(tx pgx.Tx) error {
		return queue.EnqueuePull(p.Context(), tx, queue.PullJob{TenantID: tenantID, UserID: user, Provider: src.slug,
			From: morning.Add(-time.Hour), To: morning})
	}))
	p.attempt(tenantID)
}

// attempt runs the only pull job of a tenant that is not over, due or not,
// and returns the status it ends with.
func (p *pipeline) attempt(tenantID uuid.UUID) (status string) {
	p.Helper()
	p.exec(`UPDATE ohs_sync.pull_jobs SET not_before = now() WHERE tenant_id = $1 AND status = 'pending'`, tenantID)
	sch := collect.NewScheduler(collect.Deps{Pool: p.pool, Raw: p.raw, Box: p.box, Tenants: tenant.New(p.pool), Lookup: p.lookup},
		collect.SchedulerConfig{})
	p.stamp(func() {
		n, err := sch.PullOnce(p.Context(), 10)
		require.NoError(p, err)
		require.Equal(p, 1, n)
	})
	// On the clock of the test.
	require.NoError(p, p.pool.QueryRow(p.Context(), `UPDATE ohs_sync.pull_jobs SET finished_at = CASE WHEN finished_at IS NOT NULL THEN $2::timestamptz END
		WHERE id = (SELECT max(id) FROM ohs_sync.pull_jobs WHERE tenant_id = $1) RETURNING status`, tenantID, p.now()).Scan(&status))
	return status
}

// push uploads lines as a device does. batch defaults to one of its own.
func (p *pipeline) push(tenantID, user uuid.UUID, src *source, batch string, lines ...string) {
	p.Helper()
	p.batch++
	if batch == "" {
		batch = fmt.Sprintf("device-%d", p.batch)
	}
	var body bytes.Buffer
	zw := gzip.NewWriter(&body)
	_, err := io.WriteString(zw, strings.Join(lines, "\n")+"\n")
	require.NoError(p, err)
	require.NoError(p, zw.Close())
	p.stamp(func() {
		res, err := collect.StorePart(p.Context(), collect.UploadDeps{Pool: p.pool, Raw: p.raw, Device: src},
			collect.Part{Tenant: tenantID, User: user, Type: "synthetic", Day: morning, Batch: batch, Body: body.Bytes()})
		require.NoError(p, err)
		require.False(p, res.Duplicate)
	})
}

// stamp puts what store writes of objects and log on the clock of the test, at
// the time it starts, as the database does with a transaction.
func (p *pipeline) stamp(store func()) {
	p.Helper()
	at, tables := p.now(), []string{"raw_objects", "sync_log"}
	last := make([]int64, len(tables))
	for i, table := range tables {
		require.NoError(p, p.pool.QueryRow(p.Context(), `SELECT coalesce(max(id), 0) FROM ohs_sync.`+table).Scan(&last[i]))
	}
	store()
	for i, table := range tables {
		p.exec(`UPDATE ohs_sync.`+table+` SET created_at = $2 WHERE id > $1`, last[i], at)
	}
}

// prune deletes what is deleted of a tenant in time, long before its raw
// objects: the log, and the jobs that are over.
func (p *pipeline) prune(tenants ...uuid.UUID) {
	p.Helper()
	for _, table := range []string{"sync_log", "etl_jobs", "pull_jobs"} {
		p.exec(`DELETE FROM ohs_sync.`+table+` WHERE tenant_id = ANY ($1)`, tenants)
	}
}

// imported marks what a tenant has stored so far as sent by ohs import.
func (p *pipeline) imported(tenant uuid.UUID) {
	p.Helper()
	p.exec(`UPDATE ohs_sync.raw_objects SET imported = true WHERE tenant_id = $1`, tenant)
}

// process runs every job that waits, as an etl process does, and returns how
// many failed.
func (p *pipeline) process() (failed int) {
	p.Helper()
	jobs := p.claim()
	require.NotEmpty(p, jobs)
	// One claim takes a few jobs of each user.
	for ; len(jobs) > 0; jobs = p.claim() {
		for _, job := range jobs {
			var err error
			p.stamp(func() { err = p.store(job) })
			if err != nil {
				failed++
			}
		}
	}
	return failed
}

func (p *pipeline) claim() (jobs []queue.ETLJob) {
	p.Helper()
	for _, tier := range []string{queue.TierStandard, queue.TierHighFreq} {
		got, err := queue.NewETL(p.pool).Claim(p.Context(), tier, 100)
		require.NoError(p, err)
		jobs = append(jobs, got...)
	}
	return jobs
}

func (p *pipeline) store(job queue.ETLJob) error {
	_, err := etl.ProcessWith(p.Context(), p.pool, p.raw, job, etl.Options{Lookup: p.lookup})
	if err != nil {
		return errors.Join(err, queue.NewETL(p.pool).Fail(p.Context(), job, err))
	}
	return queue.NewETL(p.pool).Complete(p.Context(), job)
}

// processFailing is process with every write rolled back after its last row
// but one: that of the log is written by then.
func (p *pipeline) processFailing() (failed int) {
	p.Helper()
	p.exec(`ALTER TABLE ohs_sync.pull_coverage RENAME TO kept`)
	defer p.exec(`ALTER TABLE ohs_sync.kept RENAME TO pull_coverage`)
	return p.process()
}

// processFrozen starts process and returns once its first write waits before
// its commit. thaw lets it go on, and returns when it is over.
func (p *pipeline) processFrozen() (thaw func()) {
	p.Helper()
	release := p.hold(`LOCK TABLE ohs_sync.pull_coverage IN ACCESS EXCLUSIVE MODE`)
	done := make(chan int, 1)
	go func() { done <- p.process() }()
	p.waiting("pull_coverage", 1)
	return func() {
		release()
		require.Zero(p, <-done)
	}
}

// waiting returns once n statements about table wait for a lock.
func (p *pipeline) waiting(table string, n int) {
	p.Helper()
	require.Eventually(p, func() bool {
		var waiting int
		err := p.pool.QueryRow(p.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%'`, table).Scan(&waiting)
		return err == nil && waiting >= n
	}, 20*time.Second, 20*time.Millisecond)
}

// hold starts a transaction that holds what sql locks, at most until the end of
// the case.
func (p *pipeline) hold(sql string, args ...any) (release func()) {
	p.Helper()
	tx, err := p.pool.Begin(p.Context())
	require.NoError(p, err)
	release = sync.OnceFunc(func() { require.NoError(p, tx.Rollback(context.WithoutCancel(p.Context()))) })
	p.Cleanup(release)
	_, err = tx.Exec(p.Context(), sql, args...)
	require.NoError(p, err)
	return release
}

// worker is the part of an etl process under test.
func (p *pipeline) worker() *LiveSyncs {
	p.workers = append(p.workers, newLiveSyncs(p.pool, p.now))
	return p.workers[len(p.workers)-1]
}

// settle is what the etl processes do until they have caught up with the log.
// A look sees what was logged before it.
func (p *pipeline) settle() {
	p.Helper()
	p.step(time.Millisecond)
	for _, s := range p.workers {
		for caught := false; !caught; caught = !p.searched().Before(p.now()) {
			s.tick(p.Context())
			require.Zero(p, s.failed)
		}
	}
}

// searched is how far the etl processes have looked at the log.
func (p *pipeline) searched() (at time.Time) {
	p.Helper()
	require.NoError(p, p.pool.QueryRow(p.Context(), `SELECT searched_through FROM ohs_core.hosted_live_sync_search`).Scan(&at))
	return at.UTC()
}

// published are the first live syncs a forwarder sees once the etl processes
// have settled, r has flushed and the margin has passed.
func (p *pipeline) published(r *Recorder) []eventRow {
	p.Helper()
	p.settle()
	p.step(time.Minute + time.Millisecond)
	r.tick(p.Context())
	return slices.DeleteFunc(p.forwarded(), func(e eventRow) bool { return e.Name != "first_live_sync" })
}

// known are those of the tenants that count as synced.
func (p *pipeline) known(tenants ...uuid.UUID) (known []uuid.UUID) {
	p.Helper()
	for _, row := range all[struct{ ID uuid.UUID }](p.fixture, `SELECT tenant_id FROM ohs_core.hosted_live_syncs
		WHERE tenant_id = ANY ($1) ORDER BY array_position($1, tenant_id)`, tenants) {
		known = append(known, row.ID)
	}
	return known
}

// TestLiveSync runs every case on one database: each has tenants of its own.
func TestLiveSync(t *testing.T) {
	url := db.TestDB(t)
	pool, err := db.Open(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	raw, err := rawstore.Open("file://" + t.TempDir())
	require.NoError(t, err)
	box, err := crypto.NewKeyring(make([]byte, 32))
	require.NoError(t, err)
	for _, c := range []struct {
		name string
		run  func(*pipeline)
	}{
		{"a pull", testPull},
		{"a push", testPush},
		{"a pull of a chart", testChart},
		{"what is no live sync", testNoLiveSync},
		{"once for a project", testOnce},
		{"two at the same time", testConcurrentSyncs},
		{"data from before collection", testPriorSync},
		{"found after the next one", testFollowedSync},
		{"off", testLiveSyncOff},
		{"deleted tenant", testLiveSyncDeletedTenant},
		{"outlives the queue", testLiveSyncOutlivesQueue},
		{"stored after its instant was published", testLiveSyncLate},
		{"while no api process runs", testLiveSyncWithoutAPI},
		{"a pull that fails after it stored records", testFailedPull},
		{"a pull that succeeds on a retry", testRetriedPull},
		{"a frozen look", testFrozenLook},
		{"looks that fail", testFailedLooks},
		{"a tenant deletion meanwhile", testLiveSyncDeletionOrder},
		{"an app that names its batches like ohs import", testBatchNames},
		{"an earlier deletion or inactive user", testNoPriorSync},
		{"a pause of every process", testLiveSyncPause},
		{"the search is bounded and done once", testLiveSyncSearch},
		{"history that is pruned", testPrunedHistory},
		{"objects that are sealed later", testSealedObjects},
		{"a tenant deletion that is given up", testGivenUpDeletion},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fixture{T: t, url: url, pool: pool, clock: &clock{t: morning}}
			f.empty()
			f.exec(`TRUNCATE ohs_sync.raw_objects, ohs_sync.sync_log, ohs_sync.etl_jobs, ohs_sync.pull_jobs`)
			c.run(&pipeline{fixture: f, raw: raw, box: box, pulled: &source{slug: "synthetic-cloud"}, pushed: &source{slug: "synthetic-device"}})
		})
	}
}

func testPull(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	p.worker()
	p.step(time.Minute)
	p.pulled.lines = []string{`{"n": 1}`, `{"n": 2}`}
	p.pull(id, p.user(id, ""), p.pulled)
	require.Empty(p, p.published(r), "nothing is stored yet")
	at := p.now()
	require.Zero(p, p.process())
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, uuid.Version(4), got[0].ID.Version())
	require.Equal(p, []eventRow{{ID: got[0].ID, Tenant: id, Name: "first_live_sync", At: at}}, got)
	require.Empty(p, p.gaps())
}

func testPush(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	p.worker()
	p.step(time.Minute)
	at := p.now()
	// One record that is stored is enough, next to one that is not.
	p.push(id, p.user(id, "synthetic"), p.pushed, "", `{"n": 1}`, `{"unknown": true}`)
	require.Zero(p, p.process())
	// A read of the same project does not depend on it, nor it on the read.
	p.read(r, id)
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, eventRow{ID: got[0].ID, Tenant: id, Name: "first_live_sync", At: at}, got[0])
	require.Len(p, p.forwarded(), 2)
	require.Equal(p, 1, p.acknowledge(got[0].ID))
	require.Len(p, p.forwarded(), 1)
}

// A health system may return a chart and no measurement.
func testChart(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	p.worker()
	p.step(time.Minute)
	p.pulled.lines = []string{`{"chart": "1"}`}
	p.pull(id, p.user(id, ""), p.pulled)
	at := p.now()
	require.Zero(p, p.process())
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, eventRow{ID: got[0].ID, Tenant: id, Name: "first_live_sync", At: at}, got[0])
}

// None of these is a live sync, and each project still has its first one when
// a real source stores a record.
func testNoLiveSync(p *pipeline) {
	r := p.open(p.pool)
	worker := p.worker()
	for name, c := range map[string]struct {
		sync func(p *pipeline, tenant uuid.UUID)
		// changed says that a look has to decide on the project, each time it
		// logs something. A project may do nothing else for ever.
		changed bool
	}{
		"sandbox": {sync: func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), &source{slug: sandbox.Slug}, "", `{"n": 1}`)
			require.Zero(p, p.process())
		}},
		"demo users": {sync: func(p *pipeline, id uuid.UUID) {
			// Not a provider of theirs: the user is what is not real.
			for _, persona := range demo.Personas {
				p.push(id, p.user(id, demo.DefaultExternalRef(persona.Name)), p.pushed, "", `{"n": 1}`)
			}
			require.Zero(p, p.process())
		}},
		"operator's import": {sync: func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
			p.imported(id)
			require.Zero(p, p.process())
		}},
		"empty pull": {changed: true, sync: func(p *pipeline, id uuid.UUID) {
			p.pulled.lines = nil
			p.pull(id, p.user(id, ""), p.pulled)
		}},
		"failed pull": {changed: true, sync: func(p *pipeline, id uuid.UUID) {
			p.pulled.lines, p.pulled.err = []string{`{"n": 1}`}, errors.New("synthetic")
			p.pull(id, p.user(id, ""), p.pulled)
			p.pulled.err = nil
			require.Zero(p, p.process())
		}},
		"nothing that maps": {sync: func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"unknown": true}`)
			require.Zero(p, p.process())
		}},
		"only deletions": {changed: true, sync: func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"gone": "1"}`, `{"gone": "2"}`)
			require.Zero(p, p.process())
		}},
		"failed job": {sync: func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
			require.Equal(p, 1, p.processFailing())
		}},
	} {
		p.Run(name, func(t *testing.T) {
			sub, f := *p, *p.fixture
			sub.fixture, f.T = &f, t
			p := &sub
			id := p.tenant()
			c.sync(p, id)
			projects, err := worker.projects(p.Context(), changed, demoRefs, sandboxSlug, p.now(), p.now().Add(time.Second))
			require.NoError(p, err)
			require.Equal(p, c.changed, slices.Contains(projects, id))
			require.Empty(p, p.published(r))
			require.Empty(p, p.known(id))
			at := p.now()
			p.push(id, p.user(id, "synthetic"), p.pushed, "", `{"n": 1}`)
			require.Zero(p, p.process())
			got := p.published(r)
			require.Len(p, got, 1)
			require.Equal(p, []any{id, at}, []any{got[0].Tenant, got[0].At})
			require.Equal(p, 1, p.acknowledge(got[0].ID))
		})
	}
}

func testOnce(p *pipeline) {
	id, other := p.tenant(), p.tenant()
	r := p.open(p.pool)
	p.worker()
	user := p.user(id, "")
	p.push(id, user, p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process())
	first := p.published(r)
	require.Len(p, first, 1)
	// The same user again, another one, another source, another process.
	p.push(id, user, p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process())
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	p.pulled.lines = []string{`{"n": 3}`}
	p.pull(id, user, p.pulled)
	p.worker()
	require.Zero(p, p.process())
	require.Equal(p, first, p.published(r))
	require.Equal(p, []uuid.UUID{id}, p.known(id, other))
	// The other project has its own.
	p.push(other, p.user(other, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process())
	require.Len(p, p.published(r), 2)
}

func testConcurrentSyncs(p *pipeline) {
	id := p.tenant()
	r, other := p.open(p.pool), p.open(p.pool)
	p.worker()
	p.worker()
	for range 8 {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	}
	jobs := p.claim()
	require.Len(p, jobs, 8)
	var wg sync.WaitGroup
	failed := make(chan error, len(jobs))
	p.stamp(func() {
		for _, job := range jobs {
			wg.Go(func() { failed <- p.store(job) })
		}
		wg.Wait()
	})
	for range jobs {
		require.NoError(p, <-failed)
	}
	// Two processes are about to write the event, and two recorders flush.
	p.step(time.Millisecond)
	release := p.hold(`LOCK TABLE ohs_core.hosted_events IN SHARE MODE`)
	for _, s := range p.workers {
		wg.Go(func() { s.tick(p.Context()) })
	}
	p.waiting("WITH first AS", 2)
	wg.Go(func() { r.tick(p.Context()) })
	wg.Go(func() { other.tick(p.Context()) })
	release()
	wg.Wait()
	for _, s := range p.workers {
		require.Zero(p, s.failed)
	}
	p.step(time.Minute + time.Millisecond)
	other.tick(p.Context())
	require.Len(p, p.published(r), 1)
}

// Projects that had real data before collection started are known at once,
// however many processes start, and never have a first live sync. The others
// still do.
func testPriorSync(p *pipeline) {
	push := func(batch string, lines ...string) func(uuid.UUID) {
		return func(id uuid.UUID) { p.push(id, p.user(id, ""), p.pushed, batch, lines...) }
	}
	off := func(sync func(uuid.UUID)) uuid.UUID {
		id := p.tenant()
		sync(id)
		return id
	}
	parked := off(push("", `{"n": 1}`))
	require.Equal(p, 1, p.processFailing())
	p.exec(`UPDATE ohs_sync.etl_jobs SET status = 'parked' WHERE tenant_id = $1`, parked)
	pushed := off(push("", `{"n": 1}`))
	pruned := off(push("", `{"n": 1}`))
	sandboxed := off(func(id uuid.UUID) { p.push(id, p.user(id, ""), &source{slug: sandbox.Slug}, "", `{"n": 1}`) })
	demoed := off(func(id uuid.UUID) { p.push(id, p.user(id, "demo-user"), p.pushed, "", `{"n": 1}`) })
	imported := off(push("", `{"n": 1}`))
	p.imported(imported)
	unmarked := off(push("ahx-20260715T070000Z-0123456789ab", `{"n": 1}`)) // before imports had the mark
	failed := off(func(id uuid.UUID) {
		p.pulled.lines, p.pulled.err = []string{`{"n": 1}`}, errors.New("synthetic")
		p.pull(id, p.user(id, ""), p.pulled)
		p.pulled.err = nil
	})
	deletions := off(push("", `{"gone": "1"}`))
	unmapped := off(push("", `{"unknown": true}`))
	require.Zero(p, p.process())
	waiting := off(push("", `{"n": 1}`))
	empty := p.tenant()
	p.prune(pruned)

	p.step(time.Second)
	var wg sync.WaitGroup
	for range 8 {
		s := p.worker()
		wg.Go(func() { s.tick(p.Context()) })
	}
	wg.Wait()
	p.settle()
	none := []uuid.UUID{parked, sandboxed, demoed, imported, unmarked, failed, deletions, unmapped, waiting, empty}
	require.Equal(p, []uuid.UUID{pushed, pruned}, p.known(append([]uuid.UUID{pushed, pruned}, none...)...))

	r := p.open(p.pool)
	for i, id := range append([]uuid.UUID{pushed, pruned}, none...) {
		if id != waiting {
			p.push(id, p.user(id, ""), p.pushed, "", fmt.Sprintf(`{"n": %d}`, 10+i))
		}
	}
	require.Zero(p, p.process())
	var first []uuid.UUID
	for _, e := range p.published(r) {
		first = append(first, e.Tenant)
	}
	require.ElementsMatch(p, none, first)
}

// The event has the instant of the first sync, also when a later one is there
// by the time somebody looks.
func testFollowedSync(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	p.worker()
	p.settle()
	p.step(time.Second)
	at := p.now()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process())
	p.step(time.Second)
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process())
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, at, got[0].At)
}

// The log shows what was stored while nobody looked, for as long as it is
// surely kept. After a longer pause collection starts over, and the time that
// nobody can tell about is a gap, once.
func testLiveSyncPause(p *pipeline) {
	short, pruned, old, late := p.tenant(), p.tenant(), p.tenant(), p.tenant()
	r := p.open(p.pool)
	p.worker()
	p.settle()
	require.Empty(p, p.lost(), "nothing was missed before the first start")
	stored := func(after time.Duration, ids ...uuid.UUID) time.Time {
		p.step(after)
		for _, id := range ids {
			p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		}
		require.Zero(p, p.process())
		return p.now()
	}
	const day = 24 * time.Hour
	p.workers = nil
	at := stored(time.Hour, short)
	p.step(5 * day)
	paused := p.searched()
	p.worker().tick(p.Context())
	require.Equal(p, paused.Add(lookSpan), p.searched(), "a part at a time")
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, []any{short, at}, []any{got[0].Tenant, got[0].At})
	require.Empty(p, p.lost())
	require.Equal(p, 1, p.acknowledge(got[0].ID))

	p.workers = nil
	searched := p.searched()
	stored(day, pruned, old)
	p.prune(pruned)
	at = stored(16*day, late)
	p.step(3 * day)
	back := p.now()
	var wg sync.WaitGroup
	for range 2 {
		s := p.worker()
		wg.Go(func() { s.tick(p.Context()) })
	}
	wg.Wait()
	got = p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, []any{late, at}, []any{got[0].Tenant, got[0].At})
	require.Equal(p, []uuid.UUID{pruned, old, late}, p.known(pruned, old, late))
	gap := []lostRow{{searched, back.Add(-retentionDays*day + time.Millisecond), "expired"}}
	require.Equal(p, gap, p.lost())
	// It is old from the start, and has to stay for a forwarder to see it.
	p.step(2 * day)
	p.published(r)
	require.Equal(p, gap, p.lost())
}

// A database that does not answer costs a bounded try, and the projects of
// before are marked once.
func testLiveSyncSearch(p *pipeline) {
	var ids []uuid.UUID
	for range 5 {
		id := p.tenant()
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		ids = append(ids, id)
	}
	require.Zero(p, p.process())
	p.step(time.Second)
	s := p.worker()
	s.limit = 200 * time.Millisecond
	release := p.hold(`LOCK TABLE ohs_core.hosted_live_syncs IN ACCESS EXCLUSIVE MODE`)
	began := time.Now()
	s.tick(p.Context())
	require.Less(p, time.Since(began), 10*time.Second)
	require.Equal(p, 1, s.failed)
	release()
	require.Empty(p, p.known(ids...))
	s.limit = lookTimeout
	p.settle()
	require.Equal(p, ids, p.known(ids...))

	// Done once: neither this process nor the next one looks at them again.
	p.step(time.Hour)
	p.settle()
	p.exec(`DELETE FROM ohs_core.hosted_live_syncs`)
	p.worker()
	p.settle()
	require.Empty(p, p.known(ids...))
	// Each is still looked at before it gets an event.
	r := p.open(p.pool)
	p.push(ids[0], p.user(ids[0], ""), p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process())
	require.Empty(p, p.published(r))
	require.Equal(p, ids[:1], p.known(ids...))
}

// While nobody can note anything, here for want of the tables, the ETL does
// what it does with them. The event follows with the instant of the sync, and
// what is stored meanwhile does not take its place.
func testFailedLooks(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	s := p.worker()
	p.settle()
	rename := func(from, to string) {
		p.exec(fmt.Sprintf(`DO $$ DECLARE t text; BEGIN
			FOR t IN SELECT tablename FROM pg_tables WHERE schemaname = 'ohs_core' AND tablename LIKE '%s%%' LOOP
				EXECUTE format('ALTER TABLE ohs_core.%%I RENAME TO %%I', t, replace(t, '%s', '%s'));
			END LOOP; END $$`, from, from, to))
	}
	rename("hosted_", "kept_")
	back := sync.OnceFunc(func() { rename("kept_", "hosted_") })
	defer back()
	p.step(time.Second)
	at := p.now()
	for n := range 3 {
		p.push(id, p.user(id, ""), p.pushed, "", fmt.Sprintf(`{"n": %d}`, n))
		require.Zero(p, p.process())
		s.tick(p.Context())
		require.Equal(p, n+1, s.failed)
		p.step(time.Minute)
	}
	back()
	p.workers = nil
	p.worker() // whichever process looks next
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, []any{id, at}, []any{got[0].Tenant, got[0].At})
	require.Empty(p, p.gaps())
}

func testLiveSyncOff(p *pipeline) {
	id := p.tenant()
	s := NewLiveSyncs(p.pool, false)
	require.Nil(p, s)
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process())
	s.Run(p.Context()) // returns
	require.Empty(p, p.known(id))
	require.Empty(p, all[struct{ Since time.Time }](p.fixture, `SELECT since FROM ohs_core.hosted_live_sync_search`))
	require.Empty(p, p.events())
}

func testLiveSyncDeletedTenant(p *pipeline) {
	before, after, stays := p.tenant(), p.tenant(), p.tenant()
	r := p.open(p.pool)
	s := p.worker()
	sync := func(id uuid.UUID) {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		require.Zero(p, p.process())
	}
	remove := func(id uuid.UUID) {
		p.exec(`DELETE FROM ohs_core.end_users WHERE tenant_id = $1`, id)
		p.exec(`DELETE FROM ohs_core.tenants WHERE id = $1`, id)
	}
	sync(before)
	remove(before) // nobody has looked yet
	require.Empty(p, p.published(r))
	sync(after)
	require.Len(p, p.published(r), 1)
	remove(after)
	require.Empty(p, p.published(r))
	require.Empty(p, p.known(before, after))

	// A deletion under way holds up no look and no flush, and one that is given
	// up loses nothing.
	sync(stays)
	p.step(time.Millisecond)
	release := p.hold(`SELECT FROM ohs_core.tenants WHERE id = $1 FOR UPDATE`, stays)
	s.tick(p.Context())
	require.Equal(p, 1, s.failed)
	r.tick(p.Context())
	require.Nil(p, r.batch, "the flush went through")
	release()
	require.Len(p, p.published(r), 1)
}

// The event expires like the others. That the project has synced does not.
func testLiveSyncOutlivesQueue(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	p.worker()
	user := p.user(id, "")
	p.push(id, user, p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process())
	require.Len(p, p.published(r), 1)
	p.step(9 * 24 * time.Hour)
	require.Empty(p, p.published(r))
	require.Equal(p, []string{"expired"}, []string{p.gaps()[0].Reason})
	require.Equal(p, []uuid.UUID{id}, p.known(id))
	p.push(id, user, p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process())
	p.worker()
	require.Empty(p, p.published(r))
}

// A write that has not committed holds up no look. By the time it does, a
// forwarder may have taken its instant for complete: the event keeps it.
// Nothing is missing once it shows, so it leaves no gap.
func testLiveSyncLate(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	p.worker()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	at := p.now()
	thaw := p.processFrozen()
	for range 9 { // as many minutes as an ETL job has
		require.Empty(p, p.published(r))
	}
	require.True(p, p.watermark().After(at))
	require.Empty(p, p.lost())
	thaw()
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, at, got[0].At)
	require.Empty(p, p.lost())
}

// No api process runs for a while, the workers go on: nothing was published
// about that time, so the event keeps its instant.
func testLiveSyncWithoutAPI(p *pipeline) {
	id, early := p.tenant(), p.tenant()
	p.worker()
	sync := func(id uuid.UUID) time.Time {
		p.step(time.Hour)
		at := p.now()
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		require.Zero(p, p.process())
		p.settle()
		return at
	}
	first := sync(early) // before any api process ever ran
	p.step(time.Hour)
	r := p.open(p.pool)
	p.step(time.Hour)
	r.Close()
	second := sync(id)
	p.step(time.Hour)
	p.open(p.pool)
	got := p.forwarded()
	require.Len(p, got, 2, "with the first flush that covers them")
	require.Equal(p, []time.Time{first, second}, []time.Time{got[0].At, got[1].At})
}

// Each data type of a pull is stored before the next one is fetched, so a pull
// that fails leaves records, which the ETL processes during the pull or after.
func testFailedPull(p *pipeline) {
	r := p.open(p.pool)
	p.worker()
	during, after := p.tenant(), p.tenant()
	p.pulled.err = errors.New("synthetic")
	for _, id := range []uuid.UUID{during, after} {
		p.pulled.lines = []string{`{"n": 1}`}
		p.pulled.during = nil
		if id == during {
			p.pulled.during = func() { require.Zero(p, p.process()) }
		}
		p.pull(id, p.user(id, ""), p.pulled)
		if id == after {
			require.Zero(p, p.process())
		}
		p.pulled.during = nil
		require.Empty(p, p.published(r), "another try is due")
		for p.attempt(id) != "parked" {
		}
		require.Empty(p, p.published(r))
	}
	require.Empty(p, p.known(during, after))
	p.pulled.err = nil
	// The next sync that ends well is the first one: an upload, or the same
	// pull once somebody retries it, though it finds nothing new to store.
	want := map[uuid.UUID]time.Time{during: p.now()}
	p.push(during, p.user(during, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process())
	p.settle()
	p.step(time.Second)
	want[after] = p.now()
	p.exec(`UPDATE ohs_sync.pull_jobs SET status = 'pending', attempts = 0, finished_at = NULL WHERE tenant_id = $1`, after)
	require.Equal(p, "done", p.attempt(after))
	require.Empty(p, p.claim(), "nothing new to process")
	got := map[uuid.UUID]time.Time{}
	for _, e := range p.published(r) {
		got[e.Tenant] = e.At
	}
	require.Equal(p, want, got)
}

// A retry stores nothing it finds stored already: the records of the attempt
// that failed are those of the sync that succeeds.
func testRetriedPull(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	p.worker()
	p.pulled.lines, p.pulled.err = []string{`{"n": 1}`}, errors.New("synthetic")
	p.pull(id, p.user(id, ""), p.pulled)
	require.Zero(p, p.process())
	require.Empty(p, p.published(r))
	p.pulled.err = nil
	p.step(time.Hour)
	p.settle()
	at := p.now()
	require.Equal(p, "done", p.attempt(id))
	require.Empty(p, p.claim(), "nothing new to process")
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, []any{id, at}, []any{got[0].Tenant, got[0].At}, "when the sync succeeded")
	require.Empty(p, p.gaps())
}

// An etl process that stops in the middle of a look holds up no write of
// health data, and the others go on once it is gone.
func testFrozenLook(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	s := p.worker()
	p.settle()
	release := p.hold(`WITH held AS MATERIALIZED (SELECT id FROM ohs_core.tenants WHERE id = $1 FOR KEY SHARE)
		INSERT INTO ohs_core.hosted_live_syncs SELECT id FROM held`, id)
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	stored := make(chan int, 1)
	go func() { stored <- p.process() }()
	select {
	case failed := <-stored:
		require.Zero(p, failed)
	case <-time.After(20 * time.Second):
		p.Fatal("the write waits for the look")
	}
	p.step(time.Millisecond)
	s.limit = 200 * time.Millisecond
	s.tick(p.Context())
	require.Equal(p, 1, s.failed)
	release()
	s.limit = lookTimeout
	require.Len(p, p.published(r), 1)
}

// A deletion holds the tenant and waits for a write that holds its user. A look
// waits for neither.
func testLiveSyncDeletionOrder(p *pipeline) {
	webhook.SetStreamRecording(false) // with it on, the write holds the tenant too
	defer webhook.SetStreamRecording(true)
	p.tenant() // one that stays
	id := p.tenant()
	s := p.worker()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	thaw := p.processFrozen()
	deleted := make(chan error, 1)
	go func() {
		_, err := tenant.New(p.pool).DeleteTenant(p.Context(), id, tenant.DeleteTenantOptions{EraseUsers: true, Confirm: "synthetic",
			Event: audit.Event{ActorType: audit.Admin}})
		deleted <- err
	}()
	p.waiting("end_users", 1)
	began := time.Now()
	s.tick(p.Context())
	require.Less(p, time.Since(began), 10*time.Second)
	require.Equal(p, 1, s.failed)
	thaw()
	require.NoError(p, <-deleted)
	var samples int
	require.NoError(p, p.pool.QueryRow(p.Context(), `SELECT count(*) FROM ohs_data.quantity_samples WHERE tenant_id = $1`, id).Scan(&samples))
	require.Equal(p, 1, samples, "written before the deletion went on")
	p.settle()
}

// The batch is the client's to choose: it says nothing about who sent it.
func testBatchNames(p *pipeline) {
	r := p.open(p.pool)
	p.worker()
	for i, batch := range []string{"ahx-20260715T070000Z-0123456789ab", "mif-0123456789abcdef", "af1-0123456789abcdef0123456789abcdef", "pull1-1", "pull99999999999999999999-1"} {
		id := p.tenant()
		p.push(id, p.user(id, ""), p.pushed, batch, `{"n": 1}`)
		require.Zero(p, p.process())
		require.Len(p, p.published(r), i+1, batch)
	}
}

// What a deletion made the ETL write again, and an object that was skipped
// because its user was not active, are no earlier data.
func testNoPriorSync(p *pipeline) {
	deleted, inactive := p.tenant(), p.tenant()
	user := p.user(deleted, "")
	p.push(deleted, user, p.pushed, "ahx-synthetic", `{"n": 1}`, `{"n": 2}`)
	require.Zero(p, p.process())
	p.push(deleted, user, p.pushed, "", `{"gone": "1"}`)
	require.Zero(p, p.process())
	type row struct{ Metric string }
	require.Contains(p, all[row](p.fixture, `SELECT metric_type FROM ohs_sync.sync_log WHERE tenant_id = $1
		AND records_written > 0 AND raw_key = (SELECT max(key) FROM ohs_sync.raw_objects WHERE tenant_id = $1 AND batch <> 'ahx-synthetic')`, deleted),
		row{"daily_summaries"}, "the case is what it says")

	gone := p.user(inactive, "")
	p.push(inactive, gone, p.pushed, "", `{"n": 1}`)
	p.exec(`UPDATE ohs_core.end_users SET status = 'deleting' WHERE id = $1`, gone)
	require.Zero(p, p.process())

	p.step(time.Minute)
	r := p.open(p.pool)
	p.worker()
	p.exec(`DELETE FROM ohs_sync.raw_objects WHERE tenant_id = $1 AND batch = 'ahx-synthetic'`, deleted)
	p.settle()
	require.Empty(p, p.known(deleted, inactive))
	for _, id := range []uuid.UUID{deleted, inactive} {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 3}`)
	}
	require.Zero(p, p.process())
	require.Len(p, p.published(r), 2)
}

// A project that has tried and not synced yet is owed its event, also once
// nothing but the raw objects is left of what it tried.
func testPrunedHistory(p *pipeline) {
	r := p.open(p.pool)
	p.worker()
	p.settle()
	p.step(time.Second)
	gaveUp, nothing := p.tenant(), p.tenant()
	p.pulled.lines, p.pulled.err = []string{`{"n": 1}`}, errors.New("synthetic")
	p.pull(gaveUp, p.user(gaveUp, ""), p.pulled)
	require.Zero(p, p.process())
	for p.attempt(gaveUp) != "parked" {
	}
	p.pulled.err = nil
	p.push(nothing, p.user(nothing, ""), p.pushed, "", `{"unknown": true}`)
	require.Zero(p, p.process())
	p.settle()
	p.step(100 * 24 * time.Hour)
	p.exec(`UPDATE ohs_core.hosted_live_sync_search SET searched_through = $1`, p.now()) // they looked all the time
	p.prune(gaveUp, nothing)
	require.Empty(p, p.published(r))

	at := p.now()
	for _, id := range []uuid.UUID{gaveUp, nothing} {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 2}`)
	}
	require.Zero(p, p.process())
	got := p.published(r)
	require.Len(p, got, 2)
	require.ElementsMatch(p, []uuid.UUID{gaveUp, nothing}, []uuid.UUID{got[0].Tenant, got[1].Tenant})
	require.Equal(p, []time.Time{at, at}, []time.Time{got[0].At, got[1].At})
	require.Empty(p, p.lost())
}

// Sealing what an earlier version stored gives each object another key. The
// project still has earlier data, or its event, and never a second one.
func testSealedObjects(p *pipeline) {
	provider, err := vault.OpenProvider(p.Context(), config.Vault{Provider: "local", RootKey: make([]byte, 32)})
	require.NoError(p, err)
	keys := vault.New(p.pool, provider, vault.Options{CanOpen: true})
	seal := func(users ...uuid.UUID) {
		report, err := vault.Seal(p.Context(), keys, p.pool, p.raw, vault.SealOptions{Rows: etl.Sealer{}, Users: users})
		require.NoError(p, err)
		require.EqualValues(p, len(users), report.RawObjects)
	}
	prior, pruned, synced := p.tenant(), p.tenant(), p.tenant()
	priorUser, prunedUser, syncedUser := p.user(prior, ""), p.user(pruned, ""), p.user(synced, "")
	p.push(prior, priorUser, p.pushed, "", `{"n": 1}`)
	p.push(pruned, prunedUser, p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process())
	p.prune(pruned)
	p.step(time.Second)
	r := p.open(p.pool)
	p.worker()
	seal(priorUser, prunedUser)
	at := p.now()
	p.push(synced, syncedUser, p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process())
	seal(syncedUser)

	want := func() {
		got := p.published(r)
		require.Len(p, got, 1)
		require.Equal(p, []any{synced, at}, []any{got[0].Tenant, got[0].At})
		require.Equal(p, []uuid.UUID{prior, pruned, synced}, p.known(prior, pruned, synced))
	}
	want()
	for _, u := range [][2]uuid.UUID{{prior, priorUser}, {pruned, prunedUser}, {synced, syncedUser}} {
		p.push(u[0], u[1], p.pushed, "", `{"unknown": true}`)
	}
	require.Zero(p, p.process())
	want()
}

// A tenant that is locked when its earlier data is looked for, and free again
// when it syncs, gets no event for that.
func testGivenUpDeletion(p *pipeline) {
	id := p.tenant()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process())
	p.step(time.Second)
	r := p.open(p.pool)
	s := p.worker()
	release := p.hold(`SELECT FROM ohs_core.tenants WHERE id = $1 FOR UPDATE`, id)
	s.tick(p.Context())
	require.Equal(p, 1, s.failed)
	require.Empty(p, p.known(id), "left out")
	release()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process())
	require.Empty(p, p.published(r))
	require.Equal(p, []uuid.UUID{id}, p.known(id))
}
