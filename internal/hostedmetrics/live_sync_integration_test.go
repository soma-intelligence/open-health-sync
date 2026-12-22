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
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/crypto"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/demo"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/webhook"
)

// source is a provider that both answers pulls and takes uploads. A line is a
// record ({"n": 1}), a deletion ({"gone": "1"}) or something it cannot map.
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

// stamp puts the raw objects that store writes on the clock of the test.
func (p *pipeline) stamp(store func()) {
	p.Helper()
	var last int64
	require.NoError(p, p.pool.QueryRow(p.Context(), `SELECT coalesce(max(id), 0) FROM ohs_sync.raw_objects`).Scan(&last))
	store()
	p.exec(`UPDATE ohs_sync.raw_objects SET created_at = $2 WHERE id > $1`, last, p.now())
}

// prune deletes what is deleted of a tenant in time, long before its raw
// objects: the log, and the jobs that are over.
func (p *pipeline) prune(tenants ...uuid.UUID) {
	p.Helper()
	for _, table := range []string{"sync_log", "etl_jobs", "pull_jobs"} {
		p.exec(`DELETE FROM ohs_sync.`+table+` WHERE tenant_id = ANY ($1)`, tenants)
	}
}

type noteRow struct {
	Tenant, User uuid.UUID
	Job          *int64
}

func (p *pipeline) notes() []noteRow {
	p.Helper()
	return all[noteRow](p.fixture, `SELECT tenant_id, user_id, pull_job_id FROM ohs_core.hosted_live_sync_notes ORDER BY stored_at, raw_object_id`)
}

type stored = func(context.Context, pgx.Tx, queue.ETLJob) error

// imported marks what a tenant has stored so far as sent by ohs import.
func (p *pipeline) imported(tenant uuid.UUID) {
	p.Helper()
	p.exec(`UPDATE ohs_sync.raw_objects SET imported = true WHERE tenant_id = $1`, tenant)
}

// process runs every job that waits, as one worker of a process does, and
// returns how many failed.
func (p *pipeline) process(notes stored) (failed int) {
	p.Helper()
	jobs := p.claim()
	require.NotEmpty(p, jobs)
	// One claim takes a few jobs of each user.
	for ; len(jobs) > 0; jobs = p.claim() {
		for _, job := range jobs {
			if !p.run(job, notes) {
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

func (p *pipeline) run(job queue.ETLJob, notes stored) bool {
	_, err := etl.ProcessWith(p.Context(), p.pool, p.raw, job, etl.Options{Lookup: p.lookup, Stored: notes})
	// On the clock of the test.
	p.exec(`UPDATE ohs_sync.sync_log SET created_at = $2 WHERE raw_key = $1`, job.Key, p.now())
	if err != nil {
		require.NoError(p, queue.NewETL(p.pool).Fail(p.Context(), job, err))
		return false
	}
	require.NoError(p, queue.NewETL(p.pool).Complete(p.Context(), job))
	return true
}

// worker is the part of an etl process under test.
func (p *pipeline) worker() *LiveSyncs {
	p.workers = append(p.workers, newLiveSyncs(p.pool, p.now))
	return p.workers[len(p.workers)-1]
}

// settle is what the etl processes do every few seconds.
func (p *pipeline) settle() {
	p.Helper()
	for _, s := range p.workers {
		s.tick(p.Context())
		require.Zero(p, s.failed)
	}
}

// cut takes the connection of a write away before it commits.
func cut(ctx context.Context, tx pgx.Tx, _ queue.ETLJob) error {
	_, err := tx.Exec(ctx, `SELECT pg_terminate_backend(pg_backend_pid())`)
	return err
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

type marker struct {
	Tenant  uuid.UUID
	Waiting bool
}

func (p *pipeline) markers(tenants ...uuid.UUID) []marker {
	p.Helper()
	return all[marker](p.fixture, `SELECT tenant_id, synced_at IS NOT NULL FROM ohs_core.hosted_live_syncs
		WHERE tenant_id = ANY ($1) ORDER BY array_position($1, tenant_id)`, tenants)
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
		{"what is no live sync", testNoLiveSync},
		{"once for a project", testOnce},
		{"two at the same time", testConcurrentSyncs},
		{"data from before collection", testPriorSync},
		{"a worker without the setting", testMixedWorkers},
		{"off", testLiveSyncOff},
		{"deleted tenant", testLiveSyncDeletedTenant},
		{"outlives the queue", testLiveSyncOutlivesQueue},
		{"stored after its instant was published", testLiveSyncLate},
		{"while no api process runs", testLiveSyncWithoutAPI},
		{"a pull that fails after it stored records", testFailedPull},
		{"a pull that succeeds on a retry", testRetriedPull},
		{"a frozen worker", testFrozenWorker},
		{"tables missing", testLiveSyncNoTables},
		{"a tenant deletion meanwhile", testLiveSyncDeletionOrder},
		{"an app that names its batches like ohs import", testBatchNames},
		{"an earlier deletion or inactive user", testNoPriorSync},
		{"a pause of the setting", testLiveSyncPause},
		{"the search is bounded and done once", testLiveSyncSearch},
		{"a note that fails", testFailedNote},
		{"history that is pruned", testPrunedHistory},
		{"notes that are lost", testLostNotes},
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
	r, live := p.open(p.pool), p.worker()
	p.step(time.Minute)
	p.pulled.lines = []string{`{"n": 1}`, `{"n": 2}`}
	p.pull(id, p.user(id, ""), p.pulled)
	require.Empty(p, p.published(r), "nothing is stored yet")
	at := p.now()
	require.Zero(p, p.process(live.Stored))
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, uuid.Version(4), got[0].ID.Version())
	require.Equal(p, []eventRow{{ID: got[0].ID, Tenant: id, Name: "first_live_sync", At: at}}, got)
	require.Empty(p, p.gaps())
}

func testPush(p *pipeline) {
	id := p.tenant()
	r, live := p.open(p.pool), p.worker()
	p.step(time.Minute)
	at := p.now()
	// One record that is stored is enough, next to one that is not.
	p.push(id, p.user(id, "synthetic"), p.pushed, "", `{"n": 1}`, `{"unknown": true}`)
	require.Zero(p, p.process(live.Stored))
	// A read of the same project does not depend on it, nor it on the read.
	p.read(r, id)
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, eventRow{ID: got[0].ID, Tenant: id, Name: "first_live_sync", At: at}, got[0])
	require.Len(p, p.forwarded(), 2)
	require.Equal(p, 1, p.acknowledge(got[0].ID))
	require.Len(p, p.forwarded(), 1)
}

// None of these is a live sync, and each project still has its first one when
// a real source stores a record.
func testNoLiveSync(p *pipeline) {
	r, live := p.open(p.pool), p.worker()
	for name, sync := range map[string]func(p *pipeline, tenant uuid.UUID){
		"sandbox": func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), &source{slug: sandbox.Slug}, "", `{"n": 1}`)
			require.Zero(p, p.process(live.Stored))
		},
		"demo users": func(p *pipeline, id uuid.UUID) {
			// Not a provider of theirs: the user is what is not real.
			for _, persona := range demo.Personas {
				p.push(id, p.user(id, demo.DefaultExternalRef(persona.Name)), p.pushed, "", `{"n": 1}`)
			}
			require.Zero(p, p.process(live.Stored))
		},
		"operator's import": func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
			p.imported(id)
			require.Zero(p, p.process(live.Stored))
		},
		"empty pull": func(p *pipeline, id uuid.UUID) {
			p.pulled.lines = nil
			p.pull(id, p.user(id, ""), p.pulled)
		},
		"failed pull": func(p *pipeline, id uuid.UUID) {
			p.pulled.lines, p.pulled.err = []string{`{"n": 1}`}, errors.New("synthetic")
			p.pull(id, p.user(id, ""), p.pulled)
			p.pulled.err = nil
			require.Zero(p, p.process(live.Stored))
		},
		"nothing that maps": func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"unknown": true}`)
			require.Zero(p, p.process(live.Stored))
		},
		"only deletions": func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"gone": "1"}`, `{"gone": "2"}`)
			require.Zero(p, p.process(live.Stored))
		},
		"failed job": func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
			require.Equal(p, 1, p.process(func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
				require.NoError(p, live.Stored(ctx, tx, job))
				return cut(ctx, tx, job)
			}))
		},
	} {
		p.Run(name, func(t *testing.T) {
			sub, f := *p, *p.fixture
			sub.fixture, f.T = &f, t
			p := &sub
			id := p.tenant()
			sync(p, id)
			require.Empty(p, p.published(r))
			require.Empty(p, p.markers(id))
			at := p.now()
			p.push(id, p.user(id, "synthetic"), p.pushed, "", `{"n": 1}`)
			require.Zero(p, p.process(live.Stored))
			got := p.published(r)
			require.Len(p, got, 1)
			require.Equal(p, []any{id, at}, []any{got[0].Tenant, got[0].At})
			require.Equal(p, 1, p.acknowledge(got[0].ID))
		})
	}
}

func testOnce(p *pipeline) {
	id, other := p.tenant(), p.tenant()
	r, live := p.open(p.pool), p.worker()
	wanted, _ := live.Hook()
	require.False(p, wanted(queue.ETLJob{TenantID: id, Provider: sandbox.Slug}))
	user := p.user(id, "")
	p.push(id, user, p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(live.Stored))
	first := p.published(r)
	require.Len(p, first, 1)
	require.True(p, wanted(queue.ETLJob{TenantID: id, Provider: "synthetic"}))
	// The same user again, another one, another source, another process.
	p.push(id, user, p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process(live.Stored))
	require.False(p, wanted(queue.ETLJob{TenantID: id, Provider: "synthetic"}), "no more, without a query")
	require.True(p, wanted(queue.ETLJob{TenantID: other, Provider: "synthetic"}))
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	p.pulled.lines = []string{`{"n": 3}`}
	p.pull(id, user, p.pulled)
	require.Zero(p, p.process(p.worker().Stored))
	require.Equal(p, first, p.published(r))
	require.Equal(p, []marker{{id, false}}, p.markers(id, other))
	// The other project has its own.
	p.push(other, p.user(other, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(live.Stored))
	require.Len(p, p.published(r), 2)
}

func testConcurrentSyncs(p *pipeline) {
	id := p.tenant()
	r := p.open(p.pool)
	for range 8 {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	}
	jobs := p.claim()
	require.Len(p, jobs, 8)
	// Each in a process of its own, and none commits before all have stored.
	var arrived, wg sync.WaitGroup
	arrived.Add(len(jobs))
	failed := make(chan error, len(jobs))
	workers := make([]*LiveSyncs, len(jobs))
	for i := range workers {
		workers[i] = p.worker()
	}
	for i, job := range jobs {
		wg.Go(func() {
			_, err := etl.ProcessWith(p.Context(), p.pool, p.raw, job, etl.Options{Lookup: p.lookup,
				Stored: func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
					arrived.Done()
					arrived.Wait()
					return workers[i].Stored(ctx, tx, job)
				}})
			failed <- err
		})
	}
	// Two recorders flush meanwhile.
	other := p.open(p.pool)
	r.tick(p.Context())
	other.tick(p.Context())
	wg.Wait()
	for range jobs {
		require.NoError(p, <-failed)
	}
	wg.Go(func() { r.tick(p.Context()) })
	wg.Go(func() { other.tick(p.Context()) })
	wg.Wait()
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
	require.Equal(p, 1, p.process(cut))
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
	require.Zero(p, p.process(nil))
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
	require.Equal(p, []marker{{pushed, false}, {pruned, false}}, p.markers(append([]uuid.UUID{pushed, pruned}, none...)...))

	r, live := p.open(p.pool), p.worker()
	for i, id := range append([]uuid.UUID{pushed, pruned}, none...) {
		if id != waiting {
			p.push(id, p.user(id, ""), p.pushed, "", fmt.Sprintf(`{"n": %d}`, 10+i))
		}
	}
	require.Zero(p, p.process(live.Stored))
	var first []uuid.UUID
	for _, e := range p.published(r) {
		first = append(first, e.Tenant)
	}
	require.ElementsMatch(p, none, first)
}

// While the setting is being turned on, a worker that does not have it yet may
// store the first records of a project after the others have started. Their
// log says when.
func testMixedWorkers(p *pipeline) {
	alone, followed := p.tenant(), p.tenant()
	r, live := p.open(p.pool), p.worker()
	p.settle()
	p.step(time.Second)
	at := p.now()
	for _, id := range []uuid.UUID{alone, followed} {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	}
	require.Zero(p, p.process(nil))
	p.step(time.Second)
	p.push(followed, p.user(followed, ""), p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process(live.Stored))
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, []any{followed, at}, []any{got[0].Tenant, got[0].At})
	require.Empty(p, p.gaps())
	// Nothing else would tell about the other one but the next search. By
	// then its instant was taken for complete.
	p.step(searchEvery)
	got = p.published(r)
	require.Len(p, got, 2)
	require.ElementsMatch(p, []uuid.UUID{alone, followed}, []uuid.UUID{got[0].Tenant, got[1].Tenant})
	require.Equal(p, []time.Time{at, at}, []time.Time{got[0].At, got[1].At})
	require.Empty(p, p.lost())
}

// Nothing was noted while the setting was off. After a day of that, what is
// stored counts as from before, as it did the first time.
func testLiveSyncPause(p *pipeline) {
	short, long := p.tenant(), p.tenant()
	r := p.open(p.pool)
	p.worker()
	p.settle()
	require.Empty(p, p.lost(), "nothing was missed before the first start")
	p.workers = nil
	off := func(id uuid.UUID, d time.Duration) time.Time {
		p.step(d / 2)
		at := p.now()
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		require.Zero(p, p.process(nil))
		p.step(d / 2)
		return at
	}
	at := off(short, time.Hour)
	p.worker()
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, []any{short, at}, []any{got[0].Tenant, got[0].At})
	require.Empty(p, p.lost())
	p.workers = nil
	var searched time.Time
	require.NoError(p, p.pool.QueryRow(p.Context(), `SELECT searched_through FROM ohs_core.hosted_live_sync_search`).Scan(&searched))
	off(long, offAfter+2*time.Hour)
	// The api process counted all along: only this says that syncs are missing.
	back := p.now()
	p.worker()
	p.worker()
	require.Len(p, p.published(r), 1)
	require.Equal(p, []marker{{short, false}, {long, false}}, p.markers(short, long))
	require.Equal(p, []lostRow{{searched.UTC(), back.Add(time.Millisecond), "cut_off"}}, p.lost(), "once")
}

// The projects of before are marked a few at a time, once, and a database that
// does not answer costs a bounded try.
func testLiveSyncSearch(p *pipeline) {
	var ids []uuid.UUID
	for range 5 {
		id := p.tenant()
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		ids = append(ids, id)
	}
	require.Zero(p, p.process(nil))
	p.step(time.Second)
	s := p.worker()
	s.batch, s.searchIn = 2, 200*time.Millisecond
	tx, err := p.pool.Begin(p.Context())
	require.NoError(p, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(p.Context())) }()
	_, err = tx.Exec(p.Context(), `LOCK TABLE ohs_core.hosted_live_syncs IN ACCESS EXCLUSIVE MODE`)
	require.NoError(p, err)
	began := time.Now()
	s.tick(p.Context())
	require.Less(p, time.Since(began), 10*time.Second)
	require.Equal(p, []int{1, 1}, []int{s.failed, s.batch})
	require.ErrorIs(p, s.searchErr, context.DeadlineExceeded)
	require.NoError(p, tx.Rollback(p.Context()))
	s.searchIn = searchTimeout
	s.tick(p.Context())
	require.Empty(p, p.markers(ids...), "not at once")
	p.step(searchRetry)
	p.settle()
	require.Len(p, p.markers(ids...), len(ids))

	// Done once: neither this process nor the next one looks at them again.
	p.exec(`DELETE FROM ohs_core.hosted_live_syncs`)
	p.step(searchEvery)
	p.worker()
	p.settle()
	require.Empty(p, p.markers(ids...))
	// Each is still looked at before it gets an event.
	r, live := p.open(p.pool), p.worker()
	p.push(ids[0], p.user(ids[0], ""), p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process(live.Stored))
	require.Empty(p, p.published(r))
	require.Equal(p, []marker{{ids[0], false}}, p.markers(ids...))
}

// A note that cannot be written follows later with the instant of the sync,
// and what is stored meanwhile does not take its place.
func testFailedNote(p *pipeline) {
	id, quiet := p.tenant(), p.tenant()
	r, live := p.open(p.pool), p.worker()
	p.settle()
	p.step(time.Second)
	unnoted := func(id uuid.UUID) time.Time {
		tx, err := p.pool.Begin(p.Context())
		require.NoError(p, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(p.Context())) }()
		_, err = tx.Exec(p.Context(), `LOCK TABLE ohs_core.hosted_live_sync_notes IN ACCESS EXCLUSIVE MODE`)
		require.NoError(p, err)
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		require.Zero(p, p.process(live.Stored))
		require.True(p, live.missed.Load())
		return p.now()
	}
	at := unnoted(id)
	p.step(time.Second)
	other := p.worker()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process(other.Stored))
	p.workers = []*LiveSyncs{other} // whichever process settles
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, []any{id, at}, []any{got[0].Tenant, got[0].At})

	// Nothing else comes, but the process knows that a note is missing.
	at = unnoted(quiet)
	p.workers = []*LiveSyncs{live}
	got = p.published(r)
	require.Len(p, got, 2)
	require.Equal(p, []any{quiet, at}, []any{got[1].Tenant, got[1].At})
	require.Empty(p, p.gaps())
}

func testLiveSyncOff(p *pipeline) {
	id := p.tenant()
	s := NewLiveSyncs(p.pool, false)
	require.Nil(p, s)
	_, notes := s.Hook()
	require.Nil(p, notes, "the ETL has nothing to call")
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(notes))
	s.Run(p.Context()) // returns
	require.Empty(p, all[marker](p.fixture, `SELECT tenant_id, true FROM ohs_core.hosted_live_syncs
		UNION ALL SELECT tenant_id, true FROM ohs_core.hosted_live_sync_notes`))
	require.Empty(p, all[struct{ Since time.Time }](p.fixture, `SELECT since FROM ohs_core.hosted_live_sync_search`))
	require.Empty(p, p.events())
}

func testLiveSyncDeletedTenant(p *pipeline) {
	before, after, stays := p.tenant(), p.tenant(), p.tenant()
	r, live := p.open(p.pool), p.worker()
	sync := func(id uuid.UUID) {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		require.Zero(p, p.process(live.Stored))
	}
	remove := func(id uuid.UUID) {
		p.exec(`DELETE FROM ohs_core.end_users WHERE tenant_id = $1`, id)
		p.exec(`DELETE FROM ohs_core.tenants WHERE id = $1`, id)
	}
	sync(before)
	remove(before) // not published yet
	require.Empty(p, p.published(r))
	sync(after)
	require.Len(p, p.published(r), 1)
	remove(after)
	require.Empty(p, p.published(r))
	require.Empty(p, p.markers(before, after))

	// A deletion under way holds up no flush, and one that is given up loses
	// nothing.
	sync(stays)
	tx, err := p.pool.Begin(p.Context())
	require.NoError(p, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(p.Context())) }()
	_, err = tx.Exec(p.Context(), `SELECT FROM ohs_core.tenants WHERE id = $1 FOR UPDATE`, stays)
	require.NoError(p, err)
	require.Empty(p, p.published(r))
	require.Nil(p, r.batch, "the flush went through")
	require.NoError(p, tx.Rollback(p.Context()))
	p.published(r)
	require.Len(p, p.published(r), 1)
}

// The event expires like the others. That the project has synced does not.
func testLiveSyncOutlivesQueue(p *pipeline) {
	id := p.tenant()
	r, live := p.open(p.pool), p.worker()
	user := p.user(id, "")
	p.push(id, user, p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(live.Stored))
	got := p.published(r)
	require.Len(p, got, 1)
	p.step(9 * 24 * time.Hour)
	require.Empty(p, p.published(r))
	require.Equal(p, []string{"expired"}, []string{p.gaps()[0].Reason})
	require.Equal(p, []marker{{id, false}}, p.markers(id))
	p.push(id, user, p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process(p.worker().Stored))
	require.Empty(p, p.published(r))
}

// The write that stored the records may commit long after its instant. By then
// a forwarder may have taken that instant for complete: the event keeps it.
// Nothing is missing once it shows, so it leaves no gap.
func testLiveSyncLate(p *pipeline) {
	id := p.tenant()
	r, live := p.open(p.pool), p.worker()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	noted, thaw, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	commit := sync.OnceFunc(func() { close(thaw) })
	defer commit()
	go func() {
		defer close(done)
		p.process(func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
			err := live.Stored(ctx, tx, job)
			close(noted)
			<-thaw
			return err
		})
	}()
	select {
	case <-noted:
	case <-done:
		p.Fatal("the job ended without a word")
	}
	at := p.now()
	for range 5 {
		require.Empty(p, p.published(r))
	}
	require.True(p, p.watermark().After(at))
	require.Empty(p, p.lost())
	commit()
	<-done
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, at, got[0].At)
	require.Empty(p, p.lost())
}

// No api process runs for a while, the workers go on: nothing was published
// about that time, so the event keeps its instant.
func testLiveSyncWithoutAPI(p *pipeline) {
	id, early := p.tenant(), p.tenant()
	live := p.worker()
	sync := func(id uuid.UUID) time.Time {
		p.step(time.Hour)
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		require.Zero(p, p.process(live.Stored))
		p.settle()
		return p.now()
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
	r, live := p.open(p.pool), p.worker()
	during, after := p.tenant(), p.tenant()
	p.pulled.err = errors.New("synthetic")
	for _, id := range []uuid.UUID{during, after} {
		p.pulled.lines = []string{`{"n": 1}`}
		p.pulled.during = nil
		if id == during {
			p.pulled.during = func() { require.Zero(p, p.process(live.Stored)) }
		}
		p.pull(id, p.user(id, ""), p.pulled)
		if id == after {
			require.Zero(p, p.process(live.Stored))
		}
		p.pulled.during = nil
		p.settle()
		require.Empty(p, p.published(r), "another try is due")
		for p.attempt(id) != "parked" {
		}
		p.settle()
		require.Empty(p, p.published(r))
	}
	require.Empty(p, p.markers(during, after))
	p.pulled.err = nil
	// The next sync that ends well is the first one.
	want := map[uuid.UUID]time.Time{}
	for _, id := range []uuid.UUID{during, after} {
		want[id] = p.now()
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		require.Zero(p, p.process(live.Stored))
		p.settle()
		p.step(time.Second)
	}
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
	r, live := p.open(p.pool), p.worker()
	p.pulled.lines, p.pulled.err = []string{`{"n": 1}`}, errors.New("synthetic")
	user := p.user(id, "")
	p.pull(id, user, p.pulled)
	require.Zero(p, p.process(live.Stored))
	p.settle()
	require.Empty(p, p.published(r))
	notes := p.notes()
	require.Len(p, notes, 1)
	require.NotNil(p, notes[0].Job)
	require.Equal(p, noteRow{id, user, notes[0].Job}, notes[0])
	p.pulled.err = nil
	p.step(time.Hour)
	at := p.now()
	require.Equal(p, "done", p.attempt(id))
	require.Empty(p, p.claim(), "nothing new to process")
	p.settle()
	got := p.published(r)
	require.Len(p, got, 1)
	require.Equal(p, []any{id, at}, []any{got[0].Tenant, got[0].At}, "when the sync succeeded")
	require.Empty(p, p.gaps())
}

// A worker that stops between its note and its commit holds up nobody.
func testFrozenWorker(p *pipeline) {
	id := p.tenant()
	r, live := p.open(p.pool), p.worker()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 2}`)
	jobs := p.claim()
	require.Len(p, jobs, 2)
	noted, thaw := make(chan struct{}), make(chan struct{})
	var frozen sync.WaitGroup
	frozen.Go(func() {
		p.run(jobs[0], func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
			err := live.Stored(ctx, tx, job)
			close(noted)
			<-thaw
			return err
		})
	})
	<-noted
	ctx, cancel := context.WithTimeout(p.Context(), 20*time.Second)
	defer cancel()
	_, err := etl.ProcessWith(ctx, p.pool, p.raw, jobs[1], etl.Options{Lookup: p.lookup, Stored: p.worker().Stored})
	close(thaw)
	frozen.Wait()
	require.NoError(p, err)
	require.NoError(p, queue.NewETL(p.pool).Complete(p.Context(), jobs[1]))
	p.settle()
	require.Len(p, p.published(r), 1)
}

// Without the tables of the hosted counts the ETL does what it does with them.
func testLiveSyncNoTables(p *pipeline) {
	type outcome struct {
		Samples, Logged, Done int
	}
	sync := func(id uuid.UUID, notes stored) outcome {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`, `{"n": 2}`)
		require.Zero(p, p.process(notes))
		return all[outcome](p.fixture, `SELECT (SELECT count(*) FROM ohs_data.quantity_samples WHERE tenant_id = $1)::int,
			(SELECT sum(records_written) FROM ohs_sync.sync_log WHERE tenant_id = $1 AND metric_type = 'all')::int,
			(SELECT count(*) FROM ohs_sync.etl_jobs WHERE tenant_id = $1 AND status = 'done' AND attempts = 0)::int`, id)[0]
	}
	live := p.worker()
	off := sync(p.tenant(), nil)
	require.Equal(p, 2, off.Samples)
	rename := func(from, to string) {
		p.exec(fmt.Sprintf(`DO $$ DECLARE t text; BEGIN
			FOR t IN SELECT tablename FROM pg_tables WHERE schemaname = 'ohs_core' AND tablename LIKE '%s%%' LOOP
				EXECUTE format('ALTER TABLE ohs_core.%%I RENAME TO %%I', t, replace(t, '%s', '%s'));
			END LOOP; END $$`, from, from, to))
	}
	rename("hosted_", "kept_")
	defer rename("kept_", "hosted_")
	require.Equal(p, off, sync(p.tenant(), live.Stored))
}

// With the event stream off the ETL takes no lock on the tenant, and a
// deletion takes that one before those of the users.
func testLiveSyncDeletionOrder(p *pipeline) {
	webhook.SetStreamRecording(false)
	defer webhook.SetStreamRecording(true)
	p.tenant() // one that stays
	id := p.tenant()
	live := p.worker()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	jobs := p.claim()
	require.Len(p, jobs, 1)
	deleted := make(chan error, 1)
	_, err := etl.ProcessWith(p.Context(), p.pool, p.raw, jobs[0], etl.Options{Lookup: p.lookup,
		Stored: func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
			go func() {
				_, err := tenant.New(p.pool).DeleteTenant(p.Context(), id, tenant.DeleteTenantOptions{EraseUsers: true, Confirm: "synthetic",
					Event: audit.Event{ActorType: audit.Admin}})
				deleted <- err
			}()
			// It holds the tenant and waits for the user.
			require.Eventually(p, func() (waits bool) {
				err := p.pool.QueryRow(p.Context(), `SELECT EXISTS (SELECT FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%end_users%')`).Scan(&waits)
				return err == nil && waits
			}, 20*time.Second, 20*time.Millisecond)
			return live.Stored(ctx, tx, job)
		}})
	require.NoError(p, err)
	require.NoError(p, <-deleted)
	var samples int
	require.NoError(p, p.pool.QueryRow(p.Context(), `SELECT count(*) FROM ohs_data.quantity_samples WHERE tenant_id = $1`, id).Scan(&samples))
	require.Equal(p, 1, samples, "written before the deletion went on")
}

// The batch is the client's to choose: it says nothing about who sent it.
func testBatchNames(p *pipeline) {
	r, live := p.open(p.pool), p.worker()
	for i, batch := range []string{"ahx-20260715T070000Z-0123456789ab", "mif-0123456789abcdef", "af1-0123456789abcdef0123456789abcdef", "pull1-1", "pull99999999999999999999-1"} {
		id := p.tenant()
		p.push(id, p.user(id, ""), p.pushed, batch, `{"n": 1}`)
		require.Zero(p, p.process(live.Stored))
		p.settle()
		require.Len(p, p.published(r), i+1, batch)
	}
}

// What a deletion made the ETL write again, and an object that was skipped
// because its user was not active, are no earlier data.
func testNoPriorSync(p *pipeline) {
	deleted, inactive := p.tenant(), p.tenant()
	user := p.user(deleted, "")
	p.push(deleted, user, p.pushed, "ahx-synthetic", `{"n": 1}`, `{"n": 2}`)
	p.exec(`UPDATE ohs_core.end_users SET external_ref = 'demo-user' WHERE id = $1`, user)
	require.Zero(p, p.process(nil))
	p.push(deleted, user, p.pushed, "", `{"gone": "1"}`)
	require.Zero(p, p.process(nil))
	type row struct{ Metric string }
	require.Contains(p, all[row](p.fixture, `SELECT metric_type FROM ohs_sync.sync_log WHERE tenant_id = $1
		AND records_written > 0 AND raw_key = (SELECT max(key) FROM ohs_sync.raw_objects WHERE tenant_id = $1 AND batch <> 'ahx-synthetic')`, deleted),
		row{"daily_summaries"}, "the case is what it says")

	gone := p.user(inactive, "")
	p.push(inactive, gone, p.pushed, "", `{"n": 1}`)
	p.exec(`UPDATE ohs_core.end_users SET status = 'deleting' WHERE id = $1`, gone)
	require.Zero(p, p.process(nil))

	p.step(time.Minute)
	r, live := p.open(p.pool), p.worker()
	p.exec(`UPDATE ohs_core.end_users SET external_ref = NULL WHERE id = $1`, user)
	p.exec(`DELETE FROM ohs_sync.raw_objects WHERE tenant_id = $1 AND batch = 'ahx-synthetic'`, deleted)
	p.settle()
	require.Empty(p, p.markers(deleted, inactive))
	for _, id := range []uuid.UUID{deleted, inactive} {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 3}`)
	}
	require.Zero(p, p.process(live.Stored))
	p.settle()
	require.Len(p, p.published(r), 2)
}

// A project that has tried and not synced yet is owed its event, also once
// nothing but the raw objects is left of what it tried.
func testPrunedHistory(p *pipeline) {
	r, live := p.open(p.pool), p.worker()
	p.settle()
	p.step(time.Second)
	gaveUp, nothing := p.tenant(), p.tenant()
	p.pulled.lines, p.pulled.err = []string{`{"n": 1}`}, errors.New("synthetic")
	p.pull(gaveUp, p.user(gaveUp, ""), p.pulled)
	require.Zero(p, p.process(live.Stored))
	for p.attempt(gaveUp) != "parked" {
	}
	p.pulled.err = nil
	p.push(nothing, p.user(nothing, ""), p.pushed, "", `{"unknown": true}`)
	require.Zero(p, p.process(live.Stored))
	p.settle()
	require.Empty(p, p.notes())
	p.step(100 * 24 * time.Hour)
	p.settle()
	p.prune(gaveUp, nothing)
	require.Empty(p, p.published(r))

	at := p.now()
	for _, id := range []uuid.UUID{gaveUp, nothing} {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 2}`)
	}
	require.Zero(p, p.process(live.Stored))
	got := p.published(r)
	require.Len(p, got, 2)
	require.ElementsMatch(p, []uuid.UUID{gaveUp, nothing}, []uuid.UUID{got[0].Tenant, got[1].Tenant})
	require.Equal(p, []time.Time{at, at}, []time.Time{got[0].At, got[1].At})
	require.Empty(p, p.lost())
}

// When nothing is left to tell whether an object was a live sync, that is a
// gap: once, and not for a user who was erased.
func testLostNotes(p *pipeline) {
	r, live := p.open(p.pool), p.worker()
	p.settle()
	p.step(time.Second)

	// The note failed, and the log went before anybody looked there.
	id := p.tenant()
	at := p.now()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(nil))
	p.step(20 * 24 * time.Hour)
	p.prune(id)
	lost := []lostRow{{at, p.now().Add(time.Millisecond), "cut_off"}}
	require.Empty(p, p.published(r))
	require.Equal(p, lost, p.lost())

	// The note is there, but not the pull job that says how the pull ended.
	other, erased := p.tenant(), p.tenant()
	at = p.now()
	p.pulled.lines = []string{`{"n": 1}`}
	for _, id := range []uuid.UUID{other, erased} {
		p.pull(id, p.user(id, ""), p.pulled)
	}
	require.Zero(p, p.process(live.Stored))
	require.Len(p, p.notes(), 2)
	p.exec(`DELETE FROM ohs_sync.pull_jobs`)
	p.exec(`DELETE FROM ohs_sync.raw_objects WHERE tenant_id = $1`, erased)
	p.step(time.Second)
	lost = append(lost, lostRow{at, p.now().Add(time.Millisecond), "cut_off"})
	require.Empty(p, p.published(r))
	require.Empty(p, p.notes())
	require.Equal(p, lost, p.lost())

	// Each is known once, and each project still has its first sync.
	for range 3 {
		p.step(searchEvery)
		require.Empty(p, p.published(r))
	}
	require.Equal(p, lost, p.lost())
	for _, id := range []uuid.UUID{id, other, erased} {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 2}`)
	}
	require.Zero(p, p.process(live.Stored))
	require.Len(p, p.published(r), 3)
}

// A tenant that is locked while its earlier data is looked for, and free again
// when its sync is noted, gets no event for that.
func testGivenUpDeletion(p *pipeline) {
	id := p.tenant()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(nil))
	p.step(time.Second)
	r, live := p.open(p.pool), p.worker()
	deletion := func(also string) pgx.Tx {
		tx, err := p.pool.Begin(p.Context())
		require.NoError(p, err)
		_, err = tx.Exec(p.Context(), `SELECT FROM ohs_core.tenants WHERE id = $1 FOR UPDATE`, id)
		require.NoError(p, err)
		_, err = tx.Exec(p.Context(), also)
		require.NoError(p, err)
		return tx
	}
	tx := deletion(`SELECT`)
	defer func() { _ = tx.Rollback(context.WithoutCancel(p.Context())) }()
	p.settle()
	require.Empty(p, p.markers(id), "left out")
	require.NoError(p, tx.Rollback(p.Context()))

	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process(live.Stored))
	// Whoever goes on without the tenant waits here, between the two.
	tx = deletion(`LOCK TABLE ohs_core.hosted_live_sync_notes IN SHARE MODE`)
	settled := make(chan struct{})
	go func() {
		defer close(settled)
		live.tick(p.Context())
	}()
	require.Eventually(p, func() (over bool) {
		select {
		case <-settled:
			return true
		default:
		}
		err := p.pool.QueryRow(p.Context(), `SELECT EXISTS (SELECT FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%hosted_live_sync_notes%')`).Scan(&over)
		return err == nil && over
	}, settleTimeout, 10*time.Millisecond)
	require.NoError(p, tx.Rollback(p.Context()))
	<-settled
	require.Empty(p, p.published(r))
	require.Equal(p, []marker{{id, false}}, p.markers(id))
	require.Empty(p, p.notes())
}
