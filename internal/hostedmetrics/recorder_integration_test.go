// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package hostedmetrics

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
)

// morning is when the test clock starts.
var morning = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

// clock is the time of every recorder of a test.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// link is the network between one recorder and the database. It can be cut,
// and it can lose the answer to the next commit after the server ran it.
type link struct{ down, loseCommit atomic.Bool }

type linkConn struct {
	net.Conn
	link *link
	lost atomic.Bool
}

func (c *linkConn) Write(b []byte) (int, error) {
	if c.link.down.Load() {
		_ = c.Close()
		return 0, syscall.ECONNRESET
	}
	if bytes.Contains(b, []byte("commit")) && c.link.loseCommit.CompareAndSwap(true, false) {
		c.lost.Store(true)
	}
	return c.Conn.Write(b)
}

func (c *linkConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.lost.Load() || c.link.down.Load() {
		_ = c.Close()
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

type fixture struct {
	*testing.T
	url  string
	pool *pgxpool.Pool
	*clock
}

// linked is a pool of its own to the same database, over l.
func (f *fixture) linked(l *link) *pgxpool.Pool {
	f.Helper()
	cfg, err := pgxpool.ParseConfig(f.url)
	require.NoError(f, err)
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if l.down.Load() {
			return nil, syscall.ECONNREFUSED
		}
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &linkConn{Conn: c, link: l}, nil
	}
	pool, err := pgxpool.NewWithConfig(f.Context(), cfg)
	require.NoError(f, err)
	f.Cleanup(pool.Close)
	return pool
}

// open starts a recorder that flushes only when the test calls tick.
func (f *fixture) open(pool *pgxpool.Pool, tweak ...func(*options)) *Recorder {
	f.Helper()
	o := options{now: f.now, every: time.Hour, keys: maxKeys, writeIn: time.Minute, closeIn: time.Minute}
	for _, set := range tweak {
		set(&o)
	}
	r := open(pool, o)
	f.Cleanup(r.Close)
	return r
}

func (f *fixture) exec(sql string, args ...any) {
	f.Helper()
	_, err := f.pool.Exec(f.Context(), sql, args...)
	require.NoError(f, err)
}

// empty removes what the cases before left.
func (f *fixture) empty() {
	f.Helper()
	f.exec(`TRUNCATE ohs_core.hosted_events, ohs_core.hosted_counters, ohs_core.hosted_runs, ohs_core.hosted_gaps,
		ohs_core.hosted_live_syncs, ohs_core.hosted_live_sync_notes, ohs_core.hosted_live_sync_search`)
}

func (f *fixture) tenant() uuid.UUID {
	f.Helper()
	var id uuid.UUID
	require.NoError(f, f.pool.QueryRow(f.Context(),
		`INSERT INTO ohs_core.tenants (name) VALUES ('synthetic') RETURNING id`).Scan(&id))
	return id
}

// all reads the rows of sql in the order it gives them.
func all[T any](f *fixture, sql string, args ...any) []T {
	f.Helper()
	rows, err := f.pool.Query(f.Context(), sql, args...)
	require.NoError(f, err)
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[T])
	require.NoError(f, err)
	return got
}

type event struct {
	ID     uuid.UUID
	Tenant uuid.UUID
	At     time.Time
}

func (f *fixture) events() []event {
	f.Helper()
	got := all[event](f, `SELECT event_id, tenant_id, occurred_at FROM ohs_core.hosted_events ORDER BY occurred_at, tenant_id`)
	for i := range got {
		got[i].At = got[i].At.UTC()
	}
	return got
}

// counted is the value of one counter over every tenant and day given.
func (f *fixture) counted(tenant uuid.UUID, dimension string) (n int64) {
	f.Helper()
	require.NoError(f, f.pool.QueryRow(f.Context(), `SELECT coalesce(sum(value), 0)::bigint FROM ohs_core.hosted_counters
		WHERE tenant_id = $1 AND operation = 'samples_read' AND dimension = $2`, tenant, dimension).Scan(&n))
	return n
}

type gapRow struct {
	Run           uuid.UUID
	From, Through time.Time
	Reason        string
	Dropped       *int64
}

func (f *fixture) gaps() []gapRow {
	f.Helper()
	got := all[gapRow](f, `SELECT run_id, gap_from, gap_through, reason, dropped FROM ohs_core.hosted_gaps ORDER BY id`)
	for i := range got {
		got[i].From, got[i].Through = got[i].From.UTC(), got[i].Through.UTC()
	}
	return got
}

type runRow struct {
	ID               uuid.UUID
	Seq              int64
	Started, Through time.Time
	Closed           *time.Time
}

func (f *fixture) runs() []runRow {
	f.Helper()
	got := all[runRow](f, `SELECT run_id, flush_seq, started_at, flushed_through, closed_at FROM ohs_core.hosted_runs ORDER BY started_at, run_id`)
	for i := range got {
		got[i].Started, got[i].Through = got[i].Started.UTC(), got[i].Through.UTC()
	}
	return got
}

// read is one complete read of a project that found records.
func (f *fixture) read(r *Recorder, tenant uuid.UUID) {
	r.ObserveRead(tenant, f.now(), 200, true, true, true)
}

// refuse is one request without a valid credential.
func (f *fixture) refuse(r *Recorder) {
	r.ObserveRead(uuid.Nil, f.now(), 401, false, false, false)
}

// TestRecorder runs every case on one database, emptied in between.
func TestRecorder(t *testing.T) {
	url := db.TestDB(t)
	pool, err := db.Open(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	for _, c := range []struct {
		name string
		run  func(*fixture)
	}{
		{"disabled writes nothing", testDisabled},
		{"counts and first reads", testCounts},
		{"first read is stable across flushes and runs", testStableEvent},
		{"a late observation counts from the last flush", testClamp},
		{"anonymous burst evicts nothing", testBurst},
		{"outage loses nothing", testOutage},
		{"outage of every process loses nothing", testSharedOutage},
		{"a commit whose answer was lost counts once", testLostAnswer},
		{"abandoned run", testAbandoned},
		{"cut off run", testCutOff},
		{"drops over the bound", testDrops},
		{"graceful close", testClose},
		{"close is bounded", testCloseBounded},
		{"start without the tables", testLateStart},
		{"commits the database lost", testLostCommits},
		{"processes paused together", testPaused},
		{"expiry", testExpiry},
		{"a failing expiry holds up nothing", testFailingExpiry},
		{"deleted tenant", testDeletedTenant},
		{"flushes on its interval", testInterval},
		{"logs state changes and counts only", testLogs},
		{"nothing changes before the watermark", testWatermark},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fixture{T: t, url: url, pool: pool, clock: &clock{t: morning}}
			f.empty()
			c.run(f)
		})
	}
}

func testDisabled(f *fixture) {
	r := New(f.pool, false)
	require.Nil(f, r)
	f.read(r, f.tenant())
	require.Zero(f, r.Dropped())
	r.Close()
	require.Empty(f, f.events())
	require.Empty(f, f.runs())
	require.Empty(f, f.gaps())
}

func testCounts(f *fixture) {
	a, b := f.tenant(), f.tenant()
	r := f.open(f.pool)
	// 01:00 at +02:00 is 23:00 UTC of the day before.
	f.t = time.Date(2026, 12, 20, 22, 30, 0, 0, time.UTC)
	east := time.Date(2026, 12, 21, 1, 0, 0, 0, time.FixedZone("east", 7200))
	r.ObserveRead(a, east, 200, true, true, true)
	r.ObserveRead(a, east.Add(2*time.Hour), 200, true, true, false) // 01:00 UTC, the day after
	r.ObserveRead(b, east, 200, false, true, false)                 // did not reach the client
	r.ObserveRead(b, east, 429, false, true, false)
	r.ObserveRead(b, east, 500, false, true, false)
	r.ObserveRead(b, east, 200, true, false, true) // not a project key: no project, no result
	r.ObserveRead(uuid.Nil, east, 401, false, false, false)
	r.ObserveRead(uuid.Nil, east, 0, false, false, false) // no response at all
	r.tick(f.Context())

	type counter struct {
		Day       time.Time
		Tenant    uuid.UUID
		Metric    string
		Dimension string
		Value     int64
	}
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	require.ElementsMatch(f, []counter{
		{day, a, "api_requests", "2xx", 1},
		{day, a, "api_sample_results", "nonempty", 1},
		{day.AddDate(0, 0, 1), a, "api_requests", "2xx", 1},
		{day.AddDate(0, 0, 1), a, "api_sample_results", "empty", 1},
		{day, b, "api_requests", "2xx", 1},
		{day, b, "api_requests", "4xx", 1},
		{day, b, "api_requests", "5xx", 1},
		{day, uuid.Nil, "api_requests", "2xx", 1},
		{day, uuid.Nil, "api_requests", "4xx", 1},
	}, all[counter](f, `SELECT day, tenant_id, metric, dimension, value FROM ohs_core.hosted_counters WHERE operation = 'samples_read'`))
	events := f.events()
	require.Len(f, events, 2)
	require.Equal(f, []time.Time{east.UTC(), east.Add(2 * time.Hour).UTC()}, []time.Time{events[0].At, events[1].At})
	require.Equal(f, []uuid.UUID{a, a}, []uuid.UUID{events[0].Tenant, events[1].Tenant})
}

func testStableEvent(f *fixture) {
	id := f.tenant()
	first, second := f.open(f.pool), f.open(f.pool)
	f.step(time.Minute)
	f.read(second, id)
	early := f.now()
	f.step(time.Second)
	f.read(first, id)
	first.tick(f.Context()) // the later read is stored first
	before := f.events()
	require.Len(f, before, 1)
	require.Equal(f, uuid.Version(4), before[0].ID.Version())
	require.Equal(f, early.Add(time.Second), before[0].At)

	second.tick(f.Context())
	want := []event{{ID: before[0].ID, Tenant: id, At: early}}
	require.Equal(f, want, f.events(), "the earliest time wins, under the same id")
	f.step(time.Second)
	f.read(first, id)
	first.tick(f.Context())
	first.Close()
	third := f.open(f.pool)
	f.read(third, id)
	third.tick(f.Context())
	require.Equal(f, want, f.events())
	require.EqualValues(f, 4, f.counted(id, "2xx"))
	require.EqualValues(f, 4, f.counted(id, "nonempty"))
}

// What a reader took for complete stays complete: an observation that
// arrives after a flush never lands before it.
func testClamp(f *fixture) {
	id := f.tenant()
	r := f.open(f.pool)
	f.step(time.Minute)
	r.tick(f.Context())
	through := f.runs()[0].Through
	require.Equal(f, f.now(), through)
	r.ObserveRead(id, through.Add(-time.Second), 200, true, true, true)
	r.tick(f.Context())
	require.Equal(f, through, f.events()[0].At)

	// A clock set back does not take the promise back.
	f.step(-time.Hour)
	r.tick(f.Context())
	require.Equal(f, through, f.runs()[0].Through)
}

func testBurst(f *fixture) {
	id := f.tenant()
	r := f.open(f.pool)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range 500 {
				f.refuse(r)
			}
		})
	}
	f.read(r, id)
	wg.Wait()
	r.tick(f.Context())
	require.Len(f, f.events(), 1)
	require.EqualValues(f, 5000, f.counted(uuid.Nil, "4xx"))
	require.EqualValues(f, 1, f.counted(id, "2xx"))
	require.Empty(f, f.gaps())
	require.Zero(f, r.Dropped())
}

func testOutage(f *fixture) {
	id := f.tenant()
	var l link
	r := f.open(f.linked(&l))
	f.read(r, id)
	first := f.now()
	l.down.Store(true)
	for range 3 {
		f.step(flushEvery)
		r.tick(f.Context())
		f.read(r, id)
		f.refuse(r)
	}
	require.Empty(f, f.events())
	l.down.Store(false)
	r.tick(f.Context())
	require.Equal(f, first, f.events()[0].At)
	require.EqualValues(f, 4, f.counted(id, "2xx"))
	require.EqualValues(f, 3, f.counted(uuid.Nil, "4xx"))
	require.Equal(f, f.now(), f.runs()[0].Through, "caught up in one tick")
	r.tick(f.Context())
	require.EqualValues(f, 4, f.counted(id, "2xx"))
	require.Empty(f, f.gaps())
	require.Zero(f, r.Dropped())
}

// The database is away from every process for longer than a run may stay
// silent: whoever comes back first must not take the others for dead.
func testSharedOutage(f *fixture) {
	id := f.tenant()
	var l link
	first, second := f.open(f.linked(&l)), f.open(f.linked(&l))
	f.read(first, id)
	f.read(second, id)
	l.down.Store(true)
	first.tick(f.Context())
	second.tick(f.Context())
	f.step(2 * abandonAfter)
	first.tick(f.Context())
	second.tick(f.Context())
	l.down.Store(false)
	third := f.open(f.pool) // a process that starts at that moment
	for range 2 {
		f.step(flushEvery)
		first.tick(f.Context())
		third.tick(f.Context())
	}
	second.tick(f.Context())
	require.EqualValues(f, 2, f.counted(id, "2xx"))
	require.Empty(f, f.gaps())
	require.Len(f, f.runs(), 3)
}

func testLostAnswer(f *fixture) {
	id := f.tenant()
	var l link
	r := f.open(f.linked(&l))
	f.read(r, id)
	l.loseCommit.Store(true)
	f.step(flushEvery)
	r.tick(f.Context())
	require.False(f, l.loseCommit.Load(), "the commit went out")
	require.NotNil(f, r.batch, "the recorder does not know that it was stored")
	require.EqualValues(f, 1, f.counted(id, "2xx"), "and yet it was")
	f.step(flushEvery)
	f.read(r, id)
	r.tick(f.Context())
	require.EqualValues(f, 2, f.counted(id, "2xx"), "one from each batch")
	require.EqualValues(f, 2, f.counted(id, "nonempty"))
	require.Empty(f, f.gaps())

	// The same for the last flush of a run.
	l.loseCommit.Store(true)
	f.read(r, id)
	r.Close()
	require.EqualValues(f, 3, f.counted(id, "2xx"))
	require.NotNil(f, f.runs()[0].Closed)
	require.Empty(f, f.gaps())
}

func testAbandoned(f *fixture) {
	const dead = 20
	f.exec(`INSERT INTO ohs_core.hosted_runs (run_id, started_at, flush_seq, flushed_through)
		SELECT gen_random_uuid(), $1::timestamptz, 5, $1::timestamptz + interval '1 minute' FROM generate_series(1, $2)`, morning, dead)
	first, second := f.open(f.pool), f.open(f.pool)
	live := func() {
		f.step(time.Minute)
		first.tick(f.Context())
		second.tick(f.Context())
	}
	live()
	live()
	live() // silent for exactly 2 minutes
	require.Empty(f, f.gaps())
	f.step(time.Second)
	var wg sync.WaitGroup
	wg.Go(func() { first.tick(f.Context()) })
	wg.Go(func() { second.tick(f.Context()) })
	wg.Wait()
	gaps := f.gaps()
	require.Len(f, gaps, dead)
	seen := map[uuid.UUID]bool{}
	for _, g := range gaps {
		require.False(f, seen[g.Run], "one gap for each run")
		seen[g.Run] = true
		require.Equal(f, gapRow{Run: g.Run, From: morning.Add(time.Minute), Through: f.now(), Reason: "abandoned"}, g)
	}
	open := 0
	for _, r := range f.runs() {
		if r.Closed == nil {
			open++
			require.False(f, seen[r.ID])
		} else {
			require.Equal(f, f.now(), r.Closed.UTC())
		}
	}
	require.Equal(f, 2, open)
	live()
	require.Len(f, f.gaps(), dead)

	// The same with the other process held in the middle of its flush: this
	// one neither waits for it nor closes the run again.
	f.exec(`INSERT INTO ohs_core.hosted_runs (run_id, started_at, flushed_through) VALUES (gen_random_uuid(), $1, $1)`, morning)
	tx, err := f.pool.Begin(f.Context())
	require.NoError(f, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(f.Context())) }()
	require.NoError(f, closeAbandoned(f.Context(), tx, f.now()))
	done := make(chan struct{})
	go func() { defer close(done); second.tick(f.Context()) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		_ = tx.Commit(f.Context())
		<-done
	}
	_ = tx.Commit(f.Context())
	live()
	require.Len(f, f.gaps(), dead+1)
}

func testCutOff(f *fixture) {
	id, other := f.tenant(), f.tenant()
	var l link
	lost, live := f.open(f.linked(&l)), f.open(f.pool)
	run := f.runs()[0].ID
	if run != lost.run.id {
		run = f.runs()[1].ID
	}
	f.step(time.Minute)
	f.read(lost, id)
	lost.tick(f.Context())
	live.tick(f.Context())
	published := f.events()
	through := f.now()

	l.down.Store(true)
	f.read(lost, other)
	lost.tick(f.Context()) // in the batch it keeps
	f.read(lost, other)
	f.refuse(lost)
	for range 3 {
		f.step(time.Minute)
		live.tick(f.Context())
	}
	closed := f.now()
	require.Equal(f, []gapRow{{Run: run, From: through, Through: closed, Reason: "abandoned"}}, f.gaps())

	f.step(time.Minute)
	l.down.Store(false)
	lost.tick(f.Context())
	require.Equal(f, []gapRow{
		{Run: run, From: through, Through: closed, Reason: "abandoned"},
		{Run: run, From: through, Through: f.now(), Reason: "cut_off", Dropped: new(int64(3))},
	}, f.gaps())
	require.EqualValues(f, 3, lost.Dropped())
	require.Equal(f, published, f.events(), "what was published did not move")
	require.Zero(f, f.counted(other, "2xx"))
	// Sent again because the answer was lost, the new run and the gap are
	// written once.
	lost.run.registered = false
	require.NoError(f, lost.register(f.Context()))
	require.Len(f, f.gaps(), 2)
	require.Len(f, f.runs(), 3)

	// It goes on under a new run, from now.
	resumed := f.now()
	f.read(lost, other)
	f.read(lost, id)
	f.step(time.Second)
	lost.tick(f.Context())
	require.EqualValues(f, 1, f.counted(other, "2xx"))
	require.Equal(f, resumed, f.events()[1].At)
	require.Equal(f, published[0], f.events()[0])
	runs := f.runs()
	require.Len(f, runs, 3)
	require.Equal(f, resumed, runs[2].Started)
	require.Nil(f, runs[2].Closed)
	lost.Close()
	live.Close()
	require.Len(f, f.gaps(), 2)
}

// A failover or a restore brings the database back to an earlier commit: what
// was written since is gone, and the run must say so.
func testLostCommits(f *fixture) {
	id := f.tenant()
	r := f.open(f.pool)
	started := f.now()
	f.step(time.Minute)
	f.read(r, id)
	r.tick(f.Context())
	run := f.runs()[0]
	for range 2 {
		f.step(time.Minute)
		f.read(r, id)
		r.tick(f.Context())
	}
	f.exec(`UPDATE ohs_core.hosted_runs SET flush_seq = $2, flushed_through = $3 WHERE run_id = $1`, run.ID, run.Seq, run.Through)
	f.exec(`UPDATE ohs_core.hosted_counters SET value = 1`)
	f.step(time.Minute)
	f.read(r, id)
	r.tick(f.Context())
	want := []gapRow{{Run: run.ID, From: run.Through, Through: f.now(), Reason: "cut_off"}}
	require.Equal(f, want, f.gaps(), "nobody knows how many")
	require.EqualValues(f, 1, f.counted(id, "2xx"))
	f.read(r, id)
	f.step(time.Second)
	r.tick(f.Context())
	require.EqualValues(f, 2, f.counted(id, "2xx"), "it goes on under a new run")
	require.Equal(f, want, f.gaps())

	// The same when the run itself is gone.
	f.empty()
	f.step(time.Minute)
	r.tick(f.Context())
	require.Len(f, f.gaps(), 1)
	require.Equal(f, started.Add(4*time.Minute), f.gaps()[0].From, "from the start of the run")
	require.Equal(f, f.now(), f.gaps()[0].Through)
}

// A sleeping laptop or a frozen host pauses every process, and no flush fails:
// the first to wake must not take the others for dead.
func testPaused(f *fixture) {
	id := f.tenant()
	f.exec(`INSERT INTO ohs_core.hosted_runs (run_id, started_at, flushed_through) VALUES (gen_random_uuid(), $1, $1)`, morning)
	first := f.open(f.pool)
	f.step(flushEvery)
	second := f.open(f.pool)
	f.read(first, id)
	f.read(second, id)
	// second flushed last, exactly as long ago as a run may stay silent.
	f.step(abandonAfter)
	second.tick(f.Context())
	first.tick(f.Context())
	require.Empty(f, f.gaps())
	f.step(10 * abandonAfter)
	first.tick(f.Context())
	second.tick(f.Context())
	require.Empty(f, f.gaps())
	require.EqualValues(f, 2, f.counted(id, "2xx"))
	// The run that is really gone is closed once they are settled again.
	f.step(settleAfter)
	first.tick(f.Context())
	require.Len(f, f.gaps(), 1)
	require.Equal(f, morning, f.gaps()[0].From)
}

func testDrops(f *fixture) {
	a, b := f.tenant(), f.tenant()
	r := f.open(f.pool, func(o *options) { o.keys = 4 })
	f.step(time.Minute)
	r.tick(f.Context())
	from := f.now()
	f.step(time.Second)
	f.refuse(r)
	f.read(r, a) // two counters and one first read: full
	f.read(r, b) // no room
	f.read(r, b)
	f.read(r, a) // existing keys go on
	f.refuse(r)
	require.EqualValues(f, 2, r.Dropped())
	r.tick(f.Context())
	require.EqualValues(f, 2, f.counted(a, "2xx"))
	require.EqualValues(f, 2, f.counted(uuid.Nil, "4xx"))
	require.Zero(f, f.counted(b, "2xx"))
	want := []gapRow{{Run: f.runs()[0].ID, From: from, Through: f.now(), Reason: "dropped", Dropped: new(int64(2))}}
	require.Equal(f, want, f.gaps())

	// Written, the keys make room again, and a flush without a loss leaves
	// no gap.
	f.read(r, b)
	r.tick(f.Context())
	require.EqualValues(f, 1, f.counted(b, "2xx"))
	require.Equal(f, want, f.gaps())

	// A batch that waits for the database holds its keys too.
	var l link
	kept := f.open(f.linked(&l), func(o *options) { o.keys = 4 })
	l.down.Store(true)
	f.read(kept, a)
	kept.tick(f.Context())
	f.read(kept, b)
	require.EqualValues(f, 1, kept.Dropped())
	l.down.Store(false)
}

func testClose(f *fixture) {
	id := f.tenant()
	r := f.open(f.pool)
	f.read(r, id)
	f.step(time.Second)
	r.Close()
	r.Close()
	runs := f.runs()
	require.Len(f, runs, 1)
	require.NotNil(f, runs[0].Closed)
	require.Equal(f, []time.Time{f.now(), f.now()}, []time.Time{runs[0].Through, runs[0].Closed.UTC()})
	require.EqualValues(f, 1, f.counted(id, "2xx"))
	f.read(r, id)
	require.EqualValues(f, 1, r.Dropped(), "after the last flush there is nothing to wait for")

	f.step(2 * abandonAfter)
	next := f.open(f.pool)
	f.step(settleAfter)
	next.tick(f.Context())
	require.Empty(f, f.gaps(), "a restart leaves no gap")
	require.Len(f, f.runs(), 2)
}

func testCloseBounded(f *fixture) {
	id := f.tenant()
	var l link
	r := f.open(f.linked(&l), func(o *options) { o.closeIn = 50 * time.Millisecond })
	f.read(r, id)
	l.down.Store(true)
	started := time.Now()
	r.Close()
	require.Less(f, time.Since(started), 30*time.Second)
	require.Nil(f, f.runs()[0].Closed)

	// The loss shows as the gap of an abandoned run.
	f.step(2 * abandonAfter)
	next := f.open(f.pool)
	f.step(settleAfter)
	next.tick(f.Context())
	require.Equal(f, []gapRow{{Run: f.runs()[0].ID, From: morning, Through: f.now(), Reason: "abandoned"}}, f.gaps())
}

func testLateStart(f *fixture) {
	id := f.tenant()
	f.exec(`ALTER TABLE ohs_core.hosted_runs RENAME TO unavailable`)
	r := f.open(f.pool)
	f.read(r, id)
	f.step(24 * time.Hour)
	f.read(r, id)
	f.refuse(r)
	r.tick(f.Context())
	f.exec(`ALTER TABLE ohs_core.unavailable RENAME TO hosted_runs`)
	r.tick(f.Context())
	// Nothing was lost, and nothing lands before the run was there to
	// answer for it.
	require.Equal(f, []time.Time{f.now()}, []time.Time{f.events()[0].At})
	require.Len(f, f.events(), 1)
	require.EqualValues(f, 2, f.counted(id, "2xx"))
	require.EqualValues(f, 1, f.counted(uuid.Nil, "4xx"))
	require.Empty(f, f.gaps())
	require.Zero(f, r.Dropped())
}

func testExpiry(f *fixture) {
	id := f.tenant()
	// One row of each kind a day, over the last ten.
	seed := func() {
		f.exec(`INSERT INTO ohs_core.hosted_events (tenant_id, kind, day, occurred_at, acknowledged_at)
			SELECT $1, 'api_read_succeeded', (t AT TIME ZONE 'UTC')::date, t, t FROM generate_series($2::timestamptz - interval '9 days', $2, '1 day') t ON CONFLICT DO NOTHING`, id, f.now())
		f.exec(`INSERT INTO ohs_core.hosted_counters (day, tenant_id, metric, operation, dimension, value)
			SELECT (t AT TIME ZONE 'UTC')::date, $1, 'api_requests', 'samples_read', '2xx', 1 FROM generate_series($2::timestamptz - interval '9 days', $2, '1 day') t
			ON CONFLICT DO NOTHING`, id, f.now())
		f.exec(`INSERT INTO ohs_core.hosted_gaps (run_id, gap_from, gap_through, reason)
			SELECT gen_random_uuid(), t, t, 'abandoned' FROM generate_series($1::timestamptz - interval '9 days', $1, '1 day') t`, f.now())
		f.exec(`INSERT INTO ohs_core.hosted_runs (run_id, started_at, flushed_through, closed_at)
			SELECT gen_random_uuid(), t, t, t FROM generate_series($1::timestamptz - interval '9 days', $1, '1 day') t`, f.now())
	}
	oldest := func(rows, runs time.Time) {
		f.Helper()
		type days struct{ Events, Counters, Gaps, Runs time.Time }
		got := all[days](f, `SELECT (SELECT min(day) FROM ohs_core.hosted_events), (SELECT min(day) FROM ohs_core.hosted_counters),
			(SELECT min(gap_through AT TIME ZONE 'UTC')::date FROM ohs_core.hosted_gaps),
			(SELECT min(closed_at AT TIME ZONE 'UTC')::date FROM ohs_core.hosted_runs)`)
		require.Equal(f, []days{{rows, rows, rows, runs}}, got)
	}
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	seed()
	r := f.open(f.pool)
	// Of the runs that ended before that, the last one stays: without it
	// nobody could tell from when to when nothing ran.
	oldest(day.AddDate(0, 0, -7), day.AddDate(0, 0, -8))
	// Once a day: not on every flush, again after midnight.
	seed()
	r.tick(f.Context())
	oldest(day.AddDate(0, 0, -9), day.AddDate(0, 0, -9))
	f.step(day.AddDate(0, 0, 1).Sub(f.now()))
	r.tick(f.Context())
	oldest(day.AddDate(0, 0, -6), day.AddDate(0, 0, -7))
}

// An expiry the database refuses is told once, apart from the flushes, and
// the run goes on closing the dead ones.
func testFailingExpiry(f *fixture) {
	id := f.tenant()
	f.exec(`INSERT INTO ohs_core.hosted_counters (day, tenant_id, metric, operation, dimension, value)
		VALUES ('2026-12-01', $1, 'api_requests', 'samples_read', '2xx', 1)`, id)
	f.exec(`INSERT INTO ohs_core.hosted_runs (run_id, started_at, flushed_through) VALUES (gen_random_uuid(), $1, $1)`, morning.Add(-time.Second))
	lines := f.logged()
	// This function of PostgreSQL's own refuses to run for a DELETE.
	f.exec(`CREATE TRIGGER refuse BEFORE DELETE ON ohs_core.hosted_counters FOR EACH ROW EXECUTE FUNCTION suppress_redundant_updates_trigger()`)
	r := f.open(f.pool)
	for range 5 {
		f.step(time.Minute)
		f.read(r, id)
		r.tick(f.Context())
	}
	told := lines()
	require.Len(f, told, 1)
	require.Contains(f, told[0], "level=WARN")
	require.Contains(f, told[0], "old rows")
	require.EqualValues(f, 6, f.counted(id, "2xx"), "the flushes go through")
	require.Equal(f, []string{"abandoned"}, []string{f.gaps()[0].Reason})
	require.Equal(f, f.now(), f.runs()[1].Through)
	f.exec(`DROP TRIGGER refuse ON ohs_core.hosted_counters`)
	r.tick(f.Context())
	r.tick(f.Context())
	told = lines()
	require.Len(f, told, 1)
	require.Contains(f, told[0], "level=INFO")
	require.EqualValues(f, 5, f.counted(id, "2xx"))
}

func testDeletedTenant(f *fixture) {
	gone, going, stays := f.tenant(), f.tenant(), f.tenant()
	r := f.open(f.pool)
	f.read(r, gone)
	f.read(r, going)
	f.read(r, stays)
	f.exec(`DELETE FROM ohs_core.tenants WHERE id = $1`, gone)
	tx, err := f.pool.Begin(f.Context())
	require.NoError(f, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(f.Context())) }()
	_, err = tx.Exec(f.Context(), `DELETE FROM ohs_core.tenants WHERE id = $1`, going)
	require.NoError(f, err)

	done := make(chan struct{})
	go func() { defer close(done); r.tick(f.Context()) }()
	require.Eventually(f, func() bool {
		var waiting bool
		return f.pool.QueryRow(f.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting) == nil && waiting
	}, 30*time.Second, 5*time.Millisecond, "the flush waits for the deletion")
	require.NoError(f, tx.Commit(f.Context()))
	<-done
	require.Nil(f, r.batch, "the flush went through")
	events := f.events()
	require.Len(f, events, 1)
	require.Equal(f, stays, events[0].Tenant)
	for _, id := range []uuid.UUID{gone, going, stays} {
		require.EqualValues(f, 1, f.counted(id, "2xx"), "the total of the day stays")
	}

	// Deleted later, its event goes and its counters stay.
	f.exec(`DELETE FROM ohs_core.tenants WHERE id = $1`, stays)
	require.Empty(f, f.events())
	require.EqualValues(f, 1, f.counted(stays, "2xx"))
	require.Empty(f, f.gaps())
}

func testInterval(f *fixture) {
	id := f.tenant()
	r := f.open(f.pool, func(o *options) { o.every = 2 * time.Millisecond })
	f.read(r, id)
	require.Eventually(f, func() bool { return f.counted(id, "2xx") == 1 }, 30*time.Second, 5*time.Millisecond)
	// Idle, it still says that it is there.
	f.step(time.Minute)
	require.Eventually(f, func() bool { return f.runs()[0].Through.Equal(f.now()) }, 30*time.Second, 5*time.Millisecond)

	// Reads that come in while it flushes count once each.
	before := f.runs()[0].Seq
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 500 {
				f.read(r, id)
				time.Sleep(50 * time.Microsecond)
			}
		})
	}
	wg.Wait()
	r.Close()
	require.EqualValues(f, 2001, f.counted(id, "2xx"))
	require.EqualValues(f, 2001, f.counted(id, "nonempty"))
	require.Greater(f, f.runs()[0].Seq, before+2, "over several flushes")
	require.Empty(f, f.gaps())
}

// logged captures the log. Each call of what it returns gives the lines since
// the last one.
func (f *fixture) logged() func() []string {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	f.Cleanup(func() { slog.SetDefault(prev) })
	return func() []string {
		got := strings.Split(strings.TrimSpace(buf.String()), "\n")
		buf.Reset()
		return got
	}
}

func testLogs(f *fixture) {
	lines := f.logged()
	id := f.tenant()
	var l link
	r := f.open(f.linked(&l), func(o *options) { o.keys = 1 })
	r.tick(f.Context())
	require.Equal(f, []string{""}, lines())
	l.down.Store(true)
	for range 3 {
		r.tick(f.Context())
	}
	failing := lines()
	require.Len(f, failing, 1, "told once")
	require.Contains(f, failing[0], "level=WARN")
	f.read(r, id)
	f.read(r, id)
	r.tick(f.Context())
	r.tick(f.Context())
	dropped := lines()
	require.Len(f, dropped, 1)
	require.Contains(f, dropped[0], "level=WARN")
	require.Contains(f, dropped[0], "dropped=2")
	l.down.Store(false)
	r.tick(f.Context())
	r.tick(f.Context())
	recovered := lines()
	require.Len(f, recovered, 1)
	require.Contains(f, recovered[0], "level=INFO")

	// Counts only.
	cfg := f.pool.Config().ConnConfig
	for _, line := range append(append(failing, dropped...), recovered...) {
		for _, secret := range []string{id.String(), r.run.id.String(), cfg.Host, cfg.Database, "user=" + cfg.User, "://"} {
			require.NotContains(f, line, secret)
		}
	}
}

// A reader in another process takes the smallest flushed_through of the open
// runs as complete, never going back. No event earlier than that appears or
// moves afterwards, whatever starts, flushes and stops meanwhile.
func testWatermark(f *fixture) {
	type row struct{ ID uuid.UUID }
	tenants := all[row](f, `INSERT INTO ohs_core.tenants (name) SELECT 'synthetic' FROM generate_series(1, 400) RETURNING id`)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for range 12 {
				r := open(f.pool, options{now: time.Now, every: time.Millisecond, keys: maxKeys, writeIn: time.Minute, closeIn: time.Minute})
				for range 40 {
					r.ObserveRead(tenants[rand.IntN(len(tenants))].ID, time.Now(), 200, true, true, true)
					time.Sleep(100 * time.Microsecond)
				}
				r.Close()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	type snapshot struct {
		through time.Time
		events  []event
	}
	before := func(events []event, through time.Time) (out []event) {
		for _, e := range events {
			if e.At.Before(through) {
				out = append(out, e)
			}
		}
		return out
	}
	var (
		taken   []snapshot
		through time.Time
	)
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		var w *time.Time
		require.NoError(f, f.pool.QueryRow(f.Context(), `SELECT coalesce(min(flushed_through) FILTER (WHERE closed_at IS NULL),
			max(flushed_through)) FROM ohs_core.hosted_runs`).Scan(&w))
		if w != nil {
			through = later(through, w.UTC())
			taken = append(taken, snapshot{through, before(f.events(), through)})
		}
	}
	final := f.events()
	require.NotEmpty(f, final)
	partial := 0
	for _, s := range taken {
		require.Equal(f, before(final, s.through), s.events, s.through)
		if len(s.events) > 0 && len(s.events) < len(final) {
			partial++
		}
	}
	require.NotZero(f, partial, "the reader looked while events came in")
	require.Empty(f, f.gaps())
}
