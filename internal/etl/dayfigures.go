// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/consent"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// The heart figures of a day: its resting heart rate and its HRV.
//
// They are not added up. A figure is the mean of the records the best ranked source of
// the provider has that day: the user's order of sources, then what is worn, then the
// source with more records.
//
// A record belongs to the date its provider names (model.MetadataSummaryDate). Without
// one it belongs to the local date of its last instant, so a night belongs to the day of
// the waking, and a record of a whole day, midnight to midnight, to that day.
//
// A provider can send the HRV of a night or a day and the windows of a few minutes it was
// made from under one type. A record of figureSpan or more is the figure: on its day only
// such records of the source count. A shorter one inside it, or within figureSpan of it,
// belongs to that day too, so the windows of an evening make no figure on the day before:
// it is left out, unless its provider names its date. The resting heart rate has no such
// rule.
//
// The HRV of a day is an RMSSD. SDNN is another statistic of the same heartbeats, with
// higher values, and never fills it.

// dayMeans are the quantity types a day has the mean of, with the column it goes to.
var dayMeans = map[string]string{model.QTRestingHeartRate: "resting_hr", model.QTHRVRMSSD: "hrv_avg_ms"}

var meanTypes = slices.Sorted(maps.Keys(dayMeans))

// metaFigures is the metadata key of a derived day that holds the DayFigure of each
// column of dayMeans it fills.
const metaFigures = "figures"

const (
	// meanBefore and meanAfter bound, from midnight UTC of a day, where the records of
	// its means start: as far back as a day can depend on (scope.keptDays), and a week
	// after for a provider that dates a record by an earlier day. Nothing sends more,
	// and the bound is what keeps the read of a day to a few chunks.
	meanBefore = zoneAhead + dayMaxSpan
	meanAfter  = 8 * 24 * time.Hour
	// figureSpan is how long a record of HRV lasts at least to be the figure of a night
	// or a day, and how far from it the shorter ones still belong to it.
	figureSpan = 3 * time.Hour
)

// DayFigure says what is behind a heart figure of a day.
type DayFigure struct {
	Records int       `json:"records"`
	Source  DaySource `json:"source"`

	value float64
	// from and zone are the start and the time zone of the first record.
	from time.Time
	zone *time.Location
}

// isDayFigure reports whether a record is the HRV of a night or a day, not a window of it.
func isDayFigure(qt string, start, end time.Time) bool {
	return qt == model.QTHRVRMSSD && end.Sub(start) >= figureSpan
}

// figureReach is where the shorter records that belong to a figure are: they end at from
// at the earliest and start at until at the latest.
func figureReach(start, end time.Time) (from, until time.Time) {
	if far := start.Add(dayMaxSpan); end.After(far) {
		end = far
	}
	return start.Add(-figureSpan), end.Add(figureSpan)
}

// meanBounds reports whether a record that starts at start can count on day.
func meanBounds(start, day time.Time) bool {
	return !start.Before(day.Add(-meanBefore)) && start.Before(day.Add(meanAfter))
}

// inDay reports whether a record of a type can change the derived row of a day.
func inDay(qt string) bool { return feedsDay(qt) || dayMeans[qt] != "" }

// meanDate is the date a record of dayMeans belongs to. named is the date its provider
// gives it (a time.Time), if any.
func meanDate(start, end time.Time, named any, loc *time.Location) time.Time {
	if day, ok := named.(time.Time); ok {
		return dateOnly(day)
	}
	if end.After(start) {
		start = end.Add(-time.Microsecond)
	}
	return dateOnly(start.In(loc))
}

// meanSamples selects, for each read in $3 to $8 (run, provider, first and last date,
// lo, hi), the samples of the types $9 a day from first to last can take: those that
// name one of the dates, those that name none and end in [lo, hi], and the figures (type
// $12, isDayFigure) that such a record can belong to, whatever their day. $10 and $11 bound
// the starts, $13 is figureSpan and $14 dayMaxSpan. OFFSET 0 as in derivedSamples.
const meanSamples = `SELECT d.i, q.*
	FROM unnest($3::int[], $4::text[], $5::date[], $6::date[], $7::timestamptz[], $8::timestamptz[]) AS d(i, provider, first, last, lo, hi)
	CROSS JOIN LATERAL (
		SELECT q.quantity_type, q.content_hash, q.start_date, q.end_date, q.tz, q.summary_date, q.provider, q.source_slug, q.value, q.sealed,
			q.source_bundle_id, q.source_name, q.device_id, q.product_type, q.device_model, q.metadata
		FROM ohs_data.quantity_samples q
		WHERE q.tenant_id = $1 AND q.user_id = $2 AND q.quantity_type = ANY($9) AND q.provider = d.provider
		  AND q.start_date >= $10 AND q.start_date < $11
		  AND (q.summary_date BETWEEN d.first AND d.last
		    OR q.summary_date IS NULL AND greatest(q.end_date, q.start_date) BETWEEN d.lo AND d.hi
		    OR q.quantity_type = $12 AND q.end_date >= q.start_date + $13::interval AND q.start_date <= d.hi + $13::interval
		      AND least(q.end_date, q.start_date + $14::interval) >= d.lo - 2 * $13::interval)
		OFFSET 0) q`

// besideFigures selects the records shorter than $8 of the type $7 that name no date and
// belong to one of the figures in $3 to $5 (provider and figureReach). $6 is the earliest
// start and $9 the latest. A day can have many, so they are not opened: one of another
// source has its day derived for nothing.
const besideFigures = `SELECT q.provider, q.start_date, q.end_date, q.tz
	FROM unnest($3::text[], $4::timestamptz[], $5::timestamptz[]) AS d(provider, since, until)
	CROSS JOIN LATERAL (
		SELECT q.provider, q.start_date, q.end_date, q.tz FROM ohs_data.quantity_samples q
		WHERE q.tenant_id = $1 AND q.user_id = $2 AND q.quantity_type = $7 AND q.provider = d.provider AND q.summary_date IS NULL
		  AND q.start_date > d.since - $8::interval AND q.start_date <= d.until AND q.start_date BETWEEN $6 AND $9
		  AND greatest(q.end_date, q.start_date) >= d.since AND (q.end_date IS NULL OR q.end_date < q.start_date + $8::interval)
		OFFSET 0) q`

// derivedFigures returns the heart figures of days by column, without those the
// provider's own summary holds (own, as ownFigures returns it). A day without any has no
// entry. It adds to near the days that were not asked for and have a record that belongs
// to a figure of a day that was: whatever comes first, that record makes no figure there.
func derivedFigures(ctx context.Context, tx TxLike, sc scope, days map[dayKey]*time.Location, own map[dayKey]map[string]bool, near map[dayKey]*time.Location, pol fusion.Policy) (map[dayKey]map[string]DayFigure, error) {
	out := map[dayKey]map[string]DayFigure{}
	for runs := range runBatches(dayRuns(sc, days)) {
		n := len(runs)
		idx, providers := make([]int32, n), make([]string, n)
		firsts, lasts := make([]time.Time, n), make([]time.Time, n)
		los, his := make([]time.Time, n), make([]time.Time, n)
		var starts window
		for i, run := range runs {
			idx[i], providers[i], firsts[i], lasts[i] = int32(i), run.provider, run.first, run.last
			los[i], his[i] = run.first.Add(-zoneAhead), run.last.AddDate(0, 0, 1).Add(zoneBehind)
			starts.extend(run.first.Add(-meanBefore - 2*figureSpan))
			starts.extend(run.last.Add(meanAfter))
		}
		type figureKey struct {
			day dayKey
			qt  string
		}
		names := &dayRows{sourceN: map[DaySource]int32{}, zoneN: map[string]int32{}}
		type meanRecord struct {
			dayRecord
			run   int64
			named bool
		}
		recs := map[figureKey][]meanRecord{}
		type sourceKey struct {
			run int64
			key string
		}
		type reach struct{ from, until time.Time }
		long := map[sourceKey][]reach{}
		var beside figureReaches
		for r, err := range openRows(ctx, tx, sc.uv, tQuantity, meanSamples,
			[]any{sc.tenant, sc.user, idx, providers, firsts, lasts, los, his, meanTypes, starts.lo, starts.hi,
				model.QTHRVRMSSD, figureSpan, dayMaxSpan}) {
			if err != nil {
				return nil, fmt.Errorf("read daily heart samples: %w", err)
			}
			v, ok := r.float("value")
			if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
				continue
			}
			start, _ := r["start_date"].(time.Time)
			end, _ := r["end_date"].(time.Time)
			zone := names.zones[names.zone(r.text("tz"))]
			day := meanDate(start, end, r["summary_date"], zone)
			i, _ := r.int("i")
			if !meanBounds(start, day) {
				continue
			}
			// A daily figure does not always name the device its windows name.
			source := names.sources[names.source(r)]
			source.device = ""
			k := figureKey{day: dayKey{provider: runs[i].provider, day: day}, qt: r.text("quantity_type")}
			asked := runs[i].has(epochDay(day))
			if isDayFigure(k.qt, start, end) {
				from, until := figureReach(start, end)
				sk := sourceKey{i, source.key()}
				long[sk] = append(long[sk], reach{from, until})
				if asked {
					beside.add(k.day.provider, from, until)
				}
			}
			if !asked || own[k.day][dayMeans[k.qt]] {
				continue
			}
			recs[k] = append(recs[k], meanRecord{dayRecord{start: start, end: end, value: v, zone: zone, source: source}, i, r["summary_date"] != nil})
		}
		if err := beside.days(ctx, tx, sc, days, near); err != nil {
			return nil, err
		}
		for k, all := range recs {
			var on []dayRecord
			for _, r := range all {
				if k.qt != model.QTHRVRMSSD || r.named || isDayFigure(k.qt, r.start, r.end) ||
					!slices.ContainsFunc(long[sourceKey{r.run, r.source.key()}], func(f reach) bool {
						return !latest(r.start, r.end).Before(f.from) && !r.start.After(f.until)
					}) {
					on = append(on, r.dayRecord)
				}
			}
			if len(on) == 0 {
				continue
			}
			if out[k.day] == nil {
				out[k.day] = map[string]DayFigure{}
			}
			out[k.day][dayMeans[k.qt]] = meanOfDay(k.qt, on, pol.Order(k.qt))
		}
	}
	return out, nil
}

// figureReaches are the reaches of figures, by provider (besideFigures).
type figureReaches struct {
	providers    []string
	froms, tills []time.Time
	starts       window
}

func (f *figureReaches) add(provider string, from, until time.Time) {
	f.providers, f.froms, f.tills = append(f.providers, provider), append(f.froms, from), append(f.tills, until)
	f.starts.extend(from.Add(-figureSpan))
	f.starts.extend(until)
}

// days adds to near the days of the shorter records in reach, but those in asked.
func (f *figureReaches) days(ctx context.Context, tx TxLike, sc scope, asked, near map[dayKey]*time.Location) error {
	if len(f.providers) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, besideFigures, sc.tenant, sc.user, f.providers, f.froms, f.tills, f.starts.lo, model.QTHRVRMSSD, figureSpan, f.starts.hi)
	if err != nil {
		return fmt.Errorf("read the records beside a daily figure: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			provider string
			start    time.Time
			end      *time.Time
			tz       *string
		)
		if err := rows.Scan(&provider, &start, &end, &tz); err != nil {
			return fmt.Errorf("read the records beside a daily figure: %w", err)
		}
		loc := sampleLocation(zoneMetadata(tz))
		k := dayKey{provider: provider, day: meanDate(start, deref0(end), nil, loc)}
		if _, ok := asked[k]; !ok && meanBounds(start, k.day) {
			addDay(near, k, loc)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the records beside a daily figure: %w", err)
	}
	return nil
}

// meanOfDay is the mean over the records of the type qt of the best ranked source of recs,
// which has one at least. Of two sources of the same rank, the one with a figure of HRV
// (isDayFigure) goes before the one with windows alone.
func meanOfDay(qt string, recs []dayRecord, order []string) DayFigure {
	bySource := map[string][]dayRecord{}
	for _, r := range recs {
		k := r.source.key()
		bySource[k] = append(bySource[k], r)
	}
	type stream struct {
		src                 DaySource
		recs                []dayRecord
		rank, wear, windows int
	}
	var best stream
	for _, on := range bySource {
		windows := 0
		if qt == model.QTHRVRMSSD {
			if figures := slices.DeleteFunc(slices.Clone(on), func(r dayRecord) bool { return !isDayFigure(qt, r.start, r.end) }); len(figures) > 0 {
				on = figures
			} else {
				windows = 1
			}
		}
		s := stream{src: describeRecords(on), recs: on, rank: len(order), windows: windows}
		if i := slices.Index(order, s.src.Source); i >= 0 {
			s.rank = i
		}
		if !s.src.Worn {
			s.wear = 1
		}
		if best.recs == nil || cmp.Or(cmp.Compare(s.rank, best.rank), cmp.Compare(s.wear, best.wear),
			cmp.Compare(s.windows, best.windows), cmp.Compare(len(best.recs), len(s.recs)), cmp.Compare(s.src.key(), best.src.key())) < 0 {
			best = s
		}
	}
	best.src.Share = 1
	out := DayFigure{Records: len(best.recs), Source: best.src}
	sum := new(big.Rat)
	for _, r := range best.recs {
		sum.Add(sum, ratOf(r.value))
		if c := r.start.Compare(out.from); out.zone == nil || c < 0 || c == 0 && r.zone.String() < out.zone.String() {
			out.from, out.zone = r.start, r.zone
		}
	}
	out.value, _ = sum.Quo(sum, big.NewRat(int64(out.Records), 1)).Float64()
	return out
}

// dropRefused leaves out the days that would have a row for their heart figures alone
// from a source whose activity the user refuses: a daily summary is activity, and those
// of the source are deleted (consent.Purger). The steps of such a source are not stored.
func dropRefused(ctx context.Context, tx TxLike, sc scope, totals dayTotals, figures map[dayKey]map[string]DayFigure) error {
	allowed := map[string]bool{}
	for k := range figures {
		if len(totals.of[k]) > 0 {
			continue
		}
		if _, ok := allowed[k.provider]; !ok {
			policy, err := consent.Load(ctx, tx, sc.tenant, sc.user, k.provider, false)
			if err != nil {
				return err
			}
			allowed[k.provider] = policy.Allows(consent.Activity)
		}
		if !allowed[k.provider] {
			delete(figures, k)
		}
	}
	return nil
}

// zoneOfFigures is the zone of the first record behind the figures of a day.
func zoneOfFigures(figures map[string]DayFigure) *time.Location {
	var first DayFigure
	for _, f := range figures {
		if c := f.from.Compare(first.from); first.zone == nil || c < 0 || c == 0 && f.zone.String() < first.zone.String() {
			first = f
		}
	}
	return first.zone
}
