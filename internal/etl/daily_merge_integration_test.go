// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

func stepsBetween(from, to string, v float64, src, tz string) string {
	return line(map[string]any{"type": "step_count", "value": v, "unit": "count", "start": from, "end": to, "source": src, "tz": tz})
}

// recordMap is quantityMap for lines that can also name a record ("id"), a device
// ("device") and a deletion ("delete": the id).
func recordMap(aliased bool) func(connector.RawRecord) (model.MapResult, error) {
	return func(r connector.RawRecord) (model.MapResult, error) {
		if id, ok := r.Fields["delete"].(string); ok {
			return model.MapResult{Deletions: []model.Deletion{{Provider: r.Provider, ExternalID: id}}, AliasExternalIDs: aliased}, nil
		}
		mr, err := quantityMap(r)
		if err == nil {
			s := &mr.QuantitySamples[0]
			s.ExternalID, _ = r.Fields["id"].(string)
			if s.DeviceID, _ = r.Fields["device"].(string); s.DeviceID != "" {
				s.ContentHash += s.DeviceID
			}
			mr.AliasExternalIDs = aliased
		}
		return mr, err
	}
}

// The watch charges in the evening: its day is completed by the phone, whatever arrives first.
func TestDerivedDayMergesWatchAndPhone(t *testing.T) {
	watch := []string{stepsBetween("2026-05-10T06:00:00Z", "2026-05-10T12:00:00Z", 4000, "Apple Watch", "Europe/Paris")}
	phone := []string{
		stepsBetween("2026-05-10T07:00:00Z", "2026-05-10T09:00:00Z", 3500, "iPhone", "Europe/Paris"),
		stepsBetween("2026-05-10T16:00:00Z", "2026-05-10T17:00:00Z", 5500, "iPhone", "Europe/Paris"),
	}
	for name, order := range map[string][][]string{"watch first": {watch, phone}, "phone first": {phone, watch}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.register("apple_health", quantityMap)
			for _, part := range order {
				e.process(e.upload(e.tenant, e.user, "apple_health", "step_count", part...))
			}
			assert.Equal(t, []daySteps{{"2026-05-10", 9500}}, e.dailySteps("apple_health"))
		})
	}
}

// A user who prefers another source sees the day change without a new upload.
func TestDerivedDayFollowsANewOrder(t *testing.T) {
	e := newEnv(t)
	e.register("health_connect", func(r connector.RawRecord) (model.MapResult, error) {
		mr, err := quantityMap(r)
		if err == nil {
			mr.QuantitySamples[0].SourceSlug = mr.QuantitySamples[0].SourceName
		}
		return mr, err
	})
	e.process(e.upload(e.tenant, e.user, "health_connect", "step_count",
		stepsBetween("2026-05-10T06:00:00Z", "2026-05-10T12:00:00Z", 4000, "garmin", "Europe/Paris"),
		stepsBetween("2026-05-10T06:00:00Z", "2026-05-10T12:00:00Z", 4600, "xiaomi", "Europe/Paris")))
	assert.Equal(t, []daySteps{{"2026-05-10", 4000}}, e.dailySteps("health_connect"))
	_, err := e.restater().Pass(context.Background())
	require.NoError(t, err)

	require.NoError(t, fusion.SavePriorities(context.Background(), e.pool, e.tenant, e.user,
		fusion.Priorities{fusion.GroupActivity: {"xiaomi", "garmin"}}))
	_, err = e.restater().Pass(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []daySteps{{"2026-05-10", 4600}}, e.dailySteps("health_connect"))
}

// A record that crosses midnight hides those of another source on both sides of it, in either order of arrival.
func TestDerivedDayAcrossMidnight(t *testing.T) {
	const paris = "Europe/Paris"
	for name, c := range map[string]struct {
		watch, phone string
		want         []daySteps
	}{
		"into the next day": {
			stepsBetween("2026-05-09T21:50:00Z", "2026-05-09T22:10:00Z", 100, "Apple Watch", paris),
			stepsBetween("2026-05-09T22:05:00Z", "2026-05-09T22:15:00Z", 90, "iPhone", paris),
			[]daySteps{{"2026-05-09", 100}, {"2026-05-10", 500}}},
		"from the day before": {
			stepsBetween("2026-05-09T22:05:00Z", "2026-05-09T22:15:00Z", 90, "Apple Watch", paris),
			stepsBetween("2026-05-09T21:50:00Z", "2026-05-09T22:10:00Z", 100, "iPhone", paris),
			[]daySteps{{"2026-05-09", 40}, {"2026-05-10", 590}}},
	} {
		rest := []string{stepsBetween("2026-05-10T08:00:00Z", "2026-05-10T09:00:00Z", 500, "iPhone", paris)}
		if name == "from the day before" {
			rest = append(rest, stepsBetween("2026-05-09T08:00:00Z", "2026-05-09T09:00:00Z", 40, "iPhone", paris))
		}
		for _, order := range [][]string{{c.phone, c.watch}, {c.watch, c.phone}} {
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.register("apple_health", quantityMap)
				e.process(e.upload(e.tenant, e.user, "apple_health", "step_count", rest...))
				for _, l := range order {
					e.process(e.upload(e.tenant, e.user, "apple_health", "step_count", l))
				}
				assert.Equal(t, c.want, e.dailySteps("apple_health"))
			})
		}
	}
}

// On a day of travel each record counts on its own local date, and a record of one zone hides that of another.
func TestDerivedDayOfTwoZones(t *testing.T) {
	lines := []string{
		stepsBetween("2026-05-10T09:00:00Z", "2026-05-10T10:00:00Z", 1000, "Apple Watch", "Europe/Paris"),
		stepsBetween("2026-05-09T16:00:00Z", "2026-05-09T17:00:00Z", 700, "Apple Watch", "Asia/Tokyo"), // the 10th there
		// The phone still counts in Paris, where it is the 9th.
		stepsBetween("2026-05-09T16:30:00Z", "2026-05-09T17:30:00Z", 650, "iPhone", "Europe/Paris"),
		stepsBetween("2026-05-09T10:00:00Z", "2026-05-09T11:00:00Z", 30, "iPhone", "Europe/Paris"),
	}
	for shift := range lines {
		e := newEnv(t)
		e.register("apple_health", quantityMap)
		for i := range lines {
			e.process(e.upload(e.tenant, e.user, "apple_health", "step_count", lines[(i+shift)%len(lines)]))
		}
		assert.Equal(t, []daySteps{{"2026-05-09", 30}, {"2026-05-10", 1700}}, e.dailySteps("apple_health"))
	}
}

// The day is read again in the zone of its last upload: a record of another zone dated on it still meets what
// hides it, long before midnight in that zone.
func TestDerivedDayHidesARecordOfAnotherZone(t *testing.T) {
	lines := []string{
		stepsBetween("2026-05-09T16:00:00Z", "2026-05-09T17:00:00Z", 700, "Apple Watch", "Europe/Paris"),
		stepsBetween("2026-05-09T16:30:00Z", "2026-05-09T16:50:00Z", 650, "iPhone", "Asia/Tokyo"), // the 10th there
		stepsBetween("2026-05-10T09:00:00Z", "2026-05-10T10:00:00Z", 1000, "iPhone", "Europe/Paris"),
	}
	for shift := range lines {
		e := newEnv(t)
		e.register("apple_health", quantityMap)
		for i := range lines {
			e.process(e.upload(e.tenant, e.user, "apple_health", "step_count", lines[(i+shift)%len(lines)]))
		}
		assert.Equal(t, []daySteps{{"2026-05-09", 700}, {"2026-05-10", 1000}}, e.dailySteps("apple_health"))
	}
}

// A deleted record gives back what it hid, on its day and on the day before.
func TestDerivedDayAfterADeletion(t *testing.T) {
	for _, aliased := range []bool{false, true} {
		t.Run(fmt.Sprintf("aliased %t", aliased), func(t *testing.T) {
			e := newEnv(t)
			e.register("apple_health", recordMap(aliased))
			rec := func(id, from, to string, v float64, src string) string {
				return line(map[string]any{"id": id, "type": "step_count", "value": v, "unit": "count", "start": from, "end": to, "source": src, "tz": "Europe/Paris"})
			}
			e.process(e.upload(e.tenant, e.user, "apple_health", "step_count",
				rec("p1", "2026-05-09T21:50:00Z", "2026-05-09T22:10:00Z", 100, "iPhone"),
				rec("p2", "2026-05-10T08:00:00Z", "2026-05-10T09:00:00Z", 500, "iPhone"),
				rec("w1", "2026-05-09T22:05:00Z", "2026-05-10T10:00:00Z", 900, "Apple Watch")))
			require.Equal(t, []daySteps{{"2026-05-10", 900}}, e.dailySteps("apple_health"))
			e.process(e.upload(e.tenant, e.user, "apple_health", "step_count", `{"delete":"w1"}`))
			assert.Equal(t, []daySteps{{"2026-05-09", 100}, {"2026-05-10", 500}}, e.dailySteps("apple_health"))
		})
	}
}

// A total sent again with another value and another zone leaves the day it was on.
func TestDerivedDayFollowsACorrectedZone(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2026, 5, 10, 2, 0, 0, 0, time.UTC)
		write := func(v float64, tz string) {
			acc := &model.MapResult{QuantitySamples: []model.QuantitySample{{Provider: "dev", QuantityType: model.QTStepCount, Value: v,
				Unit: "count", StartDate: at, EndDate: at.Add(time.Hour), Metadata: map[string]any{MetadataTimezone: tz},
				ContentHash: "one", Replaceable: true}}}
			e.writeMode(e.user, acc)
			e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
		}
		write(1000, "UTC")
		require.Equal(t, []daySteps{{"2026-05-10", 1000}}, e.dailySteps("dev"))
		write(1100, "America/Los_Angeles")
		assert.Equal(t, []daySteps{{"2026-05-09", 1100}}, e.dailySteps("dev"))
	})
}

// Two devices of one provider that share a name each keep the whole day: the day takes one, not their sum.
func TestDerivedDayOfTwoDevicesOfOneProvider(t *testing.T) {
	for _, first := range []string{"dev-1", "dev-2"} {
		e := newEnv(t)
		e.register("withings", recordMap(false))
		total := func(qt, unit string, v float64, device string) string {
			return line(map[string]any{"type": qt, "value": v, "unit": unit, "start": "2026-05-09T22:00:00Z", "end": "2026-05-10T22:00:00Z",
				"source": "Withings", "device": device, "tz": "Europe/Paris"})
		}
		of := map[string][]string{
			"dev-1": {total("step_count", "count", 900, "dev-1"), total("total_energy_burned", "kcal", 2500, "dev-1")},
			"dev-2": {total("step_count", "count", 9000, "dev-2"), total("total_energy_burned", "kcal", 2100, "dev-2")},
		}
		second := map[string]string{"dev-1": "dev-2", "dev-2": "dev-1"}[first]
		e.process(e.upload(e.tenant, e.user, "withings", "activity", of[first]...))
		e.process(e.upload(e.tenant, e.user, "withings", "activity", of[second]...))
		assert.Equal(t, []daySteps{{"2026-05-10", 9000}}, e.dailySteps("withings"))
		assert.EqualValues(t, 2500, e.openedScalar(`SELECT total_kcal::int FROM ohs_data.daily_summaries WHERE user_id = $1`, e.user))
	}
}

func (e *env) openedScalar(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	require.NoError(e.t, e.read().QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

// A day with a summary from its provider gets no derived row, and its records still hide those of the day before.
func TestDerivedDayBesideAProviderSummary(t *testing.T) {
	e := newEnv(t)
	own := 4321
	e.register("dev", func(r connector.RawRecord) (model.MapResult, error) {
		if _, ok := r.Fields["summary"]; ok {
			return model.MapResult{DailySummaries: []model.DailySummary{{UserID: r.UserID, Provider: "dev",
				SummaryDate: time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC), StepCount: &own, ContentHash: "own"}}}, nil
		}
		return quantityMap(r)
	})
	e.process(e.upload(e.tenant, e.user, "dev", "daily", `{"summary":true}`))
	e.process(e.upload(e.tenant, e.user, "dev", "steps",
		stepsBetween("2026-05-09T08:00:00Z", "2026-05-09T09:00:00Z", 40, "phone", "UTC"),
		stepsBetween("2026-05-09T23:50:00Z", "2026-05-10T00:10:00Z", 100, "phone", "UTC")))
	require.Equal(t, []daySteps{{"2026-05-09", 140}, {"2026-05-10", own}}, e.dailySteps("dev"))
	e.process(e.upload(e.tenant, e.user, "dev", "steps",
		stepsBetween("2026-05-10T00:05:00Z", "2026-05-10T00:15:00Z", 90, "watch", "UTC")))
	assert.Equal(t, []daySteps{{"2026-05-09", 40}, {"2026-05-10", own}}, e.dailySteps("dev"))
}

// The steps of a derived day are the sum of the merged samples dated on it.
func TestDerivedDayEqualsMergedSamples(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		ctx := context.Background()
		rnd := rand.New(rand.NewPCG(7, 7))
		paris, err := time.LoadLocation("Europe/Paris")
		require.NoError(t, err)
		first := time.Date(2026, 3, 26, 0, 0, 0, 0, paris) // the clocks change on the 29th
		acc := &model.MapResult{}
		for i := range 300 {
			at := first.Add(time.Duration(rnd.IntN(6*24*60)) * time.Minute)
			src := []string{"Apple Watch", "iPhone"}[rnd.IntN(2)]
			acc.QuantitySamples = append(acc.QuantitySamples, model.QuantitySample{Provider: "dev", QuantityType: model.QTStepCount,
				Value: float64(rnd.IntN(900)), Unit: "count", StartDate: at.UTC(), EndDate: at.Add(time.Duration(rnd.IntN(91)) * time.Minute).UTC(),
				SourceName: src, Metadata: map[string]any{MetadataTimezone: "Europe/Paris"}, ContentHash: fmt.Sprintf("r%d", i)})
		}
		e.writeMode(e.user, acc)
		e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))

		want := map[string]int{}
		require.NoError(t, read.EachSample(vault.NewContext(ctx, e.v), e.pool, e.tenant, e.user, read.Query{Type: model.QTStepCount}, func(ss []read.Sample) error {
			for _, s := range ss {
				want[s.StartDate.In(paris).Format(time.DateOnly)] += int(s.Value)
			}
			return nil
		}))
		require.GreaterOrEqual(t, len(want), 6)
		got := map[string]int{}
		for _, d := range e.dailySteps("dev") {
			got[d.day] = d.steps
		}
		assert.Equal(t, want, got)
	})
}

// A derived day says which sources are behind a total, inside its sealed value only.
func TestDerivedDayKeepsItsSources(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2026, 5, 10, 6, 0, 0, 0, time.UTC)
		rec := func(h int, v float64, src string) model.QuantitySample {
			return model.QuantitySample{Provider: "dev", QuantityType: model.QTStepCount, Value: v, Unit: "count",
				StartDate: at.Add(time.Duration(h) * time.Hour), EndDate: at.Add(time.Duration(h+1) * time.Hour), SourceName: src,
				Metadata: map[string]any{MetadataTimezone: "Europe/Paris"}, ContentHash: fmt.Sprintf("%s%d", src, h)}
		}
		acc := &model.MapResult{QuantitySamples: []model.QuantitySample{rec(0, 3000, "Apple Watch"), rec(0, 2900, "iPhone"), rec(9, 1000, "iPhone")}}
		e.writeMode(e.user, acc)
		e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))

		var md struct {
			Timezone string              `json:"timezone"`
			Totals   map[string]DayTotal `json:"totals"`
		}
		var raw []byte
		require.NoError(t, e.read().QueryRow(context.Background(), `SELECT metadata FROM ohs_data.daily_summaries WHERE tenant_id = $2 AND user_id = $1`, e.user, e.tenant).Scan(&raw))
		require.NoError(t, json.Unmarshal(raw, &md))
		assert.Equal(t, "Europe/Paris", md.Timezone)
		assert.Equal(t, map[string]DayTotal{model.QTStepCount: {Value: 4000, Unknown: true, Records: 2, Min: 1000, Max: 3000, Sources: []DaySource{
			{Source: "dev", Name: "Apple Watch", Worn: true, Share: 0.75}, {Source: "dev", Name: "iPhone", Share: 0.25}}}}, md.Totals)
		if !e.clear {
			assert.EqualValues(t, 0, e.stored(`SELECT num_nonnulls(step_count, active_kcal, total_kcal, distance_m, floors_climbed, metadata)
				FROM ohs_data.daily_summaries WHERE tenant_id = $2 AND user_id = $1`, e.user, e.tenant), "no figure in a clear column")
			assert.EqualValues(t, 1, e.stored(`SELECT count(*) FROM ohs_data.daily_summaries WHERE tenant_id = $2 AND user_id = $1 AND sealed IS NOT NULL`, e.user, e.tenant))
		}
	})
}

// Records of three sources in three zones, across midnight and changes of the clocks, some as long as a day,
// arrive in parts in any order, and some are deleted. After each part every stored day is what a derivation of
// all the days gives, and at the end what the naive reference gives.
func TestDerivedDaysDoNotDependOnArrival(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		rnd := rand.New(rand.NewPCG(11, 3))
		first := time.Date(2026, 3, 26, 0, 0, 0, 0, time.UTC)
		sources := []string{"Apple Watch", "iPhone", "Scale"}
		zones := []string{"Europe/Paris", "Europe/Paris", "Europe/Paris", "Asia/Tokyo", "America/Los_Angeles", ""}
		minutes := []int{0, 5, 30, 90, 90, 600, 1440}
		// Few totals of steps, so that days with one and days on their intervals sit side by side.
		types := []string{model.QTActiveEnergyBurned, model.QTActiveEnergyBurned, model.QTStepCountIntraday, model.QTStepCountIntraday,
			model.QTStepCountIntraday, model.QTStepCountIntraday, model.QTStepCount}
		all := map[dayKey]*time.Location{}
		for d := -3; d < 11; d++ {
			all[dayKey{provider: "dev", day: first.AddDate(0, 0, d)}] = time.UTC
		}
		var want []string
		for round := range 3 {
			var recs []model.QuantitySample
			for i := range 70 {
				at := first.Add(time.Duration(rnd.IntN(7*24*12)) * 5 * time.Minute)
				md := map[string]any{}
				if z := zones[rnd.IntN(len(zones))]; z != "" {
					md[MetadataTimezone] = z
				}
				id := fmt.Sprintf("r%d-%d", round, i)
				recs = append(recs, model.QuantitySample{Provider: "dev", QuantityType: types[rnd.IntN(len(types))], Value: float64(1 + rnd.IntN(900)),
					Unit: "count", StartDate: at, EndDate: at.Add(time.Duration(minutes[rnd.IntN(len(minutes))]) * time.Minute),
					SourceName: sources[rnd.IntN(len(sources))], Metadata: md, ContentHash: id, ExternalID: id})
			}
			for i := range 30 { // the figures of the heart, a few on a date their provider names
				at := first.Add(time.Duration(rnd.IntN(7*24*12)) * 5 * time.Minute)
				md := map[string]any{MetadataTimezone: zones[rnd.IntN(5)]}
				if rnd.IntN(4) == 0 {
					md[model.MetadataSummaryDate] = at.AddDate(0, 0, rnd.IntN(4)-2).Format(time.DateOnly)
				}
				id := fmt.Sprintf("h%d-%d", round, i)
				recs = append(recs, model.QuantitySample{Provider: "dev", QuantityType: []string{model.QTRestingHeartRate, model.QTHRVRMSSD}[rnd.IntN(2)],
					Value: float64(400+rnd.IntN(400)) / 10, Unit: "bpm", StartDate: at, EndDate: at.Add(time.Duration(minutes[rnd.IntN(len(minutes))]) * time.Minute),
					SourceName: sources[rnd.IntN(len(sources))], Metadata: md, ContentHash: id, ExternalID: id})
			}
			for i := range 30 { // windows of HRV, of one source more often than not, beside the nights above
				at := first.Add(time.Duration(rnd.IntN(7*24*12)) * 5 * time.Minute)
				id := fmt.Sprintf("w%d-%d", round, i)
				recs = append(recs, model.QuantitySample{Provider: "dev", QuantityType: model.QTHRVRMSSD, Value: float64(400+rnd.IntN(400)) / 10, Unit: "ms",
					StartDate: at, EndDate: at.Add(time.Duration(rnd.IntN(2)*5) * time.Minute), SourceName: sources[rnd.IntN(5)/2],
					Metadata: map[string]any{MetadataTimezone: zones[rnd.IntN(5)]}, ContentHash: id, ExternalID: id})
			}
			for order := range 2 {
				user := e.newUser(e.tenant)
				rnd.Shuffle(len(recs), func(i, j int) { recs[i], recs[j] = recs[j], recs[i] })
				write := func(acc *model.MapResult) {
					e.writeMode(user, acc)
					e.deriveWith(user, deriveDailySummaries, touchedDays(e.modeScope(user), acc))
					n, _ := e.deriveWith(user, deriveDailySummaries, all)
					require.Zero(t, n, "a day was left as it was, round %d", round)
				}
				for part := range slices.Chunk(recs, 4) {
					write(&model.MapResult{QuantitySamples: slices.Clone(part)})
				}
				for i := range 6 {
					write(&model.MapResult{Deletions: []model.Deletion{{Provider: "dev", ExternalID: fmt.Sprintf("r%d-%d", round, i)},
						{Provider: "dev", ExternalID: fmt.Sprintf("h%d-%d", round, i)}}})
				}
				got := e.summaries(user)
				if order == 0 {
					want = got
					require.Greater(t, len(want), 6)
				} else {
					require.Equal(t, want, got, "round %d", round)
				}
				n, _ := e.deriveWith(user, perDayDerive, all)
				require.Zero(t, n, "the reference gives other figures, round %d", round)
			}
		}
	})
}

// A deleted or erased user has no days, and a user without any additive record takes no part.
func TestRestateDaysWithoutRecords(t *testing.T) {
	e := newEnv(t)
	assert.Equal(t, 1, e.pass())
	assert.Zero(t, e.count("daily_summaries"))
}

// The pass writes the stored days again, two providers and two years of them, goes on where it was cut, cuts a
// dense month in days, and changes nothing the second time.
func TestRestateDays(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		defer func(n int) { daysDense = n }(daysDense)
		daysDense = 40
		steps := func(provider string, at time.Time, v float64, src string) model.QuantitySample {
			return model.QuantitySample{Provider: provider, QuantityType: model.QTStepCount, Value: v, Unit: "count", StartDate: at.UTC(),
				EndDate: at.Add(time.Hour).UTC(), SourceName: src, ContentHash: provider + src + at.String()}
		}
		acc := &model.MapResult{}
		for _, d := range []time.Time{time.Date(2024, 1, 31, 23, 0, 0, 0, time.UTC), time.Date(2025, 12, 3, 10, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} {
			for _, p := range []string{"alpha", "beta"} {
				acc.QuantitySamples = append(acc.QuantitySamples, steps(p, d, 400, "watch"), steps(p, d, 700, "phone"), steps(p, d.Add(5*time.Hour), 50, "phone"))
			}
		}
		for d := range 30 { // alpha has a dense month
			acc.QuantitySamples = append(acc.QuantitySamples, steps("alpha", time.Date(2025, 4, 1+d, 8, 0, 0, 0, time.UTC), 10, "watch"),
				steps("alpha", time.Date(2025, 4, 1+d, 8, 0, 0, 0, time.UTC), 30, "phone"))
		}
		e.writeMode(e.user, acc)
		days := touchedDays(e.modeScope(e.user), acc)
		e.deriveWith(e.user, deriveDailySummaries, days)
		want := e.summaries(e.user)
		require.Len(t, want, len(days))

		// As an older version left them: a wrong figure, a day without a row, a day whose samples are gone.
		e.exec(`DELETE FROM ohs_data.daily_summaries WHERE user_id = $1 AND summary_date IN ('2025-04-11', '2024-02-01')`, e.user)
		gone := time.Date(2025, 8, 5, 0, 0, 0, 0, time.UTC)
		sc := e.modeScope(e.user)
		for _, day := range []time.Time{gone, time.Date(2025, 12, 3, 0, 0, 0, 0, time.UTC)} {
			ctx := context.Background()
			tx, err := e.pool.Begin(ctx)
			require.NoError(t, err)
			k := dayKey{provider: "beta", day: day}
			_, err = tx.Exec(ctx, derivedDrop, sc.tenant, sc.user, []string{derivedHash(sc, k.provider, k.day)}, []time.Time{day})
			require.NoError(t, err)
			row, err := dailyShape.finish(sc, derivedRow(sc, k, time.UTC, derivedHash(sc, k.provider, k.day), map[string]DayTotal{model.QTStepCount: {Value: 9999}}, nil))
			require.NoError(t, err)
			columns := dailyShape.columns(sc)
			_, err = tx.Exec(ctx, insertHead(tDaily, columns)+placeholders(1, len(columns)), row...)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))
		}

		// Cut after each part: the next pass goes on from there.
		var parts []string
		cut := errRestateUsers
		for {
			stop := false
			steps := []restateStep{{"days", func(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
				if stop {
					return "", cut
				}
				stop = true
				next, err := restateDays(ctx, tx, sc, after)
				parts = append(parts, next)
				return next, err
			}}}
			if _, err := e.restater().pass(context.Background(), steps); err == nil {
				break
			}
			require.Less(t, len(parts), 60)
			e.exec(`UPDATE ohs_sync.restates SET retry_at = NULL`)
		}
		assert.Equal(t, want, e.summaries(e.user))
		assert.Equal(t, []string{"alpha|2024-01", "beta|2024-01", "alpha|2024-02", "beta|2024-02"}, parts[:4])
		// The dense month goes by days until what is left of it is not dense.
		assert.Contains(t, parts, "alpha|2025-04-01")
		assert.Contains(t, parts, "alpha|2025-04-10")
		assert.Contains(t, parts, "alpha|2025-04")
		assert.Contains(t, parts, "beta|2025-08")
		assert.Equal(t, []string{"alpha|2026-01", "beta|2026-01", ""}, parts[len(parts)-3:])

		version := func() string {
			return e.asStored(`SELECT string_agg(xmin::text || ctid::text, ',' ORDER BY id) FROM ohs_data.daily_summaries WHERE user_id = $1`, e.user)
		}
		before := version()
		e.exec(`DELETE FROM ohs_sync.restates`)
		assert.Equal(t, 1, e.pass())
		assert.Equal(t, before, version(), "a second pass writes nothing")
	})
}
