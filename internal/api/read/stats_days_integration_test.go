// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/withings"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/twin"
)

const (
	statsHome  = "America/Los_Angeles"
	statsWatch = "com.apple.health.W"
	statsPhone = "com.apple.health.P"
)

type writeStats func(provider string, mr *model.MapResult)

// eachStatsUser runs check under the clear and the sealed user of a stats fixture, who live in Los Angeles.
func eachStatsUser(t *testing.T, check func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats)) {
	t.Helper()
	at := localTime(t, "2026-05-04 09:00")
	eachWornUser(t, at, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write func(string, *model.MapResult)) {
		_, err := tenant.New(f.pool).SetUserTimezone(ctx, f.tenant, user, statsHome)
		require.NoError(t, err)
		check(t, ctx, f, user, write)
	})
}

func localTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04", s, zone(t, statsHome))
	require.NoError(t, err)
	return at
}

// appleSample is a record of the watch or of the phone behind Apple Health, between two local times.
func appleSample(t *testing.T, qt, unit, bundle, from, to string, v float64) model.QuantitySample {
	t.Helper()
	s := model.QuantitySample{Provider: "apple_health", SourceName: "iPhone", SourceBundleID: bundle, ProductType: "iPhone16,1",
		QuantityType: qt, Value: v, Unit: unit, StartDate: localTime(t, from), EndDate: localTime(t, to),
		Metadata: map[string]any{"timezone": statsHome}}
	if bundle == statsWatch {
		s.SourceName, s.ProductType = "Apple Watch", "Watch7,1"
	}
	s.ContentHash = model.ComputeContentHash(map[string]string{"type": qt, "source": bundle, "from": from})
	return s
}

// statsTotals are the types whose merged days are those of Daily.
var statsTotals = []struct {
	qt, unit string
	of       func(*DailySummary) float64
}{
	{model.QTStepCount, "count", func(d *DailySummary) float64 { return float64(*d.StepCount) }},
	{model.QTActiveEnergyBurned, "kcal", func(d *DailySummary) float64 { return *d.ActiveKcal }},
	{model.QTTotalEnergyBurned, "kcal", func(d *DailySummary) float64 { return *d.TotalKcal }},
	{model.QTDistanceWalkingRunning, "m", func(d *DailySummary) float64 { return *d.DistanceM }},
	{model.QTFlightsClimbed, "count", func(d *DailySummary) float64 { return float64(*d.FloorsClimbed) }},
}

// twoStatsDays are two days of qt: 1350 on May 4 and 900 on May 5 once merged.
func twoStatsDays(t *testing.T, qt, unit string) []model.QuantitySample {
	add := func(bundle, from, to string, v float64) model.QuantitySample {
		return appleSample(t, qt, unit, bundle, from, to, v)
	}
	return []model.QuantitySample{
		add(statsWatch, "2026-05-04 09:00", "2026-05-04 10:00", 1000),
		add(statsPhone, "2026-05-04 09:30", "2026-05-04 09:40", 400), // the watch has that time
		add(statsPhone, "2026-05-04 18:00", "2026-05-04 19:00", 300),
		add(statsWatch, "2026-05-04 23:30", "2026-05-04 23:40", 50), // May 5 in UTC
		add(statsWatch, "2026-05-05 08:00", "2026-05-05 09:00", 700),
		add(statsPhone, "2026-05-05 08:30", "2026-05-05 08:40", 90), // the watch has that time
		add(statsPhone, "2026-05-05 12:00", "2026-05-05 13:00", 200),
	}
}

// Without a zone the days are the user's, and those of the figures of Daily are the same.
func TestStatsDaysAgreeWithDaily(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		for _, c := range statsTotals {
			write("apple_health", &model.MapResult{QuantitySamples: twoStatsDays(t, c.qt, c.unit)})
		}
		days, err := Daily(ctx, f.pool, f.tenant, user, Query{})
		require.NoError(t, err)
		require.Len(t, days.Records, 2)
		_, err = f.pool.Exec(ctx, `CALL refresh_continuous_aggregate('ohs_data.quantity_hourly', NULL, NULL)`)
		require.NoError(t, err)
		from, to := localTime(t, "2026-05-04 00:00"), localTime(t, "2026-05-06 00:00")

		for _, c := range statsTotals {
			q := StatsQuery{Type: c.qt, Interval: IntervalDay, Start: from, End: to}
			got, err := SampleStats(ctx, f.pool, f.tenant, user, q)
			require.NoError(t, err, c.qt)
			assert.Equal(t, statsHome, got.TimeZone)
			assert.Equal(t, ViewMerged, got.View)
			require.Len(t, got.Buckets, 2, c.qt)
			for i, b := range got.Buckets {
				assert.Equal(t, c.of(&days.Records[i]), b.Sum, "%s of %s", c.qt, days.Records[i].Date)
				assert.Equal(t, days.Records[i].Date+"T00:00:00-07:00", b.Start.Format(time.RFC3339))
				assert.Equal(t, "apple_health", b.Provider)
				assert.Empty(t, b.Source)
				require.NotNil(t, b.Unit)
				assert.Equal(t, c.unit, *b.Unit)
			}
			first := got.Buckets[0]
			assert.Equal(t, []float64{1350, 3, 450, 50, 1000}, []float64{first.Sum, float64(first.Count), first.Avg, first.Min, first.Max}, c.qt)
			assert.Equal(t, 900.0, got.Buckets[1].Sum, c.qt)

			// Asked for by its name, the user's zone gives the same answer.
			q.Location = zone(t, statsHome)
			named, err := SampleStats(ctx, f.pool, f.tenant, user, q)
			require.NoError(t, err)
			assert.Equal(t, asJSON(t, got), asJSON(t, named))

			// Every source apart.
			q.Location, q.View = nil, ViewAll
			all, err := SampleStats(ctx, f.pool, f.tenant, user, q)
			require.NoError(t, err)
			assert.Equal(t, statsHome, all.TimeZone)
			sums := map[string][]float64{}
			for _, b := range all.Buckets {
				sums[b.Source] = append(sums[b.Source], b.Sum)
			}
			assert.Equal(t, map[string][]float64{statsWatch: {1050, 700}, statsPhone: {700, 290}}, sums, c.qt)

			// Another zone cuts the same merged records at its own midnights: 09:00 in Los Angeles is 01:00 the
			// day after in Tokyo, and 21:30 the same day in Kolkata.
			for name, want := range map[string][]float64{"Asia/Tokyo": {1350, 900}, "Asia/Kolkata": {1000, 1050, 200}} {
				other, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: c.qt, Interval: IntervalDay, Location: zone(t, name),
					Start: from.AddDate(0, 0, -1), End: to.AddDate(0, 0, 1)})
				require.NoError(t, err)
				assert.Equal(t, name, other.TimeZone)
				var cut []float64
				for _, b := range other.Buckets {
					cut = append(cut, b.Sum)
				}
				assert.Equal(t, want, cut, "%s in %s", c.qt, name)
			}
		}
	})
}

// A type that adds up and has no figure in Daily is summed over the merged records: the watch, then the phone.
// A type that does not keeps one source per interval, and an hour does too.
func TestStatsDaysOfOtherTypes(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		minutes := func(bundle, from, to string, v float64) model.QuantitySample {
			return appleSample(t, "apple_exercise_time", "min", bundle, from, to, v)
		}
		write("apple_health", &model.MapResult{QuantitySamples: []model.QuantitySample{
			minutes(statsWatch, "2026-05-04 10:00", "2026-05-04 10:30", 30),
			minutes(statsWatch, "2026-05-04 14:30", "2026-05-04 15:00", 20),
			minutes(statsPhone, "2026-05-04 14:40", "2026-05-04 14:50", 10), // the watch has that time
			minutes(statsPhone, "2026-05-04 16:00", "2026-05-04 16:25", 25),
			minutes(statsPhone, "2026-05-05 16:00", "2026-05-05 16:10", 10),
		}})
		day := localTime(t, "2026-05-04 00:00")
		_, err := f.pool.Exec(ctx, `CALL refresh_continuous_aggregate('ohs_data.quantity_hourly', NULL, NULL)`)
		require.NoError(t, err)
		q := StatsQuery{Type: "apple_exercise_time", Interval: IntervalDay, Start: day, End: day.AddDate(0, 0, 2)}
		got, err := SampleStats(ctx, f.pool, f.tenant, user, q)
		require.NoError(t, err)
		require.Len(t, got.Buckets, 2)
		b := got.Buckets[0]
		assert.Equal(t, []float64{75, 3, 25, 20, 30}, []float64{b.Sum, float64(b.Count), b.Avg, b.Min, b.Max})
		assert.Equal(t, "apple_health", b.Provider)
		assert.Equal(t, statsWatch, b.Source, "the best ranked of the two")
		assert.Equal(t, "min", *b.Unit)
		assert.Equal(t, statsPhone, got.Buckets[1].Source)

		q.Provider = "oura"
		none, err := SampleStats(ctx, f.pool, f.tenant, user, q)
		require.NoError(t, err)
		assert.NotNil(t, none.Buckets)
		assert.Empty(t, none.Buckets)

		q = StatsQuery{Type: model.QTHeartRate, Interval: IntervalDay, Start: day, End: day.AddDate(0, 0, 1)}
		merged, err := SampleStats(ctx, f.pool, f.tenant, user, q)
		require.NoError(t, err)
		q.View = ViewAll
		all, err := SampleStats(ctx, f.pool, f.tenant, user, q)
		require.NoError(t, err)
		require.Len(t, all.Buckets, 3)
		require.Len(t, merged.Buckets, 1)
		assert.Contains(t, all.Buckets, merged.Buckets[0], "the whole of one source")
		assert.Equal(t, statsWatch, merged.Buckets[0].Source)
	})
}

// The provider filter comes before the merge, and the order of sources of the query decides it.
func TestStatsDaysOfOneProvider(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		for _, c := range []struct{ qt, unit string }{{model.QTStepCount, "count"}, {model.QTModerateActivityTime, "min"}} {
			write("apple_health", &model.MapResult{QuantitySamples: []model.QuantitySample{
				appleSample(t, c.qt, c.unit, statsPhone, "2026-05-04 09:00", "2026-05-04 10:00", 40)}})
			s := appleSample(t, c.qt, c.unit, "", "2026-05-04 09:00", "2026-05-04 11:00", 55)
			s.Provider, s.SourceName, s.ProductType = "fitbit", "Fitbit", ""
			write("fitbit", &model.MapResult{QuantitySamples: []model.QuantitySample{s}})

			sum := func(provider string, pol *fusion.Policy) float64 {
				t.Helper()
				day := localTime(t, "2026-05-04 00:00")
				got, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: c.qt, Interval: IntervalDay, Start: day,
					End: day.AddDate(0, 0, 1), Provider: provider, Policy: pol})
				require.NoError(t, err)
				require.Len(t, got.Buckets, 1)
				return got.Buckets[0].Sum
			}
			fitbit := fusion.NewPolicy(fusion.Priorities{fusion.All: {"fitbit", "apple_health"}}, nil)
			assert.Equal(t, 40.0, sum("", nil), c.qt)
			assert.Equal(t, 55.0, sum("", &fitbit), c.qt)
			assert.Equal(t, 55.0, sum("fitbit", nil), c.qt)
			assert.Equal(t, 40.0, sum("apple_health", &fitbit), c.qt)
		}
	})
}

// A day that the provider summed up itself has no totals: it counts as one value.
func TestStatsDaysOfAProviderSummary(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		steps := 4321
		write("oura", &model.MapResult{DailySummaries: []model.DailySummary{{Provider: "oura", ContentHash: "own", StepCount: &steps,
			SummaryDate: time.Date(2026, 5, 4, 0, 0, 0, 0, time.UTC)}}})
		s := appleSample(t, model.QTStepCount, "count", "", "2026-05-04 09:00", "2026-05-04 10:00", 100)
		s.Provider, s.SourceName, s.ProductType = "oura", "Ring", ""
		write("oura", &model.MapResult{QuantitySamples: []model.QuantitySample{s}})
		day := localTime(t, "2026-05-04 00:00")
		got, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: model.QTStepCount, Interval: IntervalDay, Start: day, End: day.AddDate(0, 0, 1)})
		require.NoError(t, err)
		require.Len(t, got.Buckets, 1)
		b := got.Buckets[0]
		assert.Equal(t, []float64{4321, 1, 4321, 4321, 4321}, []float64{b.Sum, float64(b.Count), b.Avg, b.Min, b.Max})
		assert.Equal(t, "oura", b.Provider)
	})
}

func TestStatsDaysSummaryOnlyBoundaries(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		steps := 4321
		write("oura", &model.MapResult{DailySummaries: []model.DailySummary{{Provider: "oura", ContentHash: "summary", StepCount: &steps,
			SummaryDate: time.Date(2026, 5, 4, 0, 0, 0, 0, time.UTC)}}})
		query := func(name, start, end string) Stats {
			t.Helper()
			got, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: model.QTStepCount, Interval: IntervalDay,
				Location: zone(t, name), Start: localTime(t, start), End: localTime(t, end)})
			require.NoError(t, err)
			assert.Equal(t, name, got.TimeZone)
			return got
		}
		const start, end = "2026-01-01 00:00", "2026-12-01 00:00"
		home := query(statsHome, start, end)
		require.Len(t, home.Buckets, 1)
		alias := query("US/Pacific", start, end)
		alias.TimeZone = statsHome
		assert.Equal(t, asJSON(t, home), asJSON(t, alias))
		// Same winter offsets at both ends, different midnights in summer.
		assert.Empty(t, query("Etc/GMT+8", start, end).Buckets)
		short := query("America/Phoenix", "2026-05-04 00:00", "2026-05-05 00:00")
		require.Len(t, short.Buckets, 1)
		assert.Equal(t, short.Buckets, query("America/Phoenix", start, end).Buckets)
		write("apple_health", &model.MapResult{QuantitySamples: []model.QuantitySample{
			appleSample(t, model.QTStepCount, "count", statsWatch, "2026-01-05 23:15", "2026-01-05 23:30", 100),
		}})
		mixed := query("America/Phoenix", start, end)
		require.Len(t, mixed.Buckets, 2)
		assert.Equal(t, "2026-01-06", mixed.Buckets[0].Start.Format(time.DateOnly))
		assert.Equal(t, 100.0, mixed.Buckets[0].Sum)
		assert.Equal(t, short.Buckets[0].Sum, mixed.Buckets[1].Sum)
		// March 8 ends in sync but starts an hour apart. November 1
		// starts in sync but ends an hour apart. Neither summary applies.
		for _, date := range []string{"2026-03-08", "2026-11-01"} {
			day, err := time.Parse(time.DateOnly, date)
			require.NoError(t, err)
			write("oura", &model.MapResult{DailySummaries: []model.DailySummary{{
				Provider: "oura", ContentHash: date, StepCount: &steps, SummaryDate: day,
			}}})
		}
		assert.Equal(t, mixed.Buckets, query("America/Phoenix", start, end).Buckets)
	})
}

// A settings update between parsing the bounds and reading the buckets
// takes effect on the next request.
func TestStatsDaysRequestZone(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, _ writeStats) {
		request := HoistLookups(ctx)
		loc, err := UserLocation(request, f.pool, f.tenant, user)
		require.NoError(t, err)
		_, err = tenant.New(f.pool).SetUserTimezone(ctx, f.tenant, user, "Asia/Tokyo")
		require.NoError(t, err)
		start := time.Date(2026, 5, 4, 0, 0, 0, 0, loc)
		q := StatsQuery{Type: model.QTStepCount, Interval: IntervalDay, Start: start, End: start.AddDate(0, 0, 1)}
		got, err := SampleStats(request, f.pool, f.tenant, user, q)
		require.NoError(t, err)
		assert.Equal(t, statsHome, got.TimeZone)
		fresh, err := SampleStats(HoistLookups(ctx), f.pool, f.tenant, user, q)
		require.NoError(t, err)
		assert.Equal(t, "Asia/Tokyo", fresh.TimeZone)
	})
}

// Two devices of one source, under one name, each give the total of the day: the larger one counts, not their sum.
func TestStatsDaysOfTwoDevicesOfOneSource(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		for _, c := range []struct {
			qt, unit   string
			one, other float64
		}{{model.QTStepCount, "count", 900, 9000}, {model.QTTotalEnergyBurned, "kcal", 2500, 2100},
			{model.QTModerateActivityTime, "min", 30, 30}} {
			for device, v := range map[string]float64{"dev-1": c.one, "dev-2": c.other} {
				s := appleSample(t, c.qt, c.unit, "", "2026-05-04 00:00", "2026-05-05 00:00", v)
				s.Provider, s.SourceName, s.ProductType, s.DeviceID = "withings", "Withings", "", device
				if c.unit == "min" {
					s.EndDate = s.EndDate.Add(-time.Second) // Withings includes the last second.
				}
				s.ContentHash = model.ComputeContentHash(map[string]string{"type": c.qt, "device": device})
				write("withings", &model.MapResult{QuantitySamples: []model.QuantitySample{s}})
			}
			day := localTime(t, "2026-05-04 00:00")
			for _, loc := range []*time.Location{nil, zone(t, "Asia/Tokyo")} {
				got, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: c.qt, Interval: IntervalDay, Location: loc, Start: day, End: day.AddDate(0, 0, 1)})
				require.NoError(t, err)
				require.Len(t, got.Buckets, 1)
				b, want := got.Buckets[0], max(c.one, c.other)
				assert.Equal(t, []float64{want, 1, want, want, want}, []float64{b.Sum, float64(b.Count), b.Avg, b.Min, b.Max}, "%s in %s", c.qt, got.TimeZone)
			}
		}
	})
}

func TestStatsDaysIndependentLongRecords(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		for i, c := range []struct {
			name, provider, qt, unit, secondDevice string
			startHour, firstHours                  int
		}{
			{"same device", "withings", model.QTModerateActivityTime, "min", "a", 0, 23},
			{"same device full spans", "withings", model.QTModerateActivityTime, "min", "a", 0, 24},
			{"not midnight", "withings", model.QTModerateActivityTime, "min", "b", 8, 24},
			{"partial day", "withings", model.QTModerateActivityTime, "min", "b", 0, 23},
			{"unrelated trackers", "apple_health", model.QTModerateActivityTime, "min", "b", 0, 24},
			{"dietary", "apple_health", "protein", "g", "a", 0, 23},
			{"insulin", "apple_health", "insulin_delivery", "IU", "b", 0, 24},
			{"not an activity total", "withings", "water", "mL", "b", 0, 24},
		} {
			day := localTime(t, "2026-05-04 00:00").AddDate(0, 0, i)
			start := day.Add(time.Duration(c.startHour) * time.Hour)
			var samples []model.QuantitySample
			for j, device := range []string{"a", c.secondDevice} {
				hours := []int{c.firstHours, 24}[j]
				samples = append(samples, model.QuantitySample{
					Provider: c.provider, SourceName: c.provider, DeviceID: device, QuantityType: c.qt, Unit: c.unit,
					StartDate: start, EndDate: start.Add(time.Duration(hours) * time.Hour), Value: float64(2 + j*2),
					Metadata:    map[string]any{"timezone": statsHome},
					ContentHash: model.ComputeContentHash(map[string]string{"case": c.name, "record": []string{"one", "two"}[j]}),
				})
			}
			write(c.provider, &model.MapResult{QuantitySamples: samples})
			got, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: c.qt, Interval: IntervalDay, Start: day, End: day.AddDate(0, 0, 1)})
			require.NoError(t, err, c.name)
			require.Len(t, got.Buckets, 1, c.name)
			b := got.Buckets[0]
			assert.Equal(t, []float64{6, 2, 3, 2, 4}, []float64{b.Sum, float64(b.Count), b.Avg, b.Min, b.Max}, c.name)
		}
	})
}

func TestStatsDaysWithingsSkippedMidnight(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		const sourceZone = "America/Santiago"
		_, err := tenant.New(f.pool).SetUserTimezone(ctx, f.tenant, user, sourceZone)
		require.NoError(t, err)
		mapper := withings.New(withings.Options{})
		for device, seconds := range map[string]float64{"tracker_a": 1800, "tracker_b": 2700} {
			mr, err := mapper.Map(connector.RawRecord{
				TenantID: f.tenant.String(), UserID: user.String(), Provider: withings.Slug, DataType: withings.DataTypeActivity,
				Fields: map[string]any{"date": "2026-09-06", "timezone": sourceZone, "deviceid": device, "moderate": seconds},
			})
			require.NoError(t, err)
			require.Len(t, mr.QuantitySamples, 1)
			s := mr.QuantitySamples[0]
			assert.Equal(t, "2026-09-06_moderate_activity_time_"+device, s.ExternalID)
			assert.Equal(t, "2026-09-06T01:00:00-03:00", s.StartDate.Format(time.RFC3339))
			assert.Equal(t, "2026-09-06T23:59:59-03:00", s.EndDate.Format(time.RFC3339))
			// The larger total still has the legacy span until restatement.
			if device == "tracker_b" {
				mr.QuantitySamples[0].StartDate = s.StartDate.Add(-time.Hour)
				mr.QuantitySamples[0].EndDate = s.EndDate.Add(-time.Hour)
			}
			write(withings.Slug, &mr)
		}
		sums, _ := daySumsIn(t, ctx, f, user, model.QTModerateActivityTime, sourceZone, "2026-09-06", "2026-09-06")
		assert.Equal(t, []float64{45}, sums)
		// New York has a normal midnight at the corrected Santiago start.
		const override = "America/New_York"
		before, _ := daySumsIn(t, ctx, f, user, model.QTModerateActivityTime, override, "2026-09-05", "2026-09-05")
		assert.Empty(t, before)
		_, ny := daySumsIn(t, ctx, f, user, model.QTModerateActivityTime, override, "2026-09-06", "2026-09-06")
		require.Equal(t, 1, len(ny.Buckets))
		assert.Equal(t, "2026-09-06T00:00:00-04:00", ny.Buckets[0].Start.Format(time.RFC3339))
		assert.EqualValues(t, 1, ny.Buckets[0].Count)
		assert.True(t, ny.Buckets[0].Sum == 45, "the larger legacy total must win")
		for _, c := range []struct {
			loc  *time.Location
			want string
		}{
			{nil, "2026-09-06T01:00:00-03:00"},
			{time.UTC, "2026-09-06T00:00:00Z"},
			{zone(t, statsHome), "2026-09-05T00:00:00-07:00"},
		} {
			got, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: model.QTModerateActivityTime, Interval: IntervalDay,
				Location: c.loc, Start: localTime(t, "2026-09-05 00:00"), End: localTime(t, "2026-09-07 00:00")})
			require.NoError(t, err)
			require.Len(t, got.Buckets, 1)
			b := got.Buckets[0]
			assert.Equal(t, c.want, b.Start.Format(time.RFC3339))
			assert.Equal(t, 45.0, b.Sum)
			assert.EqualValues(t, 1, b.Count)
		}
	})
}

func TestSealedStatsDayAfterSkippedMidnight(t *testing.T) {
	loc := zone(t, "America/Santiago")
	midnight := time.Date(2026, 9, 7, 0, 0, 0, 0, loc)
	from, to := midnight.Add(-5*time.Minute), midnight.Add(5*time.Minute)
	f := newStatsFixture(t, [2]time.Time{from, to})
	ctx := WithVault(context.Background(), f.v)
	for _, view := range []View{ViewMerged, ViewAll} {
		t.Run(string(view), func(t *testing.T) {
			got, err := SampleStats(ctx, f.pool, f.tenant, f.sealed, StatsQuery{
				Type: "heart_rate", Provider: "oura", Interval: IntervalDay, Location: loc, View: view, Start: from, End: to,
			})
			require.NoError(t, err)
			require.Equal(t, 2, len(got.Buckets))
			assert.Equal(t, "2026-09-06T01:00:00-03:00", got.Buckets[0].Start.Format(time.RFC3339))
			assert.Equal(t, midnight, got.Buckets[1].Start)
			for _, b := range got.Buckets {
				assert.EqualValues(t, 1, b.Count)
			}
		})
	}
}

func TestStatsDaysWithingsTwoHourClockChange(t *testing.T) {
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		loc := zone(t, "Antarctica/Troll")
		for _, date := range []string{"2026-03-29", "2026-10-25"} {
			start, err := time.ParseInLocation(time.DateOnly, date, loc)
			require.NoError(t, err)
			end := start.AddDate(0, 0, 1)
			for device, value := range map[string]float64{"a": 30, "b": 45} {
				id := date + "_" + model.QTStepCount + "_" + device
				write("withings", &model.MapResult{QuantitySamples: []model.QuantitySample{{
					Provider: "withings", SourceName: "Withings", DeviceID: device, ExternalID: id,
					QuantityType: model.QTStepCount, Value: value, Unit: "count", StartDate: start, EndDate: end.Add(-time.Second),
					Metadata: map[string]any{"timezone": loc.String()}, ContentHash: model.ComputeContentHash(map[string]string{"id": id}),
				}}})
			}
			got, err := SampleStats(ctx, f.pool, f.tenant, user, StatsQuery{Type: model.QTStepCount, Interval: IntervalDay,
				Location: zone(t, "Asia/Tokyo"), Start: start, End: end})
			require.NoError(t, err)
			require.Len(t, got.Buckets, 1)
			assert.Equal(t, 45.0, got.Buckets[0].Sum, date)
			assert.EqualValues(t, 1, got.Buckets[0].Count, date)
		}
	})
}

// deviceRecord is a record of a source without a bundle id, whose local day is that of tz.
func deviceRecord(provider, qt, unit, device, tz string, from, to time.Time, v float64) model.QuantitySample {
	return model.QuantitySample{Provider: provider, SourceName: provider, DeviceID: device, QuantityType: qt, Unit: unit, Value: v,
		StartDate: from, EndDate: to, Metadata: map[string]any{"timezone": tz},
		ContentHash: model.ComputeContentHash(map[string]string{"type": qt, "device": device, "from": from.String(), "to": to.String()})}
}

// daySumsIn asks for the days of qt from first to last, both included, in the zone called name ("" for none).
func daySumsIn(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, qt, name, first, last string) ([]float64, Stats) {
	t.Helper()
	q := StatsQuery{Type: qt, Interval: IntervalDay}
	loc := zone(t, statsHome)
	if name != "" {
		loc = zone(t, name)
		q.Location = loc
	}
	noon := func(day string) time.Time {
		at, err := time.ParseInLocation("2006-01-02 15:04", day+" 12:00", loc)
		require.NoError(t, err)
		return at
	}
	q.Start, q.End = noon(first), noon(last)
	got, err := SampleStats(ctx, f.pool, f.tenant, user, q)
	require.NoError(t, err)
	var sums []float64
	for _, b := range got.Buckets {
		sums = append(sums, b.Sum)
	}
	return sums, got
}

// The clocks of Santiago skip the midnight that starts September 6: the day starts at 01:00 and keeps its date.
func TestStatsDaysWithoutAMidnight(t *testing.T) {
	const santiago = "America/Santiago"
	eachStatsUser(t, func(t *testing.T, ctx context.Context, f statsFixture, user uuid.UUID, write writeStats) {
		_, err := tenant.New(f.pool).SetUserTimezone(ctx, f.tenant, user, santiago)
		require.NoError(t, err)
		loc := zone(t, santiago)
		day := func(d, hour, minute int) time.Time { return time.Date(2026, 9, d, hour, minute, 0, 0, loc) }
		var recs []model.QuantitySample
		for _, c := range []struct{ qt, unit string }{{model.QTStepCount, "count"}, {"apple_exercise_time", "min"}} {
			recs = append(recs, deviceRecord("apple_health", c.qt, c.unit, "", santiago, day(5, 10, 0), day(5, 10, 10), 10),
				deviceRecord("apple_health", c.qt, c.unit, "", santiago, day(5, 23, 30), day(5, 23, 40), 7),
				deviceRecord("apple_health", c.qt, c.unit, "", santiago, day(6, 10, 0), day(6, 10, 10), 20))
		}
		write("apple_health", &model.MapResult{QuantitySamples: recs})
		for _, qt := range []string{model.QTStepCount, "apple_exercise_time"} {
			sums, st := daySumsIn(t, ctx, f, user, qt, santiago, "2026-09-05", "2026-09-06")
			assert.Equal(t, []float64{17, 20}, sums, qt)
			assert.Equal(t, "2026-09-06T01:00:00-03:00", st.Buckets[len(st.Buckets)-1].Start.Format(time.RFC3339), qt)
			before, _ := daySumsIn(t, ctx, f, user, qt, santiago, "2026-09-05", "2026-09-05")
			assert.Equal(t, []float64{17}, before, "%s: the last hour of the 5th", qt)
		}
		frame, err := twinDays(ctx, f.pool, f.tenant, user, TwinQuery{Now: day(7, 9, 0), Location: loc})
		require.NoError(t, err)
		for back, want := range map[int]float64{1: 20, 2: 17} {
			assert.InDelta(t, want, frame.days[twinDaysBack-1-back][twin.ActiveMinutes], 0, "%d days back", back)
		}
	})
}
