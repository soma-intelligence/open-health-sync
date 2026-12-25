// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/twin"
)

// A day in progress is forecast from its night and its hours so far, and
// nothing that comes later is read.
func TestTwinReadsTheDayInProgress(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "twin")
	require.NoError(t, err)

	for _, zone := range []string{"Europe/Paris", "Asia/Kolkata"} { // hours of UTC, and half hours
		t.Run(zone, func(t *testing.T) {
			loc, err := time.LoadLocation(zone)
			require.NoError(t, err)
			u, err := store.CreateUser(ctx, tn.ID, uuid.NewString())
			require.NoError(t, err)
			hour := func(back int, h float64) time.Time {
				return time.Date(2026, 3, 12-back, int(h), int(math.Round(60*(h-math.Floor(h)))), 0, 0, loc)
			}
			var b pgx.Batch
			sample := func(provider, quantity string, v float64, from, to time.Time) {
				b.Queue(`INSERT INTO ohs_data.quantity_samples
					(tenant_id, user_id, provider, source_slug, quantity_type, value, unit, start_date, end_date, content_hash)
					VALUES ($1, $2, $3, $3, $4, $5, 'x', $6, $7, $8)`, tn.ID, u.ID, provider, quantity, v, from, to, uuid.NewString())
			}
			for back := range 41 {
				var total float64
				for h := 8; h < 20; h++ {
					v := float64(500 + 10*((h+back)%5))
					if back == 0 && h >= 15 {
						v = 9000 // still to come: a record with a wrong clock
					}
					if total += v; back != 3 {
						sample("fitbit", "step_count", v, hour(back, float64(h)), hour(back, float64(h)+1))
					}
				}
				switch back {
				case 3: // a day told as one record
					sample("fitbit", "step_count", total, hour(back, 0), hour(back, 23))
				case 5: // a day whose hours are not all there
					total *= 2
				}
				b.Queue(`INSERT INTO ohs_data.daily_summaries
					(tenant_id, user_id, provider, summary_date, step_count, resting_hr, content_hash)
					VALUES ($1, $2, 'fitbit', $3, $4, $5, $6)`, tn.ID, u.ID, hour(back, 0).Format(time.DateOnly), int(total), 58+back%3, uuid.NewString())
			}
			// The first day with minutes of activity, after forty with steps alone.
			sample("garmin", "moderate_activity_time", 30, hour(0, 0), hour(0, 23))
			sample("garmin", "vigorous_activity_time", 12, hour(0, 0), hour(0, 23))
			require.NoError(t, pool.SendBatch(ctx, &b).Close())

			q := TwinQuery{Now: hour(0, 15.5), Location: loc}
			frame, err := twinDays(ctx, pool, tn.ID, u.ID, q)
			require.NoError(t, err)
			require.Len(t, frame.days, twinDaysBack)
			assert.Equal(t, "2026-03-12", frame.today.Format(time.DateOnly))
			assert.InDelta(t, 58, frame.days[twinDaysBack-1][twin.RestingHeartRate], 0)
			assert.InDelta(t, 59, frame.days[twinDaysBack-2][twin.RestingHeartRate], 0)
			assert.InDelta(t, 42, frame.days[twinDaysBack-1][twin.ActiveMinutes], 0)
			assert.False(t, math.IsNaN(frame.days[twinDaysBack-2][twin.StepCount]))
			assert.True(t, math.IsNaN(frame.days[twinDaysBack-2][twin.ActiveMinutes]), "unknown before the first day that has them")

			so, at, err := frame.soFar(ctx, pool, tn.ID, u.ID, q, "step_count")
			require.NoError(t, err)
			assert.InDelta(t, 15.5, so.At, 1e-9, "the last record says until when: here one that is not over")
			assert.True(t, q.Now.Equal(at))
			assert.InDelta(t, 520.0, so.Day[14], 30)
			assert.True(t, math.IsNaN(so.Day[3]))
			require.Len(t, so.Past, twin.TodayBack-2, "two days do not tell their hours")
			same := 0
			for _, p := range so.Past {
				if p.SameWeekday {
					same++
				}
			}
			assert.Equal(t, 4, same)

			// The same without the record in progress: the steps stop at 15:00, and
			// go on being known as long as the same provider sends a heart rate.
			_, err = pool.Exec(ctx, `DELETE FROM ohs_data.quantity_samples WHERE user_id = $1 AND start_date >= $2`, u.ID, hour(0, 15))
			require.NoError(t, err)
			so, at, err = frame.soFar(ctx, pool, tn.ID, u.ID, q, "step_count")
			require.NoError(t, err)
			assert.InDelta(t, 15, so.At, 1e-9)
			assert.True(t, hour(0, 15).Equal(at))
			assert.InDelta(t, 7*520, so.Value("step_count"), 7*20)
			b = pgx.Batch{}
			sample("oura", "heart_rate", 70, hour(0, 15.25), hour(0, 15.25))
			require.NoError(t, pool.SendBatch(ctx, &b).Close())
			so, _, err = frame.soFar(ctx, pool, tn.ID, u.ID, q, "step_count")
			require.NoError(t, err)
			assert.InDelta(t, 15, so.At, 1e-9, "another provider says nothing of the steps")
			_, err = pool.Exec(ctx, `DELETE FROM ohs_data.quantity_samples WHERE user_id = $1 AND provider = 'oura'`, u.ID)
			require.NoError(t, err)

			b = pgx.Batch{}
			for back := range 31 {
				for h := range 24 {
					if back > 0 || h < 15 {
						sample("fitbit", "heart_rate", 60+float64(h%12), hour(back, float64(h)+0.4), hour(back, float64(h)+0.4))
					}
				}
			}
			sample("fitbit", "heart_rate", 90, hour(0, 15.4), hour(0, 15.4))
			require.NoError(t, pool.SendBatch(ctx, &b).Close())
			so, _, err = frame.soFar(ctx, pool, tn.ID, u.ID, q, "step_count")
			require.NoError(t, err)
			assert.InDelta(t, 15.4, so.At, 1e-9)

			frame, err = twinDays(ctx, pool, tn.ID, u.ID, q)
			require.NoError(t, err)
			so, _, err = frame.soFar(ctx, pool, tn.ID, u.ID, q, "heart_rate_mean")
			require.NoError(t, err)
			assert.InDelta(t, 15.4, so.At, 1e-9)
			assert.Len(t, so.Past, twin.TodayBack)
			assert.InDelta(t, 71, so.Day[11], 0)
			assert.InDelta(t, (65.5*12+61*3+0.4*90)/15.4, so.Value("heart_rate_mean"), 1e-9)

			got, err := TwinDailyForecast(ctx, pool, tn.ID, u.ID, q)
			require.NoError(t, err)
			assert.Equal(t, "2026-03-11", got.LastDay)
			hours, err := twin.Today()
			require.NoError(t, err)
			for _, m := range got.Metrics {
				want := "2026-03-12"
				if m.Metric == "resting_heart_rate" {
					want = "2026-03-13" // last night's is on record
				}
				assert.Equal(t, want, m.Days[0].Date, m.Metric)
				assert.Equal(t, hours.Reads(m.Metric), m.SoFar != nil, m.Metric)
				if m.Metric == "step_count" && m.SoFar != nil {
					assert.InDelta(t, 7*520, m.SoFar.Value, 7*20)
					assert.InDelta(t, 12*520, m.Days[0].Median, 1200)
				}
			}
		})
	}
}

// The twin takes the HRV of a day from the daily summaries: from a row the server derived beside the provider's own,
// and from a day that has a derived row alone.
func TestTwinReadsADerivedHRVDay(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "twin")
	require.NoError(t, err)
	u, err := store.CreateUser(ctx, tn.ID, "derived")
	require.NoError(t, err)
	summary := func(date string, steps, resting, hrv any, derived bool) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO ohs_data.daily_summaries
			(tenant_id, user_id, provider, summary_date, step_count, resting_hr, hrv_avg_ms, derived, content_hash, metadata)
			VALUES ($1, $2, 'fitbit', $3, $4, $5, $6, $7, $8, jsonb_build_object('derived', $7::boolean))`,
			tn.ID, u.ID, date, steps, resting, hrv, derived, uuid.NewString())
		require.NoError(t, err)
	}
	summary("2026-03-10", 9000, 58, nil, false)
	summary("2026-03-10", nil, nil, 41.5, true)
	summary("2026-03-11", nil, nil, 43.0, true)
	frame, err := twinDays(ctx, pool, tn.ID, u.ID, TwinQuery{Now: time.Date(2026, 3, 12, 9, 0, 0, 0, time.UTC), Location: time.UTC})
	require.NoError(t, err)
	day := func(back int) twin.Day { return frame.days[twinDaysBack-1-back] }
	assert.InDelta(t, 41.5, day(2)[twin.HRV], 0)
	assert.InDelta(t, 9000, day(2)[twin.StepCount], 0)
	assert.InDelta(t, 58, day(2)[twin.RestingHeartRate], 0)
	assert.InDelta(t, 43, day(1)[twin.HRV], 0)
	assert.True(t, math.IsNaN(day(0)[twin.HRV]))
}

// The minutes of activity of a day are the watch's, then the phone's where the watch has none.
func TestTwinAddsTheMinutesOfADay(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		write("apple_health", &model.MapResult{QuantitySamples: []model.QuantitySample{
			appleSample(t, "apple_exercise_time", "min", statsWatch, "2026-05-04 10:00", "2026-05-04 10:30", 30),
			appleSample(t, "apple_exercise_time", "min", statsPhone, "2026-05-04 10:10", "2026-05-04 10:20", 10),
			appleSample(t, "apple_exercise_time", "min", statsPhone, "2026-05-04 16:00", "2026-05-04 16:25", 25)}})
		q := TwinQuery{Now: localTime(t, "2026-05-05 09:00")}
		ctx, err := q.begin(ctx, f.pool, f.tenant, user)
		require.NoError(t, err)
		require.Equal(t, statsHome, q.Location.String())
		frame, err := twinDays(ctx, f.pool, f.tenant, user, q)
		require.NoError(t, err)
		assert.InDelta(t, 55, frame.days[twinDaysBack-2][twin.ActiveMinutes], 0)
	})
}
