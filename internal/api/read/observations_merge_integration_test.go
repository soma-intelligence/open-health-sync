// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
)

// sqlObservations is the reference of the merged observation list: the keys
// of every record f keeps in [q.Start, q.End), in order, with the rule
// written in SQL (family.covered), one lookup per record and nothing
// bounding it. The pages of Observations must be this, cut.
func sqlObservations(t testing.TB, db Querier, tenantID, userID uuid.UUID, q Query, f ObservationFilter) []obsKey {
	t.Helper()
	ctx := context.Background()
	p, err := policy(ctx, db, tenantID, userID, q)
	require.NoError(t, err)
	args := []any{customPlan, tenantID, userID}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args)-1)
	}
	mp := bindMerge(p, append(fusion.KnownMetrics(), f.Types...), arg)
	var parts []string
	add := func(k Kind, table, alias, col string, where ...string) {
		where = append(where, alias+".tenant_id = $1", alias+".user_id = $2")
		if !q.Start.IsZero() {
			where = append(where, alias+"."+col+" >= "+arg(q.Start))
		}
		if !q.End.IsZero() {
			where = append(where, alias+"."+col+" < "+arg(q.End))
		}
		parts = append(parts, fmt.Sprintf("SELECT %d, %s.%s, %s.id FROM ohs_data.%s %s WHERE %s",
			k, alias, col, alias, table, alias, strings.Join(where, " AND ")))
	}
	if f.Quantities {
		where := []string{"NOT " + absorbed("q", nil), "NOT " + quantityFamily.covered(mp, "q", "")}
		if f.PanelsOnly {
			where = append(where, paired("q", nil))
		} else if f.Types != nil {
			cond := "q.quantity_type = ANY(" + arg(f.Types) + "::text[])"
			if slices.Contains(f.Types, Diastolic) {
				cond = "(" + cond + " OR " + paired("q", nil) + ")"
			}
			where = append(where, cond)
		}
		add(KindQuantity, "quantity_samples", "q", "start_date", where...)
	}
	if f.Sleep {
		add(KindSleep, "sleep_sessions", "s", "bedtime_start", "NOT "+sleepFamily.covered(mp, "s", fusion.MetricSleep))
	}
	if f.Workouts {
		add(KindWorkout, "workouts", "w", "start_date", "NOT "+workoutFamily.covered(mp, "w", fusion.MetricWorkouts))
	}
	var out []obsKey
	if len(parts) > 0 {
		rows, err := db.Query(ctx, strings.Join(parts, " UNION ALL "), args...)
		require.NoError(t, err)
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (obsKey, error) {
			var k obsKey
			err := r.Scan(&k.kind, &k.t, &k.id)
			k.t = k.t.UTC()
			return k, err
		})
		require.NoError(t, err)
	}
	if f.Daily {
		n, err := q.normalize(false)
		require.NoError(t, err)
		days, err := dailyOwnerKeys(ctx, db, tenantID, userID, n, nil, p, 100000)
		require.NoError(t, err)
		out = append(out, days...)
	}
	slices.SortFunc(out, compareObs)
	return out
}

func compareObs(a, b obsKey) int {
	switch {
	case obsAfter(a, b):
		return 1
	case obsAfter(b, a):
		return -1
	}
	return 0
}

// observationKeys are the keys of a page.
func observationKeys(pg Page[ObservationRecord]) []obsKey {
	out := []obsKey{}
	for _, r := range pg.Records {
		k := obsKey{kind: r.Kind}
		switch r.Kind {
		case KindQuantity:
			k.t, k.id = r.Sample.StartDate, r.Sample.ID
		case KindSleep:
			k.t, k.id = r.Sleep.BedtimeStart, r.Sleep.ID
		case KindWorkout:
			k.t, k.id = r.Workout.StartDate, r.Workout.ID
		case KindDaily:
			k.t, _ = time.Parse(time.DateOnly, r.Daily.Date)
			k.id = r.Daily.ID
		}
		out = append(out, k)
	}
	return out
}

// randomPressure stores blood pressure readings over the days of
// randomSamples, from sources that cover each other: pairs, single halves
// and duplicates of both, some at one time as two sources' readings.
func randomPressure(t testing.TB, pool *pgxpool.Pool, tenantID, userID uuid.UUID, r *rand.Rand, n int) {
	t.Helper()
	b := &pgx.Batch{}
	for range n {
		provider := []string{"withings", "omron", "apple_health"}[r.IntN(3)]
		at := randomT0.Add(time.Duration(r.IntN(2*24*6)) * 10 * time.Minute)
		for _, typ := range []string{Systolic, Diastolic, Systolic, Diastolic} {
			if r.IntN(3) == 0 {
				continue
			}
			b.Queue(`INSERT INTO ohs_data.quantity_samples
				(tenant_id, user_id, provider, source_slug, device_id, quantity_type, value, unit, start_date, content_hash)
				VALUES ($1, $2, $3, $3, 'cuff', $4, 100, 'mmHg', $5, $6)`,
				tenantID, userID, provider, typ, at, uuid.NewString())
		}
	}
	require.NoError(t, pool.SendBatch(context.Background(), b).Close())
}

// randomParents stores nights, workouts and daily summaries of two sources
// over the days of randomSamples, some starting when a sample does.
func randomParents(t testing.TB, pool *pgxpool.Pool, tenantID, userID uuid.UUID, r *rand.Rand) {
	t.Helper()
	b := &pgx.Batch{}
	for d := range 4 {
		day := randomT0.AddDate(0, 0, d)
		for _, provider := range []string{"apple_health", "oura"} {
			bed := day.Add(time.Duration(r.IntN(120)) * time.Minute)
			b.Queue(`INSERT INTO ohs_data.sleep_sessions (tenant_id, user_id, provider, source_slug, bedtime_start, bedtime_end, content_hash)
				VALUES ($1, $2, $3, $3, $4, $5, $6)`, tenantID, userID, provider, bed, bed.Add(7*time.Hour), uuid.NewString())
			run := day.Add(17*time.Hour + time.Duration(r.IntN(40))*time.Minute)
			b.Queue(`INSERT INTO ohs_data.workouts (tenant_id, user_id, provider, source_slug, activity_type, start_date, end_date, content_hash)
				VALUES ($1, $2, $3, $3, 'running', $4, $5, $6)`, tenantID, userID, provider, run, run.Add(time.Hour), uuid.NewString())
			b.Queue(`INSERT INTO ohs_data.daily_summaries (tenant_id, user_id, provider, source_slug, summary_date, step_count, content_hash)
				VALUES ($1, $2, $3, $3, $4, 1000, $5)`, tenantID, userID, provider, day.Format(time.DateOnly), uuid.NewString())
		}
	}
	require.NoError(t, pool.SendBatch(context.Background(), b).Close())
}

// A page of the merged observation list decides its quantity samples in
// memory; the rule written in SQL is the reference. Every page, of every
// kind of filter and bound, from the start and from a cursor on any kind,
// must hold the same records and give the same cursor.
func TestMergedObservationsMatchTheSQLRule(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "observations")
	require.NoError(t, err)

	filters := map[string]ObservationFilter{
		"all":        AllObservations(),
		"quantities": {Quantities: true},
		"one type":   {Quantities: true, Types: []string{"heart_rate"}},
		"types":      {Quantities: true, Types: []string{"step_count", "sleep_analysis", "zz_custom"}},
		"diastolic":  {Quantities: true, Types: []string{Diastolic}},
		"systolic":   {Quantities: true, Types: []string{Systolic}},
		"halves":     {Quantities: true, Types: []string{Diastolic, "heart_rate"}, Sleep: true},
		"panels":     {Quantities: true, PanelsOnly: true},
		"no type":    {Quantities: true, Types: []string{}, Workouts: true, Daily: true},
		"parents":    {Sleep: true, Workouts: true},
	}
	bounds := []Query{
		{},
		{Start: randomT0.Add(2 * time.Hour), End: randomT0.Add(30 * time.Hour)},
		{Start: randomT0.Add(3 * time.Hour)},
		{End: randomT0.Add(26 * time.Hour)},
		{Start: randomT0.Add(-48 * time.Hour), End: randomT0.Add(-24 * time.Hour)},
	}
	covered := 0
	for seed := range uint64(4) {
		u, err := store.CreateUser(ctx, tn.ID, uuid.NewString())
		require.NoError(t, err)
		r := rand.New(rand.NewPCG(seed, 23))
		randomSamples(t, pool, tn.ID, u.ID, r, 200+int(seed)*200, seed%2 == 1)
		randomPressure(t, pool, tn.ID, u.ID, r, 120)
		randomParents(t, pool, tn.ID, u.ID, r)
		if seed >= 2 {
			require.NoError(t, fusion.SavePriorities(ctx, pool, tn.ID, u.ID, fusion.Priorities{
				"heart_rate": {"withings", "garmin"}, Diastolic: {"omron"}, "zz_custom": {"zz_unranked"},
			}))
		}
		if seed == 3 {
			_, err := pool.Exec(ctx, `SELECT compress_chunk(c, if_not_compressed => true) FROM show_chunks('ohs_data.quantity_samples') c`)
			require.NoError(t, err)
		}
		for name, f := range filters {
			for _, q := range bounds {
				every := sqlObservations(t, pool, tn.ID, u.ID, q, f)
				all := q
				all.View, all.Limit = ViewAll, MaxLimit
				if pg, err := Observations(ctx, pool, tn.ID, u.ID, all, f); err == nil && len(pg.Records) > len(every) {
					covered++
				}
				for _, limit := range []int{1 + r.IntN(4), 17 + r.IntN(40), MaxLimit} {
					q.Limit, q.Cursor = limit, ""
					rest := every
					for n := 0; ; n++ {
						if limit < 10 && n%4 == 3 {
							// A cursor in the middle, on a record or not.
							c := obsKey{kind: Kind(1 + r.IntN(7)), id: int64(r.IntN(3000)),
								t: randomT0.Add(time.Duration(r.IntN(4*24*60)) * time.Minute)}
							q.Cursor = encodeObsCursor(c.t, c.kind, c.id)
							rest = every[len(every)-len(slices.DeleteFunc(slices.Clone(every), func(k obsKey) bool { return !obsAfter(k, c) })):]
						}
						if limit < 10 && n == 12 {
							break
						}
						at := fmt.Sprintf("seed %d %s limit %d page %d [%s, %s)", seed, name, limit, n, q.Start, q.End)
						want, cursor := cutPage(rest[:min(len(rest), limit+1)], limit)
						got, err := Observations(ctx, pool, tn.ID, u.ID, q, f)
						require.NoError(t, err, at)
						require.Equal(t, append([]obsKey{}, want...), observationKeys(got), at)
						require.Equal(t, cursor, got.NextCursor, at)
						for _, rec := range got.Records {
							if f.PanelsOnly {
								require.NotNil(t, rec.Partner, at)
							}
						}
						if cursor == "" {
							if limit < 10 {
								continue // on to the cursors in the middle
							}
							break
						}
						rest, q.Cursor = rest[len(want):], cursor
					}
				}
			}
		}
	}
	require.Greater(t, covered, 50, "reads the merge changes")
}

// The number of statements of a merged observation page does not grow with
// the page, a page the samples fill takes one pass, and no statement looks a
// better ranked sample up per sample.
func TestMergedObservationsTakeFewStatements(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	tn, u := denseDay(t, pool)
	for name, f := range map[string]ObservationFilter{
		"all": AllObservations(), "one type": {Quantities: true, Types: []string{"heart_rate"}},
	} {
		for _, limit := range []int{1, 100, MaxLimit} {
			c := &statementsDB{Querier: pool}
			pg, err := Observations(ctx, c, tn, u, Query{Limit: limit}, f)
			require.NoError(t, err)
			require.Len(t, pg.Records, limit)
			require.LessOrEqual(t, len(c.sql), 14, "%s limit %d", name, limit)
			for _, sql := range c.sql {
				require.NotContains(t, sql, "ohs_data.quantity_samples q_cover", "%s limit %d", name, limit)
				require.NotContains(t, sql, "ohs_data.quantity_samples r_cover", "%s limit %d", name, limit)
			}
		}
	}
}

// BenchmarkMergedObservations is a page of the FHIR and Open mHealth reads.
func BenchmarkMergedObservations(b *testing.B) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(b))
	require.NoError(b, err)
	b.Cleanup(pool.Close)
	tn, u := denseDay(b, pool)
	cursor := encodeObsCursor(randomT0.Add(5*24*time.Hour), KindQuantity, 0)
	for _, c := range []struct {
		name string
		f    ObservationFilter
	}{
		{"all", AllObservations()},
		{"heart_rate", ObservationFilter{Quantities: true, Types: []string{"heart_rate"}}},
		{"step_count", ObservationFilter{Quantities: true, Types: []string{"step_count"}}},
	} {
		for _, view := range []View{ViewAll, ViewMerged} {
			for _, limit := range []int{DefaultLimit, MaxLimit} {
				b.Run(fmt.Sprintf("%s/%s/%d", c.name, view, limit), func(b *testing.B) {
					took := make([]time.Duration, 0, b.N)
					for b.Loop() {
						t := time.Now()
						if _, err := Observations(ctx, pool, tn, u, Query{Cursor: cursor, Limit: limit, View: view}, c.f); err != nil {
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
