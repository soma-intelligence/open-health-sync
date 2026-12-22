// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package hostedmetrics

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
)

// forwarder is a fixture whose pool is a login role with the three grants the
// docs tell an operator to give, and nothing else.
func (f *fixture) forwarder() *fixture {
	f.Helper()
	role, password := "synthetic_"+uuid.NewString()[:8], uuid.NewString()
	name := pgx.Identifier{role}.Sanitize()
	f.exec(fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, name, password))
	f.Cleanup(func() {
		// The role belongs to the server, not to the database of the test.
		_, err := f.pool.Exec(context.Background(), fmt.Sprintf(`DROP OWNED BY %s; DROP ROLE %s`, name, name))
		require.NoError(f, err)
	})
	docs, err := os.ReadFile("../../docs/observability.md")
	require.NoError(f, err)
	grants := regexp.MustCompile(`(?m)^GRANT (.*) TO hosted_forwarder;$`).FindAllStringSubmatch(string(docs), -1)
	require.Len(f, grants, 3)
	for _, grant := range grants {
		f.exec(fmt.Sprintf(`GRANT %s TO %s`, grant[1], name))
	}
	cfg, err := pgxpool.ParseConfig(f.url)
	require.NoError(f, err)
	cfg.ConnConfig.User, cfg.ConnConfig.Password = role, password
	pool, err := pgxpool.NewWithConfig(f.Context(), cfg)
	require.NoError(f, err)
	f.Cleanup(pool.Close)
	return &fixture{T: f.T, url: f.url, pool: pool, clock: f.clock}
}

type stateRow struct{ Watermark, Since *time.Time }

func (f *fixture) state() (watermark, since *time.Time) {
	f.Helper()
	got := all[stateRow](f, `SELECT watermark, collecting_since FROM ohs_hosted.state`)
	require.Len(f, got, 1, "always one row")
	return got[0].Watermark, got[0].Since
}

func (f *fixture) watermark() time.Time {
	f.Helper()
	w, _ := f.state()
	require.NotNil(f, w)
	return w.UTC()
}

type eventRow struct {
	ID, Tenant uuid.UUID
	Name       string
	At         time.Time
}

func (f *fixture) forwarded() []eventRow {
	f.Helper()
	got := all[eventRow](f, `SELECT event_id, tenant_id, name, occurred_at FROM ohs_hosted.events ORDER BY occurred_at, tenant_id`)
	for i := range got {
		got[i].At = got[i].At.UTC()
	}
	return got
}

type lostRow struct {
	From, Through time.Time
	Reason        string
}

func (f *fixture) lost() []lostRow {
	f.Helper()
	got := all[lostRow](f, `SELECT gap_from, gap_through, reason FROM ohs_hosted.gaps ORDER BY gap_from, gap_through, reason`)
	for i := range got {
		got[i].From, got[i].Through = got[i].From.UTC(), got[i].Through.UTC()
	}
	return got
}

func (f *fixture) acknowledge(ids ...uuid.UUID) (n int) {
	f.Helper()
	require.NoError(f, f.pool.QueryRow(f.Context(), `SELECT ohs_hosted.acknowledge($1)`, ids).Scan(&n))
	return n
}

// ran writes a run that is over.
func (f *fixture) ran(from, through time.Time) {
	f.Helper()
	f.exec(`INSERT INTO ohs_core.hosted_runs (run_id, started_at, flushed_through, closed_at) VALUES (gen_random_uuid(), $1, $2, $2)`, from, through)
}

// TestProjection reads ohs_hosted as a forwarder does, through a role with
// the three grants.
func TestProjection(t *testing.T) {
	url := db.TestDB(t)
	pool, err := db.Open(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := &fixture{T: t, url: url, pool: pool, clock: &clock{t: morning}}
	reader := f.forwarder()
	for _, c := range []struct {
		name string
		run  func(f, reader *fixture)
	}{
		{"three grants and nothing else", testGrants},
		{"watermark", testProjectedState},
		{"events", testProjectedEvents},
		{"counters", testProjectedCounters},
		{"gaps", testProjectedGaps},
		{"time covered by no run", testNoRun},
		{"acknowledged events expire in silence, the others leave a gap", testExpiredEvents},
		{"a long stop", testLongStop},
	} {
		t.Run(c.name, func(t *testing.T) {
			tick := &clock{t: morning}
			f := &fixture{T: t, url: url, pool: pool, clock: tick}
			f.empty()
			c.run(f, &fixture{T: t, url: url, pool: reader.pool, clock: tick})
		})
	}
}

func testGrants(f, reader *fixture) {
	refused := func(sql string, args ...any) {
		f.Helper()
		_, err := reader.pool.Exec(f.Context(), sql, args...)
		var pgErr *pgconn.PgError
		require.True(f, errors.As(err, &pgErr), "%s: %v", sql, err)
		require.Equal(f, "42501", pgErr.Code, "%s: %v", sql, err)
	}
	type name struct{ Name string }
	type relation struct{ Schema, Name string }
	// Every table and view of the instance but the four, whatever its schema:
	// TimescaleDB keeps the samples in _timescaledb_internal, where everybody
	// may look, also once they are compressed. What the extensions brought
	// with them is theirs to grant.
	f.exec(`INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, start_date, content_hash, external_id)
		SELECT gen_random_uuid(), gen_random_uuid(), 'synthetic', 'steps', $1::timestamptz - n * interval '1 year', 'synthetic', 'synthetic' FROM generate_series(1, 2) n`, morning)
	f.exec(`SELECT compress_chunk((SELECT min(c::text) FROM show_chunks('ohs_data.quantity_samples') c)::regclass)`)
	seen := map[string]int{}
	for _, r := range all[relation](f, `SELECT n.nspname::text, c.relname::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f') AND n.nspname NOT IN ('ohs_hosted', 'pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_t%'
			AND NOT EXISTS (SELECT FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')`) {
		seen[r.Schema]++
		if r.Schema == "_timescaledb_internal" && strings.Contains(r.Name, "compress") {
			seen["compressed samples"]++
		}
		refused(`SELECT FROM ` + pgx.Identifier{r.Schema, r.Name}.Sanitize() + ` LIMIT 0`)
	}
	require.Greater(f, seen["ohs_core"], 20)
	for _, some := range []string{"ohs_sync", "ohs_data", "public", "_timescaledb_internal", "compressed samples"} {
		require.Positive(f, seen[some], some)
	}
	require.Empty(f, all[name](f, `SELECT nspname::text FROM pg_namespace WHERE has_schema_privilege($1, oid, 'CREATE')`, reader.pool.Config().ConnConfig.User))
	require.Empty(f, all[name](f, `SELECT nspname::text FROM pg_namespace WHERE nspname LIKE 'ohs%' AND nspname <> 'ohs_hosted'
		AND (has_schema_privilege($1, oid, 'USAGE') OR has_schema_privilege($1, oid, 'CREATE'))`, reader.pool.Config().ConnConfig.User))
	refused(`UPDATE ohs_core.hosted_events SET acknowledged_at = now()`)
	refused(`DELETE FROM ohs_hosted.counters`)
	refused(`UPDATE ohs_hosted.counters SET value = 1`)
	refused(`ALTER VIEW ohs_hosted.gaps RENAME TO mine`)
	refused(`CREATE TABLE ohs_hosted.mine ()`)
	refused(`CREATE OR REPLACE FUNCTION ohs_hosted.acknowledge(event_ids uuid[]) RETURNS integer LANGUAGE sql AS 'SELECT 1'`)

	// A relation of its own does not stand in for one the function names.
	id := f.tenant()
	r := f.open(f.pool)
	f.read(r, id)
	f.step(2 * time.Minute)
	r.tick(f.Context())
	tx, err := reader.pool.Begin(f.Context())
	require.NoError(f, err)
	defer func() { _ = tx.Rollback(f.Context()) }()
	_, err = tx.Exec(f.Context(), `CREATE TEMPORARY TABLE hosted_events (event_id uuid, acknowledged_at timestamptz) ON COMMIT DROP;
		SET LOCAL search_path = pg_temp, public`)
	require.NoError(f, err)
	var n int
	require.NoError(f, tx.QueryRow(f.Context(), `SELECT ohs_hosted.acknowledge(array_agg(event_id)) FROM ohs_hosted.events`).Scan(&n))
	require.Equal(f, 1, n)
}

func testProjectedState(f, reader *fixture) {
	w, since := reader.state()
	require.Nil(f, w)
	require.Nil(f, since)

	first := f.open(f.pool)
	w, since = reader.state()
	require.Equal(f, morning.Add(-time.Minute), w.UTC(), "less the margin for clocks apart")
	require.Equal(f, morning, since.UTC())
	f.step(time.Minute)
	second := f.open(f.pool)
	f.step(30*time.Second + 1700*time.Microsecond)
	first.tick(f.Context())
	require.Equal(f, morning, reader.watermark(), "the slowest open run decides")
	second.tick(f.Context())
	require.Equal(f, morning.Add(30*time.Second+time.Millisecond), reader.watermark(), "in whole milliseconds, never later")

	// With no run open it stays where the last one stopped.
	second.Close()
	f.step(time.Minute)
	first.Close()
	stopped := f.now().Add(-time.Minute).Truncate(time.Millisecond)
	require.Equal(f, stopped, reader.watermark())
	f.step(time.Hour)
	require.Equal(f, stopped, reader.watermark())
	_, since = reader.state()
	require.Equal(f, morning, since.UTC())
}

func testProjectedEvents(f, reader *fixture) {
	a, b := f.tenant(), f.tenant()
	first, second := f.open(f.pool), f.open(f.pool)
	f.step(time.Second)
	early := f.now()
	f.read(second, a) // not flushed yet
	f.step(time.Second)
	f.read(first, a)
	f.step(time.Minute)
	first.tick(f.Context())
	require.Len(f, f.events(), 1)
	require.Empty(f, reader.forwarded(), "an earlier read may still come")
	second.tick(f.Context())
	events := reader.forwarded()
	require.Equal(f, []eventRow{{ID: events[0].ID, Tenant: a, Name: "api_read_succeeded", At: early}}, events)
	require.Equal(f, uuid.Version(4), events[0].ID.Version())
	// The watermark is not included: an event at that instant waits.
	f.read(first, b)
	at := f.now()
	f.step(time.Minute)
	first.tick(f.Context())
	second.tick(f.Context())
	require.Equal(f, at, reader.watermark())
	require.Equal(f, events, reader.forwarded())
	f.step(time.Millisecond)
	first.tick(f.Context())
	second.tick(f.Context())
	require.Len(f, reader.forwarded(), 2)
	require.Equal(f, events[0], reader.forwarded()[0])

	// Marked once, whatever else is in the list.
	require.Zero(f, reader.acknowledge())
	require.Zero(f, reader.acknowledge(uuid.New()))
	require.Equal(f, 1, reader.acknowledge(events[0].ID, events[0].ID, uuid.New()))
	require.Zero(f, reader.acknowledge(events[0].ID))
	left := reader.forwarded()
	require.Len(f, left, 1)
	require.Equal(f, b, left[0].Tenant)
	// More reads of that day do not bring it back.
	f.read(first, a)
	f.step(2 * time.Minute)
	second.tick(f.Context())
	first.tick(f.Context())
	require.Equal(f, left, reader.forwarded())
	require.Equal(f, 1, reader.acknowledge(left[0].ID))
	require.Empty(f, reader.forwarded())
	require.Len(f, f.events(), 2, "kept until they expire")
}

func testProjectedCounters(f, reader *fixture) {
	id := f.tenant()
	r := f.open(f.pool)
	f.read(r, id)
	r.ObserveRead(id, f.now(), 304, false, true, false)
	r.ObserveRead(id, f.now(), 503, false, true, false)
	r.ObserveRead(id, f.now(), 200, true, true, false)
	f.refuse(r)
	r.tick(f.Context())
	type row struct {
		Day        time.Time
		Tenant     uuid.UUID
		Metric     string
		Dimensions string
		Value      int64
	}
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	want := []row{
		{day, id, "api_requests", `{"operation": "samples_read", "response_class": "2xx"}`, 2},
		{day, id, "api_requests", `{"operation": "samples_read", "response_class": "3xx"}`, 1},
		{day, id, "api_requests", `{"operation": "samples_read", "response_class": "5xx"}`, 1},
		{day, id, "api_sample_results", `{"result": "empty"}`, 1},
		{day, id, "api_sample_results", `{"result": "nonempty"}`, 1},
		{day, uuid.Nil, "api_requests", `{"operation": "samples_read", "response_class": "4xx"}`, 1},
	}
	require.ElementsMatch(f, want, all[row](reader, `SELECT day, tenant_id, metric, dimensions::text, value FROM ohs_hosted.counters`))
	f.read(r, id)
	r.tick(f.Context())
	want[0].Value, want[4].Value = 3, 2
	require.ElementsMatch(f, want, all[row](reader, `SELECT day, tenant_id, metric, dimensions::text, value FROM ohs_hosted.counters`))
}

// What a run lost shows with its reason, and the instant it ends at is inside:
// a gap ends before gap_through.
func testProjectedGaps(f, reader *fixture) {
	a, b := f.tenant(), f.tenant()
	const edge = time.Millisecond
	var l link
	lost := f.open(f.linked(&l))
	live := f.open(f.pool, func(o *options) { o.keys = 3 })
	require.Empty(f, reader.lost())

	f.read(live, a)
	f.read(live, b)
	f.step(time.Minute)
	live.tick(f.Context())
	dropped := lostRow{morning, f.now().Add(edge), "dropped"}
	require.Equal(f, []lostRow{dropped}, reader.lost())

	l.down.Store(true)
	lost.tick(f.Context())
	for range 2 {
		f.step(time.Minute)
		live.tick(f.Context())
	}
	abandoned := lostRow{morning, f.now().Add(edge), "abandoned"}
	require.Equal(f, []lostRow{dropped, abandoned}, reader.lost())
	require.Equal(f, f.now().Add(-time.Minute), reader.watermark(), "a dead run holds up nothing")

	f.step(time.Minute + 1500*time.Microsecond)
	l.down.Store(false)
	lost.tick(f.Context())
	require.Equal(f, []lostRow{dropped, abandoned, {morning, morning.Add(4*time.Minute + 2*edge), "cut_off"}}, reader.lost())
}

func testNoRun(f, reader *fixture) {
	at := func(d time.Duration) time.Time { return morning.Add(d) }
	// Two runs side by side, a third that ends inside them, a restart within
	// the allowance: covered.
	f.ran(at(0), at(10*time.Minute))
	f.ran(at(time.Minute), at(2*time.Minute))
	f.ran(at(9*time.Minute), at(12*time.Minute))
	f.ran(at(13*time.Minute), at(14*time.Minute))
	require.Empty(f, reader.lost())
	// One microsecond more is a gap, from the last flush to the next start.
	f.ran(at(15*time.Minute+time.Microsecond), at(16*time.Minute))
	first := lostRow{at(14 * time.Minute), at(15*time.Minute + time.Millisecond), "no_run"}
	require.Equal(f, []lostRow{first}, reader.lost())
	// The end is not known before something runs again.
	f.step(time.Hour)
	require.Equal(f, []lostRow{first}, reader.lost())
	f.open(f.pool)
	require.Equal(f, []lostRow{first, {at(16 * time.Minute), at(time.Hour + time.Millisecond), "no_run"}}, reader.lost())
	require.Equal(f, at(59*time.Minute), reader.watermark())
}

func testExpiredEvents(f, reader *fixture) {
	sent, waits, later := f.tenant(), f.tenant(), f.tenant()
	r := f.open(f.pool)
	day := func() {
		f.step(24 * time.Hour)
		r.tick(f.Context())
	}
	f.step(time.Hour)
	f.read(r, sent)
	from := f.now()
	f.read(r, waits)
	f.step(time.Hour)
	f.read(r, later)
	through := f.now()
	day()
	for _, e := range reader.forwarded() {
		if e.Tenant == sent {
			require.Equal(f, 1, reader.acknowledge(e.ID))
		}
	}
	for range 6 {
		day()
	}
	require.Len(f, f.events(), 3, "seven whole days, acknowledged or not")
	require.Len(f, reader.forwarded(), 2)
	require.Empty(f, reader.lost())
	day()
	require.Empty(f, f.events())
	expired := []lostRow{{from, through.Add(time.Millisecond), "expired"}}
	require.Equal(f, expired, reader.lost(), "one for the pass")
	require.EqualValues(f, 2, *f.gaps()[0].Dropped)

	// Nobody reads: one more for each day that has any, and each goes after
	// seven more days.
	for range 20 {
		f.read(r, waits)
		f.read(r, later)
		day()
	}
	require.Len(f, reader.lost(), 7)

	// Acknowledged, they leave nothing.
	f.empty()
	quiet := f.open(f.pool)
	f.read(quiet, sent)
	f.step(2 * time.Minute)
	quiet.tick(f.Context())
	require.Equal(f, 1, reader.acknowledge(reader.forwarded()[0].ID))
	f.step(9 * 24 * time.Hour)
	quiet.tick(f.Context())
	require.Empty(f, f.events())
	require.Empty(f, reader.lost())
}

// Nothing ran for longer than anything is kept: the reader that comes back
// must still see from when to when.
func testLongStop(f, reader *fixture) {
	r := f.open(f.pool)
	f.step(time.Hour)
	r.Close()
	stopped := f.now()
	f.step(30 * 24 * time.Hour)
	again := f.open(f.pool)
	want := []lostRow{{stopped, f.now().Add(time.Millisecond), "no_run"}}
	require.Equal(f, want, reader.lost())
	for range 7 {
		f.step(24 * time.Hour)
		again.tick(f.Context())
		require.Equal(f, want, reader.lost())
	}
	f.step(24 * time.Hour)
	again.tick(f.Context())
	require.Empty(f, reader.lost())
	require.Len(f, f.runs(), 1)
}
