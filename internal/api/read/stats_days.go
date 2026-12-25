// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/civil"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/withingsday"
)

// The merged days of the types that add up.
//
// The best ranked source of a day is not the total of the day: a watch taken off at
// three in the afternoon leaves the rest to the phone. Such a day is the sum of the
// merged records. Daily already holds it for the types of dailyFigure in the user's own
// days, so those are read there and the two answers agree. Any other type, or another
// time zone, is summed here from the merged records.

// addsUp says, for each quantity type stored in a unit of a count, an energy, a distance,
// a duration, a mass or a volume, whether its values are parts of a total. A type that is
// not in it does not add up (TestAddsUp keeps it complete).
var addsUp = map[string]bool{
	model.QTStepCount:               true,
	model.QTStepCountIntraday:       true,
	model.QTFlightsClimbed:          true,
	model.QTActiveEnergyBurned:      true,
	model.QTActiveEnergyIntraday:    true,
	model.QTBasalEnergyBurned:       true,
	model.QTTotalEnergyBurned:       true,
	model.QTDistanceWalkingRunning:  true,
	model.QTDistanceWalkRunIntday:   true,
	"distance_cycling":              true,
	"distance_swimming":             true,
	"distance_wheelchair":           true,
	"distance_downhill_snow_sports": true,
	"distance_cross_country_skiing": true,
	"distance_paddle_sports":        true,
	"distance_rowing":               true,
	"distance_skating_sports":       true,
	"elevation_gain":                true,
	"push_count":                    true,
	"swimming_stroke_count":         true,
	"nike_fuel":                     true,

	"apple_exercise_time":        true,
	"apple_move_time":            true,
	"apple_stand_time":           true,
	"time_in_daylight":           true,
	model.QTLightActivityTime:    true,
	model.QTModerateActivityTime: true,
	model.QTVigorousActivityTime: true,
	model.QTSedentaryTime:        true,
	model.QTStressHighTime:       true,
	model.QTRecoveryHighTime:     true,

	"number_of_alcoholic_beverages": true,
	"number_of_times_fallen":        true,
	"inhaler_usage":                 true,
	"insulin_delivery":              true,

	// Measures of a length, and a figure of the night.
	"running_stride_length":                 false,
	"walking_step_length":                   false,
	"six_minute_walk_test_distance":         false,
	"underwater_depth":                      false,
	"apple_sleeping_breathing_disturbances": false,
}

// AddsUp reports whether the values of a quantity type are parts of a total.
func AddsUp(quantityType string) bool {
	if adds, ok := addsUp[quantityType]; ok {
		return adds
	}
	// What was eaten and drunk, should a source send it as a sample.
	_, nutrient := model.NutrientUnit(quantityType)
	return nutrient
}

// dailyFigure returns the position in dailyFields of the figure that is the total of a
// quantity type that adds up, -1 when Daily has none.
func dailyFigure(quantityType string) int {
	for i, f := range dailyFields {
		if f.metric == quantityType && AddsUp(quantityType) {
			return i
		}
	}
	return -1
}

// dayStats is SampleStats for the merged days of a type that adds up. start and end are
// midnights in loc.
func dayStats(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q StatsQuery, start, end time.Time, loc *time.Location) (Stats, error) {
	p, err := policy(ctx, db, tenantID, userID, Query{Policy: q.Policy})
	if err != nil {
		return Stats{}, err
	}
	figure := dailyFigure(q.Type)
	home := loc
	if figure >= 0 && q.Location != nil {
		home, err = UserLocation(ctx, db, tenantID, userID)
		if err != nil {
			return Stats{}, err
		}
	}
	s := Stats{Type: q.Type, Interval: q.Interval, TimeZone: loc.String(), View: ViewMerged, Start: start, End: end, Buckets: []StatsBucket{}}
	// Read consecutive days with the same source together. A winter offset
	// difference cannot change how a summer day is read.
	for start.Before(end) {
		until, summary := statsRun(start, end, loc, home, figure >= 0)
		var buckets []StatsBucket
		if summary {
			buckets, err = summaryDays(ctx, db, tenantID, userID, q, figure, start, until, loc, p)
		} else {
			buckets, err = mergedDays(ctx, db, tenantID, userID, q, start, until, loc, p)
		}
		if err != nil {
			return Stats{}, err
		}
		s.Buckets = append(s.Buckets, buckets...)
		start = until
	}
	if len(s.Buckets) > MaxStatsRows {
		s.Buckets, s.Truncated = s.Buckets[:MaxStatsRows], true
	}
	for i := range s.Buckets {
		s.Buckets[i].Avg = s.Buckets[i].Sum / float64(s.Buckets[i].Count)
	}
	return s, nil
}

// statsRun returns the exclusive end of a run. A daily figure applies
// only if both boundaries of this particular date match the user's.
func statsRun(start, end time.Time, loc, home *time.Location, hasFigure bool) (time.Time, bool) {
	if !hasFigure || loc == home {
		return end, hasFigure
	}
	y, m, d := start.In(loc).Date()
	match := start.Equal(civil.Start(y, m, d, home))
	var summary bool
	for at := start; at.Before(end); {
		d++
		next := civil.Start(y, m, d, loc)
		nextMatch := next.Equal(civil.Start(y, m, d, home))
		if next.After(at) {
			own := match && nextMatch
			if at.Equal(start) {
				summary = own
			} else if own != summary {
				return at, summary
			}
			at = next
		}
		match = nextMatch
	}
	return end, summary
}

// summaryDays reads one figure (a position in dailyFields) of the merged daily summaries.
func summaryDays(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q StatsQuery, figure int,
	start, end time.Time, loc *time.Location, p fusion.Policy) ([]StatsBucket, error) {
	// Noon: where the clocks change at midnight, a day can start an hour from it.
	date := func(midnight time.Time) string { return midnight.Add(12 * time.Hour).In(loc).Format(time.DateOnly) }
	days, err := dailyDays(ctx, db, keysFor(ctx, tenantID, userID), `SELECT s.summary_date FROM ohs_data.daily_summaries s
		WHERE s.tenant_id = $1 AND s.user_id = $2 AND s.summary_date >= $3::date AND s.summary_date < $4::date`,
		[]any{tenantID, userID, date(start), date(end)})
	if err != nil {
		return nil, err
	}
	out := []StatsBucket{}
	for _, rows := range days {
		if q.Provider != "" {
			rows = slices.DeleteFunc(rows, func(r dailyRow) bool { return r.d.Provider != q.Provider })
		}
		owner := dailyOwners(rows, p)[figure]
		if owner < 0 {
			continue
		}
		row := &rows[owner]
		b := StatsBucket{Start: civil.Start(row.day.Year(), row.day.Month(), row.day.Day(), loc), Provider: row.slug, Count: 1}
		switch v := row.d.figures()[figure].(type) {
		case **float64:
			b.Sum = **v
		case **int:
			b.Sum = float64(**v)
		}
		b.Min, b.Max = b.Sum, b.Sum
		if unit, ok := model.StorageUnit(q.Type); ok {
			b.Unit = &unit
		}
		if row.derived {
			var md struct {
				Totals map[string]struct {
					Records  int64
					Min, Max float64
				}
			}
			if json.Unmarshal(row.d.Metadata, &md) == nil {
				if t := md.Totals[q.Type]; t.Records > 0 {
					b.Count, b.Min, b.Max = t.Records, t.Min, t.Max
				}
			}
		}
		out = append(out, b)
	}
	return out, nil
}

// mergedDays sums the merged samples by the day they start in. The best ranked source that
// has one names the day. Records of another unit than its own are left out: they are never added.
func mergedDays(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q StatsQuery,
	start, end time.Time, loc *time.Location, p fusion.Policy) ([]StatsBucket, error) {
	n, err := Query{Type: q.Type, Start: start, End: end, Limit: MaxLimit}.normalize(true)
	if err != nil {
		return nil, err
	}
	// Legacy Withings midnights can fall on either side of the true
	// boundary in the provider's zone. Merge by stored times as usual,
	// then apply [start, end) to the corrected starts below.
	if withingsday.Activity(q.Type) && (q.Provider == "" || q.Provider == "withings") {
		n.Start = start.Add(-24 * time.Hour)
		n.End = end.Add(24 * time.Hour)
	}
	order := p.Order(q.Type)
	type dayUnit struct {
		day  time.Time
		unit string
	}
	days := map[dayUnit]*StatsBucket{}
	// before reports whether the source of a ranks before that of b.
	before := func(a, b *StatsBucket) bool {
		return cmp.Or(cmp.Compare(sourceRank(order, a.slug), sourceRank(order, b.slug)), cmp.Compare(a.worn, b.worn), cmp.Compare(a.key, b.key)) < 0
	}
	combine := func(b, one *StatsBucket) {
		b.Count, b.Sum, b.Min, b.Max = b.Count+one.Count, b.Sum+one.Sum, min(b.Min, one.Min), max(b.Max, one.Max)
		if before(one, b) {
			b.Provider, b.Source, b.slug, b.worn, b.key = one.Provider, one.Source, one.slug, one.worn, one.key
		}
	}
	add := func(one *StatsBucket) {
		k := dayUnit{one.Start, firstText(one.Unit)}
		if b := days[k]; b != nil {
			combine(b, one)
		} else {
			days[k] = one
		}
	}
	// A device never competes with itself. Keep its contributions together
	// across sweep batches, then compare devices covering the same source day.
	type totalKey struct {
		start, end         int64
		slug, source, unit string
	}
	zones := map[string]*time.Location{"": time.UTC}
	totals := map[totalKey]map[string]*StatsBucket{}
	var keys []totalKey
	s := newSweep(p, n, func(samples []Sample) error {
		for i := range samples {
			r := &samples[i]
			at, next, total := withingsSpan(r, zones)
			if !total {
				at = r.StartDate
			}
			if at.Before(start) || !at.Before(end) {
				continue
			}
			y, m, d := at.In(loc).Date()
			one := StatsBucket{Start: civil.Start(y, m, d, loc), Provider: r.Provider, Unit: r.Unit, Count: 1, Sum: r.Value, Min: r.Value, Max: r.Value,
				Source: firstText(r.SourceBundleID, r.SourceName, r.Device), slug: firstText(r.Source, &r.Provider)}
			if !model.Worn(one.slug, deviceTypeOf(r.Metadata), firstText(r.ProductType), firstText(r.DeviceModel), firstText(r.SourceName)) {
				one.worn = 1
			}
			one.key = one.Provider + "|" + one.Source
			if !total || deref(r.Device) == "" {
				add(&one)
				continue
			}
			key := totalKey{at.UnixMicro(), next.UnixMicro(), one.slug, one.Source, firstText(one.Unit)}
			if totals[key] == nil {
				keys = append(keys, key)
				totals[key] = map[string]*StatsBucket{}
			}
			if b := totals[key][*r.Device]; b != nil {
				combine(b, &one)
			} else {
				totals[key][*r.Device] = &one
			}
		}
		return nil
	})
	s.provider = q.Provider
	if err := s.all(ctx, db, tenantID, userID); err != nil {
		return nil, err
	}
	for _, key := range keys {
		var best string
		for device, b := range totals[key] {
			if prev := totals[key][best]; prev == nil || b.Sum > prev.Sum || (b.Sum == prev.Sum && device < best) {
				best = device
			}
		}
		add(totals[key][best])
	}
	all := make([]*StatsBucket, 0, len(days))
	for _, b := range days {
		all = append(all, b)
	}
	slices.SortFunc(all, func(a, b *StatsBucket) int {
		if c := a.Start.Compare(b.Start); c != 0 {
			return c
		}
		if before(a, b) {
			return -1
		}
		if before(b, a) {
			return 1
		}
		return cmp.Compare(firstText(a.Unit), firstText(b.Unit))
	})
	out := []StatsBucket{}
	for _, b := range all {
		if len(out) > 0 && out[len(out)-1].Start.Equal(b.Start) {
			continue
		}
		b.slug, b.worn, b.key = "", 0, ""
		out = append(out, *b)
	}
	return out, nil
}

// withingsSpan checks the provider day independently of the requested zone.
func withingsSpan(r *Sample, zones map[string]*time.Location) (time.Time, time.Time, bool) {
	if r.Provider != "withings" || r.EndDate == nil || !withingsday.Activity(r.Type) {
		return time.Time{}, time.Time{}, false
	}
	var md struct{ Timezone string }
	if len(r.Metadata) > 0 && json.Unmarshal(r.Metadata, &md) != nil {
		return time.Time{}, time.Time{}, false
	}
	loc, ok := zones[md.Timezone]
	if !ok && md.Timezone != "Local" {
		loc, _ = time.LoadLocation(md.Timezone)
		zones[md.Timezone] = loc
	}
	if loc == nil {
		return time.Time{}, time.Time{}, false
	}
	if id := deref(r.ExternalID); id != "" {
		return withingsday.Span(id, r.Type, deref(r.Device), r.StartDate, *r.EndDate, loc)
	}
	start := r.StartDate.In(loc)
	y, m, d := start.Date()
	next := civil.Start(y, m, d+1, loc)
	return start, next, start.Equal(civil.Start(y, m, d, loc)) && (r.EndDate.Equal(next) || r.EndDate.Equal(next.Add(-time.Second)))
}
