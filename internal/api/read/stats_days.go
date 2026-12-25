// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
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
	own := false
	figure := dailyFigure(q.Type)
	if figure >= 0 {
		home := loc
		if q.Location != nil {
			if home, err = UserLocation(ctx, db, tenantID, userID); err != nil {
				return Stats{}, err
			}
		}
		own = home.String() == loc.String()
	}
	s := Stats{Type: q.Type, Interval: q.Interval, TimeZone: loc.String(), View: ViewMerged, Start: start, End: end}
	if own {
		s.Buckets, err = summaryDays(ctx, db, tenantID, userID, q, figure, start, end, loc, p)
	} else {
		s.Buckets, err = mergedDays(ctx, db, tenantID, userID, q, start, end, loc, p)
	}
	if err != nil {
		return Stats{}, err
	}
	if len(s.Buckets) > MaxStatsRows {
		s.Buckets, s.Truncated = s.Buckets[:MaxStatsRows], true
	}
	for i := range s.Buckets {
		s.Buckets[i].Avg = s.Buckets[i].Sum / float64(s.Buckets[i].Count)
	}
	return s, nil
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
		b := StatsBucket{Start: time.Date(row.day.Year(), row.day.Month(), row.day.Day(), 0, 0, 0, 0, loc), Provider: row.slug, Count: 1}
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
	s := newSweep(p, n, func(samples []Sample) error {
		for i := range samples {
			r := &samples[i]
			y, m, d := r.StartDate.In(loc).Date()
			one := StatsBucket{Start: time.Date(y, m, d, 0, 0, 0, 0, loc), Provider: r.Provider, Unit: r.Unit, Count: 1, Sum: r.Value, Min: r.Value, Max: r.Value,
				Source: firstText(r.SourceBundleID, r.SourceName, r.Device), slug: firstText(r.Source, &r.Provider)}
			if !model.Worn(one.slug, deviceTypeOf(r.Metadata), firstText(r.ProductType), firstText(r.DeviceModel), firstText(r.SourceName)) {
				one.worn = 1
			}
			one.key = one.Provider + "|" + one.Source
			k := dayUnit{one.Start, firstText(r.Unit)}
			b := days[k]
			if b == nil {
				days[k] = &one
				continue
			}
			b.Count, b.Sum, b.Min, b.Max = b.Count+1, b.Sum+one.Sum, min(b.Min, one.Min), max(b.Max, one.Max)
			if before(&one, b) {
				b.Provider, b.Source, b.slug, b.worn, b.key = one.Provider, one.Source, one.slug, one.worn, one.key
			}
		}
		return nil
	})
	s.provider = q.Provider
	if err := s.all(ctx, db, tenantID, userID); err != nil {
		return nil, err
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
