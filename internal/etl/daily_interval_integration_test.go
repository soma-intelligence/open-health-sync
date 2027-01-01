// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

func typedBetween(qt, unit, from, to string, v float64, src, tz string) string {
	return line(map[string]any{"id": qt + from + src, "type": qt, "value": v, "unit": unit, "start": from, "end": to, "source": src, "tz": tz})
}

func intervalSteps(from, to string, v float64, src, tz string) string {
	return typedBetween(model.QTStepCountIntraday, "count", from, to, v, src, tz)
}

func TestDerivedDayFromIntradayRecords(t *testing.T) {
	e := newEnv(t)
	e.register("fitbit", quantityMap)
	rec := func(qt string, v float64, unit, from, to string) string {
		return typedBetween(qt, unit, from, to, v, "fitbit", "Europe/Paris")
	}
	e.process(e.upload(e.tenant, e.user, "fitbit", "steps",
		rec("step_count_intraday", 800, "count", "2026-05-10T07:00:00Z", "2026-05-10T07:15:00Z"),
		rec("step_count_intraday", 700, "count", "2026-05-10T07:15:00Z", "2026-05-10T07:30:00Z"),
		rec("active_energy_burned_intraday", 45.5, "kcal", "2026-05-10T07:00:00Z", "2026-05-10T07:15:00Z"),
		rec("distance_walking_running_intraday", 1100, "m", "2026-05-10T07:00:00Z", "2026-05-10T07:15:00Z")))
	assert.Equal(t, []daySteps{{"2026-05-10", 1500}}, e.dailySteps("fitbit"))
	var kcal, metres float64
	require.NoError(t, e.read().QueryRow(context.Background(), `SELECT active_kcal, distance_m FROM ohs_data.daily_summaries
		WHERE tenant_id = $1 AND user_id = $2`, e.tenant, e.user).Scan(&kcal, &metres))
	assert.Equal(t, 45.5, kcal)
	assert.Equal(t, 1100.0, metres)

	// The provider's own total of the day wins, and is not added.
	e.process(e.upload(e.tenant, e.user, "fitbit", "steps",
		rec("step_count", 1650, "count", "2026-05-09T22:00:00Z", "2026-05-10T21:59:59Z")))
	assert.Equal(t, []daySteps{{"2026-05-10", 1650}}, e.dailySteps("fitbit"))
	require.NoError(t, e.read().QueryRow(context.Background(), `SELECT active_kcal, distance_m FROM ohs_data.daily_summaries
		WHERE tenant_id = $1 AND user_id = $2`, e.tenant, e.user).Scan(&kcal, &metres))
	assert.Equal(t, 45.5, kcal, "a total of steps says nothing of the energy")
	assert.Equal(t, 1100.0, metres)
}

// A tracker and a phone of one account send the same minute under one name and no device id: the day counts it once.
func TestDerivedDayOfTwoDevicesWithoutAnID(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2026, 5, 10, 8, 0, 0, 0, time.UTC)
		rec := func(id string, v float64, minute int, md map[string]any) model.QuantitySample {
			start := at.Add(time.Duration(minute) * time.Minute)
			return model.QuantitySample{Provider: "fitbit", QuantityType: model.QTStepCountIntraday, Value: v, Unit: "count", StartDate: start,
				EndDate: start.Add(time.Minute), SourceName: "Fitbit", ContentHash: id, Metadata: md}
		}
		tracker := map[string]any{"device_name": "Charge 6", "device_manufacturer": "Fitbit", "device_form_factor": "FITNESS_BAND"}
		phone := map[string]any{"device_form_factor": "PHONE", "application": "com.fitbit.app"}
		acc := &model.MapResult{QuantitySamples: []model.QuantitySample{
			rec("t0", 60, 0, tracker), rec("t1", 70, 1, tracker), rec("p0", 55, 0, phone), rec("p5", 20, 5, phone)}}
		e.writeMode(e.user, acc)
		e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
		assert.Equal(t, []daySteps{{"2026-05-10", 150}}, e.dailySteps("fitbit"))
	})
}

// The records of a day give the same day in any order, clear and sealed: the total when there is one, the merged
// intervals once it is deleted.
func TestDerivedDayFallsBackOnIntervals(t *testing.T) {
	const paris = "Europe/Paris"
	total := typedBetween(model.QTStepCount, "count", "2026-05-09T22:00:00Z", "2026-05-10T21:59:59Z", 5000, "watch", paris)
	parts := []string{
		intervalSteps("2026-05-10T07:00:00Z", "2026-05-10T07:15:00Z", 800, "watch", paris),
		intervalSteps("2026-05-10T07:05:00Z", "2026-05-10T07:10:00Z", 300, "phone", paris), // hidden by the watch
		intervalSteps("2026-05-10T09:00:00Z", "2026-05-10T09:15:00Z", 200, "phone", paris),
	}
	for _, aliased := range []bool{false, true} {
		for name, order := range map[string][]string{"total first": append([]string{total}, parts...), "total last": append(slices.Clone(parts), total)} {
			t.Run(fmt.Sprintf("%s, aliased %t", name, aliased), func(t *testing.T) {
				eachMode(t, func(t *testing.T, e *env) {
					e.register("dev", recordMap(aliased))
					opts := e.opts()
					if e.clear {
						opts = e.clearOpts()
					}
					process := func(l string) {
						_, err := ProcessWith(context.Background(), e.pool, e.rs, e.upload(e.tenant, e.user, "dev", "steps", l), opts)
						require.NoError(t, err)
					}
					for _, l := range order {
						process(l)
					}
					require.Equal(t, []daySteps{{"2026-05-10", 5000}}, e.dailySteps("dev"))
					process(`{"delete":"step_count2026-05-09T22:00:00Zwatch"}`)
					assert.Equal(t, []daySteps{{"2026-05-10", 1000}}, e.dailySteps("dev"))
					process(`{"delete":"step_count_intraday2026-05-10T07:00:00Zwatch"}`)
					assert.Equal(t, []daySteps{{"2026-05-10", 500}}, e.dailySteps("dev"), "the phone is no longer hidden")
				})
			})
		}
	}
}

// Two days, one with a total: an interval of the day with the total still hides one of the day beside it, and a
// provider's own summary keeps its day.
func TestDerivedDayIntervalsAcrossMidnight(t *testing.T) {
	const utc = "UTC"
	own := 4321
	for name, second := range map[string]string{
		"beside a total":   typedBetween(model.QTStepCount, "count", "2026-05-10T00:00:00Z", "2026-05-10T23:59:59Z", 4321, "watch", utc),
		"beside a summary": `{"summary":true}`,
	} {
		lines := []string{second,
			intervalSteps("2026-05-09T08:00:00Z", "2026-05-09T09:00:00Z", 40, "phone", utc),
			intervalSteps("2026-05-09T23:50:00Z", "2026-05-10T00:10:00Z", 100, "phone", utc),
			intervalSteps("2026-05-10T00:05:00Z", "2026-05-10T00:15:00Z", 90, "watch", utc),
		}
		for shift := range lines {
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.register("dev", func(r connector.RawRecord) (model.MapResult, error) {
					if _, ok := r.Fields["summary"]; ok {
						return model.MapResult{DailySummaries: []model.DailySummary{{UserID: r.UserID, Provider: "dev",
							SummaryDate: time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC), StepCount: &own, ContentHash: "own"}}}, nil
					}
					return quantityMap(r)
				})
				for i := range lines {
					e.process(e.upload(e.tenant, e.user, "dev", "steps", lines[(i+shift)%len(lines)]))
				}
				assert.Equal(t, []daySteps{{"2026-05-09", 40}, {"2026-05-10", own}}, e.dailySteps("dev"))
			})
		}
	}
}

// An interval its source sends again with another value and another end changes the day.
func TestDerivedDayFollowsAnEditedInterval(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		interval := func(src, from, to string, v float64) model.QuantitySample {
			s := stepsAt(src, from, to, v)
			s.QuantityType = model.QTStepCountIntraday
			return s
		}
		write := func(recs ...model.QuantitySample) {
			acc := &model.MapResult{QuantitySamples: recs}
			e.writeMode(e.user, acc)
			e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
		}
		write(interval("Apple Watch", "2026-05-10 23:30", "2026-05-11 00:30", 500), interval("iPhone", "2026-05-11 00:10", "2026-05-11 00:20", 100))
		require.Equal(t, []daySteps{{"2026-05-10", 500}}, e.dailySteps("dev"))
		write(interval("Apple Watch", "2026-05-10 23:30", "2026-05-10 23:45", 450))
		assert.Equal(t, []daySteps{{"2026-05-10", 450}, {"2026-05-11", 100}}, e.dailySteps("dev"))
	})
}

// Days of 25 and 23 hours, by the quarter of an hour.
func TestDerivedDayOfIntervalsWhenTheClocksChange(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		paris, err := time.LoadLocation("Europe/Paris")
		require.NoError(t, err)
		acc := &model.MapResult{}
		for day, hours := range map[time.Time]int{time.Date(2026, 3, 29, 0, 0, 0, 0, paris): 23, time.Date(2026, 10, 25, 0, 0, 0, 0, paris): 25} {
			for i := range hours * 4 {
				at := day.Add(time.Duration(i) * 15 * time.Minute).UTC()
				acc.QuantitySamples = append(acc.QuantitySamples, model.QuantitySample{Provider: "dev", QuantityType: model.QTStepCountIntraday,
					Value: 10, Unit: "count", StartDate: at, EndDate: at.Add(15 * time.Minute), SourceName: "watch",
					Metadata: map[string]any{MetadataTimezone: "Europe/Paris"}, ContentHash: at.String()})
			}
		}
		e.writeMode(e.user, acc)
		e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
		assert.Equal(t, []daySteps{{"2026-03-29", 920}, {"2026-10-25", 1000}}, e.dailySteps("dev"))
	})
}

// The pass fills the days stored before, by days in a dense month, and writes nothing the second time.
func TestRestateFillsTheDaysOfIntervals(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		defer func(n int) { daysDense = n }(daysDense)
		daysDense = 40
		acc := &model.MapResult{}
		for i := range 60 {
			at := time.Date(2026, 5, 1+i/20, 8, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Minute)
			acc.QuantitySamples = append(acc.QuantitySamples, model.QuantitySample{Provider: "dev", QuantityType: model.QTStepCountIntraday,
				Value: 10, Unit: "count", StartDate: at, EndDate: at.Add(time.Minute), SourceName: "watch", ContentHash: at.String()})
		}
		e.writeMode(e.user, acc)
		require.Zero(t, e.count("daily_summaries"))
		assert.Equal(t, 1, e.pass())
		want := []daySteps{{"2026-05-01", 200}, {"2026-05-02", 200}, {"2026-05-03", 200}}
		assert.Equal(t, want, e.dailySteps("dev"))
		version := func() string {
			return e.asStored(`SELECT string_agg(xmin::text || ctid::text, ',' ORDER BY id) FROM ohs_data.daily_summaries WHERE user_id = $1`, e.user)
		}
		before := version()
		e.exec(`DELETE FROM ohs_sync.restates`)
		assert.Equal(t, 1, e.pass())
		assert.Equal(t, before, version())
	})
}

// The intervals of a day that has its total are not opened, and those of another cost one more statement.
func TestDeriveIntervalsStatementCount(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2026, 5, 10, 8, 0, 0, 0, time.UTC)
		part := model.QuantitySample{Provider: "dev", QuantityType: model.QTStepCountIntraday, Value: 10, Unit: "count",
			StartDate: at, EndDate: at.Add(time.Minute), ContentHash: "part"}
		total := part
		total.QuantityType, total.ContentHash, total.Value = model.QTStepCount, "total", 90
		days := map[dayKey]*time.Location{{provider: "dev", day: dateOnly(at)}: time.UTC}
		base := 6 // the lock, the order of sources, the summaries, the samples, the heart records, the upsert
		if !e.clear {
			base++ // the derived rows still stored clear
		}
		for _, c := range []struct {
			write model.QuantitySample
			want  int
			steps int
		}{{part, base + 1, 10}, {total, base, 90}} {
			e.writeMode(e.user, &model.MapResult{QuantitySamples: []model.QuantitySample{c.write}})
			ctx := context.Background()
			tx, err := e.pool.Begin(ctx)
			require.NoError(t, err)
			counting := &countingTx{Tx: tx}
			_, _, err = deriveDailySummaries(ctx, counting, e.modeScope(e.user), days)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))
			assert.Equal(t, c.want, counting.n)
			assert.Equal(t, []daySteps{{"2026-05-10", c.steps}}, e.dailySteps("dev"))
		}
	})
}
