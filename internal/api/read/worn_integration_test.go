// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// eachWornUser runs check under the clear and the sealed user of a stats fixture, each with write to store
// records as the ETL does.
func eachWornUser(t *testing.T, at time.Time, check func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write func(provider string, mr *model.MapResult))) {
	t.Helper()
	f := newStatsFixture(t, [2]time.Time{at, at.Add(time.Hour)})
	for name, user := range map[string]uuid.UUID{"clear": f.clear, "sealed": f.sealed} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var v *vault.Vault
			if user == f.sealed {
				v, ctx = f.v, WithVault(ctx, f.v)
			}
			check(t, ctx, f, user, func(provider string, mr *model.MapResult) {
				_, err := etl.WriteSynthetic(context.Background(), f.pool, v, f.tenant, user, provider, mr)
				require.NoError(t, err)
			})
		})
	}
}

// A ring says what it is by its device type, not by its name: it counts the steps before the phone whose
// name comes first.
func TestRingRanksBeforeThePhone(t *testing.T) {
	at := time.Date(2026, 5, 4, 9, 0, 0, 0, time.UTC)
	eachWornUser(t, at, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write func(string, *model.MapResult)) {
		steps := func(app, device string, v float64) model.QuantitySample {
			s := model.QuantitySample{Provider: "health_connect", SourceSlug: "samsung_health", SourceName: app, SourceBundleID: app,
				QuantityType: model.QTStepCount, Value: v, Unit: "count", StartDate: at, EndDate: at.Add(10 * time.Minute),
				Metadata: map[string]any{"device_type": device}}
			s.ContentHash = model.ComputeContentHash(map[string]string{"app": app})
			return s
		}
		write("health_connect", &model.MapResult{QuantitySamples: []model.QuantitySample{
			steps("com.a.phone", "phone", 200), steps("com.b.ring", "ring", 300)}})
		_, err := f.pool.Exec(ctx, `CALL refresh_continuous_aggregate('ohs_data.quantity_hourly', NULL, NULL)`)
		require.NoError(t, err)

		pg, err := Samples(ctx, f.pool, f.tenant, user, Query{Type: model.QTStepCount})
		require.NoError(t, err)
		require.Len(t, pg.Records, 1)
		assert.Equal(t, 300.0, pg.Records[0].Value)

		var swept []float64
		require.NoError(t, EachSample(ctx, f.pool, f.tenant, user, Query{Type: model.QTStepCount}, func(ss []Sample) error {
			for _, s := range ss {
				swept = append(swept, s.Value)
			}
			return nil
		}))
		assert.Equal(t, []float64{300}, swept)

		for zoneName, want := range map[string]float64{"Asia/Kolkata": 300, "UTC": 300} {
			if zoneName == "UTC" && user == f.clear {
				want = 200 // quantity_hourly has its own watch test and no device type (migration 0035)
			}
			// By the hour: a merged day of steps is summed from the merged records.
			for interval, want := range map[string]float64{IntervalHour: want, IntervalDay: 300} {
				st, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: model.QTStepCount, Interval: interval,
					Location: zone(t, zoneName), Start: at, End: at.Add(30 * time.Minute)})
				require.NoError(t, err)
				require.Len(t, st.Buckets, 1)
				assert.Equal(t, want, st.Buckets[0].Sum, "%s, %s", zoneName, interval)
			}
		}
	})
}

// A ring that sends no device type is worn by its source, also on the sealed rows stored before that rule,
// whose column says it is not.
func TestSourceWornByItsSlug(t *testing.T) {
	at := time.Date(2026, 5, 4, 9, 0, 0, 0, time.UTC)
	eachWornUser(t, at, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write func(string, *model.MapResult)) {
		steps := func(provider, slug, name string, v float64) *model.MapResult {
			s := model.QuantitySample{Provider: provider, SourceSlug: slug, SourceName: name, QuantityType: model.QTStepCount, Value: v,
				Unit: "count", StartDate: at, EndDate: at.Add(10 * time.Minute)}
			s.ContentHash = model.ComputeContentHash(map[string]string{"name": name})
			return &model.MapResult{QuantitySamples: []model.QuantitySample{s}}
		}
		// The phone's row in the application of the ring ranks first by its provider's name.
		phone := steps("health_connect", "oura", "phone", 200)
		phone.QuantitySamples[0].Metadata = map[string]any{"device_type": "phone"}
		write("health_connect", phone)
		write("oura", steps("oura", "oura", "Ring", 300))
		_, err := f.pool.Exec(ctx, `CALL refresh_continuous_aggregate('ohs_data.quantity_hourly', NULL, NULL)`)
		require.NoError(t, err)

		check := func(when string) {
			pg, err := Samples(ctx, f.pool, f.tenant, user, Query{Type: model.QTStepCount})
			require.NoError(t, err)
			require.Len(t, pg.Records, 1, when)
			assert.Equal(t, 300.0, pg.Records[0].Value, when)
			for _, interval := range []string{IntervalHour, IntervalDay} {
				st, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: model.QTStepCount, Interval: interval,
					Start: at, End: at.Add(time.Hour)})
				require.NoError(t, err)
				require.Len(t, st.Buckets, 1, when)
				assert.Equal(t, 300.0, st.Buckets[0].Sum, "%s, %s", when, interval)
			}
		}
		check("as written")
		if user == f.sealed {
			_, err := f.pool.Exec(ctx, `UPDATE ohs_data.quantity_samples SET worn = false WHERE tenant_id = $1 AND user_id = $2`, f.tenant, user)
			require.NoError(t, err)
			// The hourly buckets of that time are in TestHourlyBucketFromBeforeTheWornRule (internal/etl).
			pg, err := Samples(ctx, f.pool, f.tenant, user, Query{Type: model.QTStepCount})
			require.NoError(t, err)
			require.Len(t, pg.Records, 1)
			assert.Equal(t, 300.0, pg.Records[0].Value, "stored before the rule")
		}
	})
}

// A workout that a better ranked one hides does not hide a third one, whose time the first does not have.
func TestHiddenWorkoutHidesNoOther(t *testing.T) {
	day := time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC)
	eachWornUser(t, day, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write func(string, *model.MapResult)) {
		order := []string{"polar", "garmin", "strava"}
		for i, span := range [][2]int{{0, 30}, {0, 60}, {31, 60}} {
			w := model.Workout{Provider: order[i], ExternalID: order[i], ActivityType: "running",
				StartDate: day.Add(time.Duration(span[0]) * time.Minute), EndDate: day.Add(time.Duration(span[1]) * time.Minute)}
			w.ContentHash = model.ComputeContentHash(map[string]string{"provider": order[i]})
			write(order[i], &model.MapResult{Workouts: []model.Workout{w}})
		}
		policy := fusion.NewPolicy(fusion.Priorities{fusion.MetricWorkouts: order}, nil)
		for name, q := range map[string]Query{"all": {}, "bounded": {Start: day, End: day.Add(time.Hour)}} {
			q.Policy = &policy
			pg, err := Workouts(ctx, f.pool, f.tenant, user, q)
			require.NoError(t, err)
			var got []string
			for _, w := range pg.Records {
				got = append(got, w.Provider)
			}
			assert.ElementsMatch(t, []string{"polar", "strava"}, got, name)
		}
	})
}

// A night is worn by its source, by the device type it sends, or by the source of the stages it holds, which
// decides alone: a phone's time in bed with the watch's stages is the watch's. Clear and sealed rows agree.
func TestWornNights(t *testing.T) {
	day := time.Date(2026, 5, 4, 22, 0, 0, 0, time.UTC)
	stages := func(source, of string) map[string]any {
		return map[string]any{"sourceName": source, "stages_source": "com.example.stages", "stages_source_name": of}
	}
	eachWornUser(t, day, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write func(string, *model.MapResult)) {
		for i, tc := range []struct {
			provider, slug string
			md             map[string]any
			want           bool
		}{
			{"health_connect", "samsung_health", map[string]any{"device_type": "ring", "sourceName": "com.b.ring"}, true},
			{"health_connect", "garmin", map[string]any{"device_type": "phone", "sourceName": "Watch companion"}, false},
			{"oura", "oura", map[string]any{}, true},
			{"fitbit", "fitbit", map[string]any{}, false},
			{"apple_health", "apple_health", map[string]any{"sourceName": "Lea's Apple Watch"}, true},
			{"apple_health", "apple_health", map[string]any{"sourceName": "iPhone"}, false},
			{"apple_health", "apple_health", stages("iPhone", "Lea's Apple Watch"), true},
			{"apple_health", "apple_health", stages("Lea's Apple Watch", "Dormir"), false},
		} {
			start := day.AddDate(0, 0, i)
			s := model.SleepSession{Provider: tc.provider, SourceSlug: tc.slug, BedtimeStart: start, BedtimeEnd: start.Add(8 * time.Hour),
				Metadata: tc.md, ContentHash: model.ComputeContentHash(map[string]string{"night": start.String()})}
			write(tc.provider, &model.MapResult{SleepSessions: []model.SleepSession{s}})
			var wear int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT `+parentWear("s")+` FROM ohs_data.sleep_sessions s
				WHERE tenant_id = $1 AND user_id = $2 AND bedtime_start = $3`, f.tenant, user, start).Scan(&wear))
			assert.Equal(t, tc.want, wear == 0, "%+v", tc)
		}
	})
}

// Worn reads an opened row and WornSQL a clear one: they give one answer for whatever a record can hold.
func TestWornInGoAndInSQL(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	sql := `SELECT coalesce($2::jsonb->>'device_type', ''), ` + model.WornSQL("$1::text", "$2::jsonb->>'device_type'", "$3::text", "$4::text")
	for _, metadata := range []string{`null`, `{}`, `[]`, `{"device_type": null}`, `{"device_type": ""}`, `{"device_type": "unknown"}`,
		`{"device_type": "Unknown"}`, `{"device_type": "WATCH"}`, `{"device_type": "ring"}`, `{"device_type": "scale"}`,
		`{"device_type": "applewatch"}`, `{"device_type": 3}`, `{"device_type": true}`, `{"device_type": "%"}`, `{"device_type": "rin_"}`} {
		for _, slug := range []string{"oura", "samsung_health"} {
			for _, names := range [][2]*string{{}, {ptr(""), nil}, {ptr("Apple WATCH"), nil}, {nil, ptr("My watch_%")},
				{ptr("%"), ptr("w_tch")}, {ptr("wat"), ptr("ch")}, {ptr("Phone"), ptr("")}} {
				var device string
				var want bool
				require.NoError(t, pool.QueryRow(ctx, sql, slug, metadata, names[0], names[1]).Scan(&device, &want))
				raw := json.RawMessage(metadata)
				what := fmt.Sprintf("%s %s %q %q", metadata, slug, firstText(names[0]), firstText(names[1]))
				assert.Equal(t, device, deviceTypeOf(raw), what)
				assert.Equal(t, want, model.Worn(slug, deviceTypeOf(raw), firstText(names[0]), firstText(names[1])), what)
			}
		}
	}
}
