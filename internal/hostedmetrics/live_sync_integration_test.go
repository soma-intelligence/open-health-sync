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
)

// source is a provider that both answers pulls and takes uploads. A line is a
// record ({"n": 1}), a deletion ({"gone": "1"}) or something it cannot map.
type source struct {
	slug string
	// lines and err are what a pull gets.
	lines []string
	err   error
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
	if s.err != nil || len(s.lines) == 0 {
		return s.err
	}
	var lines [][]byte
	for _, l := range s.lines {
		lines = append(lines, []byte(l))
	}
	return emit.Emit(ctx, "synthetic", from, lines)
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
		TenantID: r.TenantID, UserID: r.UserID, Provider: r.Provider, QuantityType: "step_count", Value: n, Unit: "count",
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
	sch := collect.NewScheduler(collect.Deps{Pool: p.pool, Raw: p.raw, Box: p.box, Tenants: tenant.New(p.pool), Lookup: p.lookup},
		collect.SchedulerConfig{})
	n, err := sch.PullOnce(p.Context(), 10)
	require.NoError(p, err)
	require.Equal(p, 1, n)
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
	res, err := collect.StorePart(p.Context(), collect.UploadDeps{Pool: p.pool, Raw: p.raw, Device: src},
		collect.Part{Tenant: tenantID, User: user, Type: "synthetic", Day: morning, Batch: batch, Body: body.Bytes()})
	require.NoError(p, err)
	require.False(p, res.Duplicate)
}

type stored = func(context.Context, pgx.Tx, queue.ETLJob) error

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
	if err != nil {
		require.NoError(p, queue.NewETL(p.pool).Fail(p.Context(), job, err))
		return false
	}
	require.NoError(p, queue.NewETL(p.pool).Complete(p.Context(), job))
	return true
}

// worker is the part of an etl process under test.
func (p *pipeline) worker() stored {
	p.Helper()
	s, err := openLiveSyncs(p.Context(), p.pool, p.now)
	require.NoError(p, err)
	return s.Stored
}

// published are the first live syncs a forwarder sees once r has flushed and
// the margin has passed.
func (p *pipeline) published(r *Recorder) []eventRow {
	p.Helper()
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
		{"final when it shows", testLiveSyncFinal},
		{"while no api process runs", testLiveSyncWithoutAPI},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fixture{T: t, url: url, pool: pool, clock: &clock{t: morning}}
			f.empty()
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
	require.Zero(p, p.process(live))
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
	require.Zero(p, p.process(live))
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
			require.Zero(p, p.process(live))
		},
		"demo users": func(p *pipeline, id uuid.UUID) {
			// Not a provider of theirs: the user is what is not real.
			for _, persona := range demo.Personas {
				p.push(id, p.user(id, demo.DefaultExternalRef(persona.Name)), p.pushed, "", `{"n": 1}`)
			}
			require.Zero(p, p.process(live))
		},
		"operator's import": func(p *pipeline, id uuid.UUID) {
			user := p.user(id, "")
			for i, batch := range []string{"ahx-20260715T070000Z-0123456789ab", "mif-0123456789abcdef", "af1-0123456789abcdef0123456789abcdef"} {
				p.push(id, user, p.pushed, batch, fmt.Sprintf(`{"n": %d}`, 100+i))
			}
			require.Zero(p, p.process(live))
		},
		"empty pull": func(p *pipeline, id uuid.UUID) {
			p.pulled.lines = nil
			p.pull(id, p.user(id, ""), p.pulled)
		},
		"failed pull": func(p *pipeline, id uuid.UUID) {
			p.pulled.err = errors.New("synthetic")
			p.pull(id, p.user(id, ""), p.pulled)
			p.pulled.err = nil
		},
		"nothing that maps": func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"unknown": true}`)
			require.Zero(p, p.process(live))
		},
		"only deletions": func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"gone": "1"}`, `{"gone": "2"}`)
			require.Zero(p, p.process(live))
		},
		"failed job": func(p *pipeline, id uuid.UUID) {
			p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
			require.Equal(p, 1, p.process(func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
				require.NoError(p, live(ctx, tx, job))
				return errors.New("the write does not commit")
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
			require.Zero(p, p.process(live))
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
	user := p.user(id, "")
	p.push(id, user, p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(live))
	first := p.published(r)
	require.Len(p, first, 1)
	// The same user again, another one, another source, another process.
	p.push(id, user, p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process(live))
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	p.pulled.lines = []string{`{"n": 3}`}
	p.pull(id, user, p.pulled)
	require.Zero(p, p.process(p.worker()))
	require.Equal(p, first, p.published(r))
	require.Equal(p, []marker{{id, false}}, p.markers(id, other))
	// The other project has its own.
	p.push(other, p.user(other, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(live))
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
	workers := make([]stored, len(jobs))
	for i := range workers {
		workers[i] = p.worker()
	}
	for i, job := range jobs {
		wg.Go(func() {
			_, err := etl.ProcessWith(p.Context(), p.pool, p.raw, job, etl.Options{Lookup: p.lookup,
				Stored: func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
					arrived.Done()
					arrived.Wait()
					return workers[i](ctx, tx, job)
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
	require.Equal(p, 1, p.process(func(context.Context, pgx.Tx, queue.ETLJob) error { return errors.New("synthetic") }))
	p.exec(`UPDATE ohs_sync.etl_jobs SET status = 'parked' WHERE tenant_id = $1`, parked)
	pushed := off(push("", `{"n": 1}`))
	pruned := off(push("", `{"n": 1}`))
	sandboxed := off(func(id uuid.UUID) { p.push(id, p.user(id, ""), &source{slug: sandbox.Slug}, "", `{"n": 1}`) })
	demoed := off(func(id uuid.UUID) { p.push(id, p.user(id, "demo-user"), p.pushed, "", `{"n": 1}`) })
	imported := off(push("af1-0123456789abcdef0123456789abcdef", `{"n": 1}`))
	deletions := off(push("", `{"gone": "1"}`))
	unmapped := off(push("", `{"unknown": true}`))
	require.Zero(p, p.process(nil))
	waiting := off(push("", `{"n": 1}`))
	empty := p.tenant()
	// The log and the finished jobs are pruned long before the raw objects.
	p.exec(`DELETE FROM ohs_sync.sync_log WHERE tenant_id = $1`, pruned)
	p.exec(`DELETE FROM ohs_sync.etl_jobs WHERE tenant_id = $1`, pruned)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := openLiveSyncs(p.Context(), p.pool, p.now); err != nil {
				p.Error(err)
			}
		})
	}
	wg.Wait()
	require.Equal(p, []marker{{pushed, false}, {pruned, false}},
		p.markers(pushed, pruned, parked, sandboxed, demoed, imported, deletions, unmapped, waiting, empty))

	r, live := p.open(p.pool), p.worker()
	for i, id := range []uuid.UUID{pushed, pruned, parked, sandboxed, demoed, imported, deletions, unmapped, empty} {
		p.push(id, p.user(id, ""), p.pushed, "", fmt.Sprintf(`{"n": %d}`, 10+i))
	}
	require.Zero(p, p.process(live))
	var first []uuid.UUID
	for _, e := range p.published(r) {
		first = append(first, e.Tenant)
	}
	require.ElementsMatch(p, []uuid.UUID{parked, sandboxed, demoed, imported, deletions, unmapped, waiting, empty}, first)
}

// While the setting is being turned on, a worker that does not have it yet may
// store the first records of a project after the others have started.
func testMixedWorkers(p *pipeline) {
	id := p.tenant()
	r, live := p.open(p.pool), p.worker()
	user := p.user(id, "")
	p.push(id, user, p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(nil))
	p.push(id, user, p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process(live))
	require.Empty(p, p.published(r))
	require.Equal(p, []marker{{id, false}}, p.markers(id))
}

func testLiveSyncOff(p *pipeline) {
	id := p.tenant()
	s, err := NewLiveSyncs(p.Context(), p.pool, false)
	require.NoError(p, err)
	require.Nil(p, s)
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	require.Zero(p, p.process(s.Stored))
	require.Empty(p, all[marker](p.fixture, `SELECT tenant_id, true FROM ohs_core.hosted_live_syncs`))
	require.Empty(p, p.events())
}

func testLiveSyncDeletedTenant(p *pipeline) {
	before, after, stays := p.tenant(), p.tenant(), p.tenant()
	r, live := p.open(p.pool), p.worker()
	sync := func(id uuid.UUID) {
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		require.Zero(p, p.process(live))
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
	require.Zero(p, p.process(live))
	got := p.published(r)
	require.Len(p, got, 1)
	p.step(9 * 24 * time.Hour)
	require.Empty(p, p.published(r))
	require.Equal(p, []string{"expired"}, []string{p.gaps()[0].Reason})
	require.Equal(p, []marker{{id, false}}, p.markers(id))
	p.push(id, user, p.pushed, "", `{"n": 2}`)
	require.Zero(p, p.process(p.worker()))
	require.Empty(p, p.published(r))
}

// The write that stored the records may commit long after its instant: by then
// a forwarder may have taken that instant for complete.
func testLiveSyncFinal(p *pipeline) {
	id := p.tenant()
	r, live := p.open(p.pool), p.worker()
	p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
	noted, commit, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		p.process(func(ctx context.Context, tx pgx.Tx, job queue.ETLJob) error {
			err := live(ctx, tx, job)
			close(noted)
			<-commit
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
	seen := p.watermark()
	require.True(p, seen.After(at))
	close(commit)
	<-done
	p.published(r)
	got := p.published(r)
	require.Len(p, got, 1)
	require.False(p, got[0].At.Before(seen), "%s is behind %s", got[0].At, seen)
}

// No api process runs for a while, the workers go on: nothing was published
// about that time, so the event keeps its instant.
func testLiveSyncWithoutAPI(p *pipeline) {
	id, early := p.tenant(), p.tenant()
	live := p.worker()
	sync := func(id uuid.UUID) time.Time {
		p.step(time.Hour)
		p.push(id, p.user(id, ""), p.pushed, "", `{"n": 1}`)
		require.Zero(p, p.process(live))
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
