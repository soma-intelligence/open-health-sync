// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// sqlSamples is the reference of the merged view of quantity samples: the
// page of q with the rule written in SQL (family.covered), one lookup per
// record and nothing bounding it. What Samples, AllSamples and EachSample
// decide in memory must be this, record for record.
func sqlSamples(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[Sample], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[Sample]{}, err
	}
	p, err := policy(ctx, db, tenantID, userID, q)
	if err != nil {
		return Page[Sample]{}, err
	}
	l := list{table: "ohs_data.quantity_samples", timeCol: "start_date", typeCol: "quantity_type", cols: sampleSel.List("")}
	l.where = func(arg func(any) string, q normalized) []string {
		return []string{"NOT " + quantityFamily.covered(bindMerge(p, nil, arg), "r", q.Type)}
	}
	keys := keysFor(ctx, tenantID, userID)
	return runOnce(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (Sample, time.Time, int64, error) {
		var s Sample
		err := sampleSel.Scan(ctx, keys, r, s.dest())
		s.utc()
		return s, s.StartDate, s.ID, err
	})
}

// randomTypes has a metric of every kind of rule: readings with a tolerance,
// cumulative counts that only overlap, daily figures, body measurements, a
// session metric with a minimum share, a metric of no group.
var randomTypes = []string{"heart_rate", "step_count", "resting_heart_rate", "body_mass", "sleep_analysis", "zz_custom",
	"distance_cycling"}

var randomT0 = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)

// randomSamples stores n samples of randomTypes over four days, from sources
// and streams that tie on rank, wear and key in every way, on a minute grid
// so that records touch, coincide and start together. No record lasts longer
// than its metric's span, unless long is set: then one in ten does, up to
// three days.
func randomSamples(t testing.TB, pool *pgxpool.Pool, tenantID, userID uuid.UUID, r *rand.Rand, n int, long bool) {
	t.Helper()
	providers := []struct{ provider, slug string }{
		{"apple_health", "apple_health"}, {"apple_health", "oura"}, {"withings", "withings"},
		{"health_connect", "garmin"}, {"health_connect", ""}, {"activity_files", "zz_unranked"},
	}
	names := []string{"", "Apple Watch", "iPhone", "Ring", "WATCH ultra"}
	bundles := []string{"", "com.apple.health.A", "com.apple.health.B"}
	devices := []string{"", "dev-1", "Dev-2"}
	pick := func(xs []string) *string {
		s := xs[r.IntN(len(xs))]
		if s == "" && r.IntN(2) == 0 {
			return nil
		}
		return &s
	}
	b := &pgx.Batch{}
	for range n {
		typ := randomTypes[r.IntN(len(randomTypes))]
		pv := providers[r.IntN(len(providers))]
		start := randomT0.Add(time.Duration(r.IntN(4*24*60)) * time.Minute)
		if typ == "heart_rate" || r.IntN(3) == 0 {
			start = randomT0.Add(time.Duration(r.IntN(6*60)) * time.Minute) // dense
		}
		var end *time.Time
		span := fusion.RuleFor(typ).MaxSpan
		switch r.IntN(4) {
		case 0:
		case 1:
			end = &start
		default:
			e := start.Add(time.Duration(r.Int64N(int64(span/time.Minute)+1)) * time.Minute)
			end = &e
		}
		if typ == "distance_cycling" {
			// Sparse ten minute blocks, so records that only touch decide.
			start = randomT0.Add(time.Duration(r.IntN(2*24*6)) * 10 * time.Minute)
			e := start.Add(time.Duration(r.IntN(3)) * 10 * time.Minute)
			end = &e
		}
		if long && r.IntN(10) == 0 {
			e := start.Add(span + time.Duration(r.IntN(3*24*60))*time.Minute)
			end = &e
		}
		var slug *string
		if pv.slug != "" {
			slug = &pv.slug
		}
		b.Queue(`INSERT INTO ohs_data.quantity_samples
			(tenant_id, user_id, provider, source_slug, source_name, source_bundle_id, device_id, product_type,
			 quantity_type, value, unit, start_date, end_date, content_hash, metadata)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 1, 'x', $10, $11, $12, jsonb_build_object('n', $13::int))`,
			tenantID, userID, pv.provider, slug, pick(names), pick(bundles), pick(devices), pick(names),
			typ, start, end, uuid.NewString(), r.IntN(1e6))
	}
	require.NoError(t, pool.SendBatch(context.Background(), b).Close())
}

// A page of the merged view is decided in memory; the rule written in SQL is
// the reference. Every page of every type, both ways, with every kind of
// bound and with page sizes that end inside runs of one start time, must
// hold the same records and give the same cursor.
func TestMergedPageMatchesTheSQLRule(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "page")
	require.NoError(t, err)

	pages, dropped := 0, 0
	for seed := range uint64(6) {
		u, err := store.CreateUser(ctx, tn.ID, uuid.NewString())
		require.NoError(t, err)
		r := rand.New(rand.NewPCG(seed, 11))
		long := seed%2 == 1
		randomSamples(t, pool, tn.ID, u.ID, r, 150+int(seed)*150, long)
		if seed%4 >= 2 {
			require.NoError(t, fusion.SavePriorities(ctx, pool, tn.ID, u.ID, fusion.Priorities{
				"heart_rate": {"withings", "garmin"}, "zz_custom": {"zz_unranked"},
			}))
		}
		if seed == 5 {
			_, err := pool.Exec(ctx, `SELECT compress_chunk(c, if_not_compressed => true) FROM show_chunks('ohs_data.quantity_samples') c`)
			require.NoError(t, err)
		}
		bounds := []Query{
			{},
			{Start: randomT0.Add(2 * time.Hour), End: randomT0.Add(30 * time.Hour)},
			{Start: randomT0.Add(3 * time.Hour)},
			{End: randomT0.Add(5 * time.Hour)},
			{Start: randomT0.Add(100 * time.Hour)},
			{Start: randomT0.Add(-48 * time.Hour), End: randomT0.Add(-24 * time.Hour)},
		}
		if seed == 4 {
			// Scores rank a metric outside every group only when read alone.
			p := fusion.NewPolicy(nil, map[string]map[string]float64{"zz_custom": {"withings": 2}, "heart_rate": {"oura": 1}})
			bounds = append(bounds, Query{Policy: &p})
		}
		for _, q := range bounds {
			for _, typ := range append([]string{""}, randomTypes...) {
				for _, order := range []Order{OrderAsc, OrderDesc} {
					for _, limit := range []int{1 + r.IntN(4), 17 + r.IntN(40), MaxLimit} {
						q.Type, q.Order, q.Limit, q.Cursor = typ, order, limit, ""
						// Small pages are read from the start, then from a
						// place in the middle; the others to the end.
						for n := 0; ; n++ {
							if limit < 10 && n == 4 {
								q.Cursor = EncodeCursor(randomT0.Add(time.Duration(r.IntN(3*24*60))*time.Minute), int64(r.IntN(3000)))
							}
							if limit < 10 && n == 8 {
								break
							}
							name := fmt.Sprintf("seed %d %q %s limit %d page %d [%s, %s)", seed, typ, order, limit, n, q.Start, q.End)
							want, err := sqlSamples(ctx, pool, tn.ID, u.ID, q)
							require.NoError(t, err, name)
							got, err := AllSamples(ctx, pool, tn.ID, u.ID, q)
							require.NoError(t, err, name)
							require.Equal(t, ids(want.Records), ids(got.Records), name)
							require.Equal(t, want, got, name)
							pages++
							all := q
							all.View = ViewAll
							if every, err := AllSamples(ctx, pool, tn.ID, u.ID, all); assert.NoError(t, err) && !slices.Equal(ids(every.Records), ids(got.Records)) {
								dropped++
							}
							if want.NextCursor == "" {
								break
							}
							q.Cursor = want.NextCursor
						}
					}
				}
			}
		}
	}
	require.Greater(t, dropped, pages/3, "pages the merge changes")
}

// What a page learnt around its first block holds for the later ones only as
// far as it goes: the records below a block are read when they last until its
// rows, and those of one metric say nothing of another.
func TestMergedPageLearnsAgainForLaterBlocks(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "blocks")
	require.NoError(t, err)
	hour := func(h float64) time.Time { return randomT0.Add(time.Duration(h * float64(time.Hour))) }
	user := func() uuid.UUID {
		u, err := store.CreateUser(ctx, tn.ID, uuid.NewString())
		require.NoError(t, err)
		return u.ID
	}
	// series stores records of length from from until to, one every step.
	series := func(u uuid.UUID, name, typ string, from, to time.Time, step, length time.Duration) {
		_, err := pool.Exec(ctx, `INSERT INTO ohs_data.quantity_samples
			(tenant_id, user_id, provider, source_slug, source_name, quantity_type, value, start_date, end_date, content_hash)
			SELECT $1, $2, 'apple_health', 'apple_health', $3, $4, 1, t, t + $5::interval, gen_random_uuid()::text
			FROM generate_series($6::timestamptz, $7::timestamptz - $8::interval, $8::interval) t`,
			tn.ID, u, name, typ, length, from, to, step)
		require.NoError(t, err)
	}

	t.Run("newest first", func(t *testing.T) {
		// Two records of the watch cover everything the phone counted. The
		// second starts below the blocks that reach its hours, and ends too
		// early to cover a row of the first block.
		u := user()
		series(u, "iPhone", "step_count", hour(8), hour(12), 5*time.Second, 5*time.Second)
		series(u, "Apple Watch", "step_count", hour(8), hour(12), 2*time.Hour, 2*time.Hour)
		pg, err := Samples(ctx, pool, tn.ID, u, Query{Type: "step_count", Order: OrderDesc, Limit: 2})
		require.NoError(t, err)
		require.Len(t, pg.Records, 2)
		for i, start := range []time.Time{hour(10), hour(8)} {
			require.Equal(t, "Apple Watch", *pg.Records[i].SourceName)
			require.Equal(t, start, pg.Records[i].StartDate)
		}
	})

	t.Run("another metric", func(t *testing.T) {
		// Both metrics are covered by a record that starts before the range;
		// the energy comes after the first block.
		u := user()
		series(u, "Apple Watch", "step_count", hour(9), hour(12), 3*time.Hour, 3*time.Hour)
		series(u, "iPhone", "step_count", hour(10), hour(12), time.Minute, time.Minute)
		series(u, "Apple Watch", "active_energy_burned", hour(9.5), hour(12.5), 3*time.Hour, 3*time.Hour)
		series(u, "iPhone", "active_energy_burned", hour(11), hour(12), time.Minute, time.Minute)
		pg, err := AllSamples(ctx, pool, tn.ID, u, Query{Start: hour(10), Limit: 2})
		require.NoError(t, err)
		require.Empty(t, pg.Records)
	})
}

// A record the view leaves out is never opened: one that no longer opens
// must not fail the pages of a better source's records, as it did not when
// SQL left it out. One the view lists fails the read.
func TestMergedPageOpensOnlyWhatItLists(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "sealed")
	require.NoError(t, err)
	u, err := store.CreateUser(ctx, tn.ID, "u")
	require.NoError(t, err)
	insert := func(provider string, start time.Time, sealed []byte) {
		t.Helper()
		var v *float64
		if sealed == nil {
			v = new(float64)
		}
		_, err := pool.Exec(ctx, `INSERT INTO ohs_data.quantity_samples
			(tenant_id, user_id, provider, source_slug, quantity_type, value, start_date, content_hash, sealed, source_key, worn)
			VALUES ($1, $2, $3, $3, 'heart_rate', $4, $5, $6, $7, $8, $9)`,
			tn.ID, u.ID, provider, v, start, uuid.NewString(), sealed, sealed, sealed != nil)
		require.NoError(t, err)
	}
	insert("apple_health", randomT0, nil)
	insert("oura", randomT0.Add(time.Minute), []byte("does not open"))
	for _, order := range []Order{OrderAsc, OrderDesc} {
		pg, err := Samples(ctx, pool, tn.ID, u.ID, Query{Type: "heart_rate", Order: order})
		require.NoError(t, err)
		require.Len(t, pg.Records, 1)
		require.Equal(t, "apple_health", pg.Records[0].Provider)
	}
	insert("oura", randomT0.Add(time.Hour), []byte("does not open"))
	_, err = Samples(ctx, pool, tn.ID, u.ID, Query{Type: "heart_rate"})
	require.ErrorIs(t, err, vault.ErrNoVault)
}

// statementsDB keeps the statements of a read.
type statementsDB struct {
	Querier
	sql []string
}

func (c *statementsDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.sql = append(c.sql, sql)
	return c.Querier.Query(ctx, sql, args...)
}

func (c *statementsDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.sql = append(c.sql, sql)
	return c.Querier.QueryRow(ctx, sql, args...)
}

// The number of statements of a page does not grow with the page or with the
// share of records left out of it, and none looks a better ranked record up
// per record: that is kept for records longer than their metric's span.
func TestMergedPageTakesFewStatements(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	tn, u := denseDay(t, pool)
	for _, typ := range []string{"heart_rate", "step_count"} {
		for _, order := range []Order{OrderAsc, OrderDesc} {
			for _, limit := range []int{1, 100, MaxLimit} {
				c := &statementsDB{Querier: pool}
				pg, err := Samples(ctx, c, tn, u, Query{Type: typ, Order: order, Limit: limit})
				require.NoError(t, err)
				require.NotEmpty(t, pg.Records)
				require.LessOrEqual(t, len(c.sql), 12, "%s %s limit %d", typ, order, limit)
				for _, sql := range c.sql {
					require.NotContains(t, sql, "r_cover", "%s %s limit %d", typ, order, limit)
				}
			}
		}
	}
}

// denseDay stores ten days of a user with three sources: heart rate every
// ten seconds from the watch, every minute from a ring and every five
// minutes from a third, and step counts by the minute from a watch and a
// phone, and by five minutes from the ring.
func denseDay(t testing.TB, pool *pgxpool.Pool) (tenantID, userID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "dense")
	require.NoError(t, err)
	u, err := store.CreateUser(ctx, tn.ID, uuid.NewString())
	require.NoError(t, err)
	for _, s := range []struct {
		provider, name, typ string
		step, length        time.Duration
	}{
		{"apple_health", "Apple Watch", "heart_rate", 10 * time.Second, 0},
		{"oura", "", "heart_rate", time.Minute, 0},
		{"withings", "", "heart_rate", 5 * time.Minute, 0},
		{"apple_health", "Apple Watch", "step_count", time.Minute, time.Minute},
		{"apple_health", "iPhone", "step_count", time.Minute, time.Minute},
		{"oura", "", "step_count", 5 * time.Minute, 5 * time.Minute},
		{"apple_health", "Apple Watch", "active_energy_burned", time.Minute, time.Minute},
	} {
		_, err := pool.Exec(ctx, `INSERT INTO ohs_data.quantity_samples
			(tenant_id, user_id, provider, source_slug, source_name, quantity_type, value, unit, start_date, end_date, content_hash)
			SELECT $1, $2, $3, $3, $4, $5, 1, 'x', t, t + $6::interval, gen_random_uuid()::text
			FROM generate_series($7::timestamptz, $7::timestamptz + interval '10 days', $8::interval) t`,
			tn.ID, u.ID, s.provider, s.name, s.typ, s.length, randomT0, s.step)
		require.NoError(t, err)
	}
	_, err = pool.Exec(ctx, `ANALYZE ohs_data.quantity_samples`)
	require.NoError(t, err)
	return tn.ID, u.ID
}

// BenchmarkMergedPage compares a page of 1,000 merged samples with the page
// of every record and with the rule written in SQL.
func BenchmarkMergedPage(b *testing.B) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(b))
	require.NoError(b, err)
	b.Cleanup(pool.Close)
	tn, u := denseDay(b, pool)
	cursor := EncodeCursor(randomT0.Add(5*24*time.Hour), 0)
	for _, typ := range []string{"heart_rate", "step_count", "active_energy_burned"} {
		for _, order := range []Order{OrderAsc, OrderDesc} {
			q := Query{Type: typ, Order: order, Cursor: cursor, Limit: MaxLimit}
			all := q
			all.View = ViewAll
			for _, c := range []struct {
				name string
				q    Query
				read func(context.Context, Querier, uuid.UUID, uuid.UUID, Query) (Page[Sample], error)
			}{{"all", all, Samples}, {"merged", q, Samples}, {"sql", q, windowedSQLSamples}} {
				b.Run(fmt.Sprintf("%s/%s/%s", typ, order, c.name), func(b *testing.B) {
					took := make([]time.Duration, 0, b.N)
					for b.Loop() {
						t := time.Now()
						if _, err := c.read(ctx, pool, tn, u, c.q); err != nil {
							b.Fatal(err)
						}
						took = append(took, time.Since(t))
					}
					slices.Sort(took)
					b.ReportMetric(float64(took[len(took)/2].Microseconds())/1000, "p50-ms")
					b.ReportMetric(float64(took[len(took)*95/100].Microseconds())/1000, "p95-ms")
				})
			}
		}
	}
}

// windowedSQLSamples is sqlSamples with the lookups bounded by the windows
// the lists of the other tables use.
func windowedSQLSamples(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[Sample], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[Sample]{}, err
	}
	l := list{table: "ohs_data.quantity_samples", timeCol: "start_date", typeCol: "quantity_type", cols: sampleSel.List("")}
	if err := mergeWhere(ctx, db, tenantID, userID, n, &l, quantityFamily); err != nil {
		return Page[Sample]{}, err
	}
	keys := keysFor(ctx, tenantID, userID)
	return run(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (Sample, time.Time, int64, error) {
		var s Sample
		err := sampleSel.Scan(ctx, keys, r, s.dest())
		s.utc()
		return s, s.StartDate, s.ID, err
	})
}
