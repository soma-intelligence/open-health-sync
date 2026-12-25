// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/consent"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

type heartDay struct {
	day            string
	resting, rmssd float64
}

// heartDays are the heart figures of the stored days of a provider, 0 for a null.
func (e *env) heartDays(provider string) []heartDay {
	e.t.Helper()
	rows, err := e.read().Query(context.Background(), `
		SELECT to_char(summary_date, 'YYYY-MM-DD'), coalesce(resting_hr, 0), coalesce(hrv_avg_ms, 0) FROM ohs_data.daily_summaries
		WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 ORDER BY summary_date, derived NULLS FIRST`,
		e.tenant, e.user, provider)
	require.NoError(e.t, err)
	defer rows.Close()
	var out []heartDay
	for rows.Next() {
		var d heartDay
		require.NoError(e.t, rows.Scan(&d.day, &d.resting, &d.rmssd))
		out = append(out, d)
	}
	require.NoError(e.t, rows.Err())
	return out
}

func resting(from, to string, v float64, src, tz string) string {
	return typedBetween(model.QTRestingHeartRate, "bpm", from, to, v, src, tz)
}

func rmssd(from, to string, v float64, src, tz string) string {
	return typedBetween(model.QTHRVRMSSD, "ms", from, to, v, src, tz)
}

func TestDerivedDayHeartFigures(t *testing.T) {
	const la = "America/Los_Angeles"
	lines := []string{
		rmssd("2026-05-10T06:00:00Z", "2026-05-10T13:00:00Z", 40, "polar", la),   // the night to the 10th
		resting("2026-05-10T07:00:00Z", "2026-05-11T07:00:00Z", 52, "polar", la), // the 10th, whole
		resting("2026-05-10T20:00:00Z", "2026-05-10T20:00:00Z", 54, "polar", la),
		typedBetween(model.QTHRVSDNN, "ms", "2026-05-10T20:00:00Z", "2026-05-10T20:01:00Z", 90, "polar", la),
		// The day the clocks go back has 25 hours.
		resting("2026-11-01T07:00:00Z", "2026-11-02T08:00:00Z", 58, "polar", la),
		// A day with SDNN alone has no figure.
		typedBetween(model.QTHRVSDNN, "ms", "2026-06-10T20:00:00Z", "2026-06-10T20:01:00Z", 90, "polar", la),
	}
	want := []heartDay{{"2026-05-10", 53, 40}, {"2026-11-01", 58, 0}}
	t.Run("one upload", func(t *testing.T) {
		e := newEnv(t)
		e.register("polar", quantityMap)
		e.process(e.upload(e.tenant, e.user, "polar", "recharge", lines...))
		assert.Equal(t, want, e.heartDays("polar"))
	})
	t.Run("one by one, backwards", func(t *testing.T) {
		e := newEnv(t)
		e.register("polar", quantityMap)
		for _, l := range slices.Backward(lines) {
			e.process(e.upload(e.tenant, e.user, "polar", "recharge", l))
		}
		assert.Equal(t, want, e.heartDays("polar"))
	})
}

// The figure is that of the best ranked source: the user's order, then what is worn. A new order writes it again.
func TestDerivedDayHeartFigureOfOneSource(t *testing.T) {
	e := newEnv(t)
	e.register("health_connect", func(r connector.RawRecord) (model.MapResult, error) {
		mr, err := quantityMap(r)
		if err == nil {
			mr.QuantitySamples[0].SourceSlug = mr.QuantitySamples[0].SourceName
		}
		return mr, err
	})
	e.process(e.upload(e.tenant, e.user, "health_connect", "heart",
		resting("2026-05-10T08:00:00Z", "2026-05-10T08:00:00Z", 50, "garmin", "UTC"),
		resting("2026-05-10T09:00:00Z", "2026-05-10T09:00:00Z", 52, "garmin", "UTC"),
		resting("2026-05-10T10:00:00Z", "2026-05-10T10:00:00Z", 70, "xiaomi", "UTC")))
	assert.Equal(t, []heartDay{{"2026-05-10", 51, 0}}, e.heartDays("health_connect"))
	require.NoError(t, fusion.SavePriorities(context.Background(), e.pool, e.tenant, e.user,
		fusion.Priorities{fusion.GroupHeart: {"xiaomi", "garmin"}, fusion.GroupRecovery: {"xiaomi", "garmin"}}))
	e.pass()
	assert.Equal(t, []heartDay{{"2026-05-10", 70, 0}}, e.heartDays("health_connect"))
}

// A provider with a summary of its own that lacks one figure gets a row for that one alone, and the merged day has
// both and stays the provider's, whichever came first. The row goes when the summary gains the figure.
func TestDerivedDayFillsWhatASummaryLacks(t *testing.T) {
	day := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	fifty, fortyTwo, steps := 50.0, 42.0, 4321
	for _, ownFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("summary first %t", ownFirst), func(t *testing.T) {
			eachMode(t, func(t *testing.T, e *env) {
				write := func(acc *model.MapResult) {
					e.writeMode(e.user, acc)
					e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
				}
				own := func(hrv *float64) *model.MapResult {
					return &model.MapResult{DailySummaries: []model.DailySummary{{Provider: "dev", SummaryDate: day, StepCount: &steps, RestingHR: &fifty,
						HRVAvgMs: hrv, ContentHash: "own", Replaceable: true, Metadata: map[string]any{"from": "the provider"}}}}
				}
				sample := func(qt string, v float64) model.QuantitySample {
					return model.QuantitySample{Provider: "dev", QuantityType: qt, Value: v, Unit: "ms", StartDate: day.Add(-2 * time.Hour),
						EndDate: day.Add(6 * time.Hour), ContentHash: qt}
				}
				samples := &model.MapResult{QuantitySamples: []model.QuantitySample{sample(model.QTRestingHeartRate, 60),
					sample(model.QTHRVRMSSD, 44), sample(model.QTStepCount, 7)}}
				if ownFirst {
					write(own(nil))
					write(samples)
				} else {
					write(samples)
					write(own(nil))
				}
				// The steps are dated by their start, the figures of the night by its end.
				assert.Equal(t, []heartDay{{"2026-05-09", 0, 0}, {"2026-05-10", 50, 0}, {"2026-05-10", 0, 44}}, e.heartDays("dev"))
				ctx := vault.NewContext(context.Background(), e.v)
				page, err := read.Daily(ctx, e.pool, e.tenant, e.user, read.Query{Start: day})
				require.NoError(t, err)
				require.Len(t, page.Records, 1)
				d := page.Records[0]
				require.NotNil(t, d.HRVAvgMs)
				assert.Equal(t, []float64{50, 44, 4321}, []float64{*d.RestingHR, *d.HRVAvgMs, float64(*d.StepCount)})
				assert.JSONEq(t, `{"from":"the provider"}`, string(d.Metadata), "the day keeps what the provider says of it")
				page, err = read.Daily(ctx, e.pool, e.tenant, e.user, read.Query{Start: day, View: read.ViewAll})
				require.NoError(t, err)
				assert.Len(t, page.Records, 2)

				write(own(&fortyTwo))
				assert.Equal(t, []heartDay{{"2026-05-09", 0, 0}, {"2026-05-10", 50, 42}}, e.heartDays("dev"))
			})
		})
	}
}

// The figure a source gives for a night or a day is its HRV, not the mean of it and the windows it was made from. The
// windows of the evening before a daily figure belong to its day, whichever came first, and those of a day without
// one keep their own date. A deleted or shortened figure gives them back. The resting heart rate knows no such rule.
func TestDerivedDayHRVOfTheNight(t *testing.T) {
	const paris = "Europe/Paris" // UTC+2
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 5, day, hour-2, minute, 0, 0, time.UTC) }
	sample := func(id string, v float64, start, end time.Time, zone string) model.QuantitySample {
		return model.QuantitySample{Provider: "fitbit", QuantityType: model.QTHRVRMSSD, Value: v, Unit: "ms", StartDate: start, EndDate: end,
			SourceName: "Fitbit", ExternalID: id, ContentHash: id, Replaceable: true, Metadata: map[string]any{MetadataTimezone: zone}}
	}
	daily := sample("daily", 40, at(10, 0, 0), at(11, 0, 0).Add(-time.Second), paris)
	// The windows carry their offset, and the device the daily figure does not name.
	var windows []model.QuantitySample
	for i := range 80 {
		start := at(9, 22, 0).Add(time.Duration(i) * 5 * time.Minute)
		w := sample(fmt.Sprintf("w%d", i), 50+float64(i%2)*20, start, start, "Etc/GMT-2")
		w.Metadata["device_name"] = "Charge 6"
		windows = append(windows, w)
	}
	// Another day has windows alone.
	lone := []model.QuantitySample{sample("l1", 30, at(20, 23, 0), at(20, 23, 0), paris), sample("l2", 34, at(20, 23, 5), at(20, 23, 5), paris)}
	resting := func(id string, v float64, start, end time.Time) model.QuantitySample {
		s := sample(id, v, start, end, paris)
		s.QuantityType, s.Unit = model.QTRestingHeartRate, "bpm"
		return s
	}
	hearts := []model.QuantitySample{resting("r1", 52, at(10, 0, 0), at(11, 0, 0)), resting("r2", 54, at(10, 9, 0), at(10, 9, 0))}
	want := []heartDay{{"2026-05-10", 53, 40}, {"2026-05-20", 0, 32}}
	for name, order := range map[string][][]model.QuantitySample{
		"the figure first": {hearts, lone, {daily}, windows}, "the figure last": {windows, lone, hearts, {daily}},
	} {
		t.Run(name, func(t *testing.T) {
			eachMode(t, func(t *testing.T, e *env) {
				write := func(acc *model.MapResult) {
					e.writeMode(e.user, acc)
					e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
				}
				for _, recs := range order {
					write(&model.MapResult{QuantitySamples: slices.Clone(recs)})
				}
				require.Equal(t, want, e.heartDays("fitbit"))
				short := daily
				short.EndDate = short.StartDate.Add(time.Hour)
				write(&model.MapResult{QuantitySamples: []model.QuantitySample{short}})
				require.Equal(t, "2026-05-09", e.heartDays("fitbit")[0].day, "a record of an hour is no figure of a night")
				write(&model.MapResult{QuantitySamples: []model.QuantitySample{daily}})
				require.Equal(t, want, e.heartDays("fitbit"))
				write(&model.MapResult{Deletions: []model.Deletion{{Provider: "fitbit", ExternalID: "daily"}}})
				assert.Equal(t, []heartDay{{"2026-05-09", 0, 60}, {"2026-05-10", 53, 60}, {"2026-05-20", 0, 32}}, e.heartDays("fitbit"))
			})
		})
	}
}

// Activity refused, then granted again: the days that hold heart figures alone come back with the pass the grant asks for,
// whether the purge ran before the grant or after it.
func TestDerivedHeartDaysComeBackWithTheConsent(t *testing.T) {
	ctx := context.Background()
	for _, purgeFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("purge first %t", purgeFirst), func(t *testing.T) {
			e := newEnv(t)
			e.register("polar", quantityMap)
			e.process(e.upload(e.tenant, e.user, "polar", "day",
				resting("2026-05-10T08:00:00Z", "2026-05-10T08:00:00Z", 52, "polar", "UTC"),
				rmssd("2026-05-12T08:00:00Z", "2026-05-12T08:00:00Z", 40, "polar", "UTC")))
			want := []heartDay{{"2026-05-10", 52, 0}, {"2026-05-12", 0, 40}}
			require.Equal(t, want, e.heartDays("polar"))
			e.pass()
			set := func(granted ...string) {
				t.Helper()
				tx, err := e.pool.Begin(ctx)
				require.NoError(t, err)
				_, err = consent.Set(ctx, tx, e.tenant, e.user, "polar", granted, "k", "")
				require.NoError(t, err)
				require.NoError(t, tx.Commit(ctx))
			}
			purge := func() {
				t.Helper()
				purger := consent.NewPurger(e.pool).WithVault(e.v)
				for did := true; did; {
					var err error
					did, err = purger.Once(ctx)
					require.NoError(t, err)
				}
			}
			set(consent.Heart)
			// A record of the 10th written meanwhile drops its day.
			e.process(e.upload(e.tenant, e.user, "polar", "day", resting("2026-05-10T08:00:00Z", "2026-05-10T08:00:00Z", 52, "polar", "UTC")))
			if purgeFirst {
				purge()
				require.Empty(t, e.heartDays("polar"))
			}
			set(consent.Heart, consent.Activity)
			if !purgeFirst {
				purge()
			}
			require.Equal(t, 1, e.pass(), "the grant asks for a pass")
			assert.Equal(t, want, e.heartDays("polar"))
			set(consent.Heart, consent.Activity, consent.Sleep)
			assert.Zero(t, e.pass(), "another category asks for none")
		})
	}
}

// The row says how many records are behind a figure and which source, inside its sealed value only.
func TestDerivedDayNamesTheSourceOfAFigure(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2026, 5, 10, 6, 0, 0, 0, time.UTC)
		acc := &model.MapResult{}
		for i, v := range []float64{51, 54} {
			acc.QuantitySamples = append(acc.QuantitySamples, model.QuantitySample{Provider: "dev", QuantityType: model.QTRestingHeartRate, Value: v,
				Unit: "bpm", StartDate: at.Add(time.Duration(i) * time.Hour), SourceName: "Apple Watch",
				Metadata: map[string]any{MetadataTimezone: "Europe/Paris"}, ContentHash: fmt.Sprint(i)})
		}
		e.writeMode(e.user, acc)
		e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
		var raw []byte
		require.NoError(t, e.read().QueryRow(context.Background(), `SELECT metadata FROM ohs_data.daily_summaries WHERE user_id = $1`, e.user).Scan(&raw))
		assert.JSONEq(t, `{"derived":true,"timezone":"Europe/Paris","figures":{"resting_hr":{"records":2,
			"source":{"source":"dev","source_name":"Apple Watch","worn":true,"share":1}}}}`, string(raw))
		assert.Equal(t, []heartDay{{"2026-05-10", 52.5, 0}}, e.heartDays("dev"))
		if !e.clear {
			assert.EqualValues(t, 0, e.stored(`SELECT num_nonnulls(resting_hr, hrv_avg_ms, metadata) FROM ohs_data.daily_summaries WHERE user_id = $1`, e.user))
		}
	})
}

// A figure follows its record: another value, another end, another date named by the provider, a deletion.
func TestDerivedDayFollowsAHeartRecord(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2026, 5, 9, 22, 0, 0, 0, time.UTC)
		rec := func(v float64, hours int, date string) *model.MapResult {
			md := map[string]any{}
			if date != "" {
				md[model.MetadataSummaryDate] = date
			}
			return &model.MapResult{QuantitySamples: []model.QuantitySample{{Provider: "dev", QuantityType: model.QTHRVRMSSD, Value: v, Unit: "ms",
				StartDate: at, EndDate: at.Add(time.Duration(hours) * time.Hour), ExternalID: "night_hrv_rmssd", ContentHash: "night",
				Metadata: md, Replaceable: true, SupersedeMoved: true}}}
		}
		write := func(acc *model.MapResult) {
			e.writeMode(e.user, acc)
			e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
		}
		write(rec(40, 8, ""))
		require.Equal(t, []heartDay{{"2026-05-10", 0, 40}}, e.heartDays("dev"))
		write(rec(41, 1, "")) // ends before midnight
		require.Equal(t, []heartDay{{"2026-05-09", 0, 41}}, e.heartDays("dev"))
		write(rec(41, 1, "2026-05-08")) // the date alone
		require.Equal(t, []heartDay{{"2026-05-08", 0, 41}}, e.heartDays("dev"))
		at = at.Add(24 * time.Hour) // the start moved
		write(rec(43, 8, ""))
		require.Equal(t, []heartDay{{"2026-05-11", 0, 43}}, e.heartDays("dev"))
		write(&model.MapResult{Deletions: []model.Deletion{{Provider: "dev", ExternalID: "night"}}})
		assert.Empty(t, e.heartDays("dev"))
	})
}

// Heart data refused: nothing fills the figures, also when the day is derived again. Activity refused: a daily summary is
// activity, so the source has none.
func TestDerivedDayFollowsConsent(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		granted []string
		steps   []daySteps
	}{{[]string{consent.Activity}, []daySteps{{"2026-05-10", 105}}}, {[]string{consent.Heart}, nil}} {
		t.Run(c.granted[0]+" alone", func(t *testing.T) {
			e := newEnv(t)
			e.register("polar", quantityMap)
			e.process(e.upload(e.tenant, e.user, "polar", "day",
				resting("2026-05-10T08:00:00Z", "2026-05-10T08:00:00Z", 52, "polar", "UTC"),
				resting("2026-05-12T08:00:00Z", "2026-05-12T08:00:00Z", 53, "polar", "UTC"),
				stepsBetween("2026-05-10T10:00:00Z", "2026-05-10T10:10:00Z", 100, "polar", "UTC")))
			require.Len(t, e.heartDays("polar"), 2)
			tx, err := e.pool.Begin(ctx)
			require.NoError(t, err)
			_, err = consent.Set(ctx, tx, e.tenant, e.user, "polar", c.granted, "k", "")
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))
			purger := consent.NewPurger(e.pool).WithVault(e.v)
			for did := true; did; {
				did, err = purger.Once(ctx)
				require.NoError(t, err)
			}
			check := func() {
				t.Helper()
				for _, d := range e.heartDays("polar") {
					assert.Zero(t, d.resting)
				}
			}
			check()
			e.process(e.upload(e.tenant, e.user, "polar", "day",
				resting("2026-05-10T09:00:00Z", "2026-05-10T09:00:00Z", 54, "polar", "UTC"),
				stepsBetween("2026-05-10T12:00:00Z", "2026-05-10T12:10:00Z", 5, "polar", "UTC")))
			check()
			assert.Equal(t, c.steps, e.dailySteps("polar"))
			e.pass()
			check()
			assert.Equal(t, c.steps, e.dailySteps("polar"))
		})
	}
}

// The pass fills the figures of the records stored before: a night of the end of a month, a day a record names, beside a
// summary of the provider. It leaves the days retention can have cut.
func TestRestateFillsTheHeartFigures(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		fifty := 50.0
		night := func(start time.Time, hash string, md map[string]any) model.QuantitySample {
			return model.QuantitySample{Provider: "dev", QuantityType: model.QTHRVRMSSD, Value: 40, Unit: "ms", StartDate: start,
				EndDate: start.Add(8 * time.Hour), ContentHash: hash, Metadata: md}
		}
		e.writeMode(e.user, &model.MapResult{
			QuantitySamples: []model.QuantitySample{
				night(time.Date(2026, 4, 30, 22, 0, 0, 0, time.UTC), "to the 1st", nil),
				night(time.Date(2026, 6, 2, 22, 0, 0, 0, time.UTC), "named", map[string]any{model.MetadataSummaryDate: "2026-05-31"}),
				night(time.Date(2026, 6, 20, 22, 0, 0, 0, time.UTC), "lone", nil),
			},
			DailySummaries: []model.DailySummary{{Provider: "dev", SummaryDate: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC), RestingHR: &fifty, ContentHash: "own"}},
		})
		r := e.restater()
		r.now = func() time.Time { return time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC) }
		r.RetentionDays = func() int { return 40 }
		_, err := r.Pass(context.Background())
		require.NoError(t, err)
		assert.Equal(t, []heartDay{{"2026-05-01", 50, 0}, {"2026-05-31", 0, 40}, {"2026-06-21", 0, 40}}, e.heartDays("dev"))

		r.RetentionDays = nil
		e.exec(`DELETE FROM ohs_sync.restates`)
		_, err = r.Pass(context.Background())
		require.NoError(t, err)
		want := []heartDay{{"2026-05-01", 50, 0}, {"2026-05-01", 0, 40}, {"2026-05-31", 0, 40}, {"2026-06-21", 0, 40}}
		assert.Equal(t, want, e.heartDays("dev"))
	})
}

// The event names the day of waking, which the record does not start on.
func TestWebhooks_NameTheDayOfWaking(t *testing.T) {
	e := newEnv(t)
	e.register("polar", quantityMap)
	e.webhookEndpoint(e.tenant)
	e.process(e.upload(e.tenant, e.user, "polar", "recharge", rmssd("2026-05-09T22:00:00Z", "2026-05-10T06:00:00Z", 40, "polar", "UTC")))
	evs := e.webhookEvents(e.tenant)
	require.Len(t, evs, 1)
	data, err := json.Marshal(evs[0]["data"])
	require.NoError(t, err)
	assert.Contains(t, string(data), `"last_day":"2026-05-10"`)
}
