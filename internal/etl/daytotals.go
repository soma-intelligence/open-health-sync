// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/civil"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
)

// Reading the records of derived days.
//
// A record counts in its own local day, in the zone stored with it. What hides
// it can be dated the day before or after: a watch's record that runs past
// midnight, or a record made in another zone. So a day is merged (daymerge.go)
// from the records dated on it and every other one that meets one of them.
//
// The same holds the other way round: a record written on one day can change
// the total of the day beside it, when it meets a record dated there. The read
// of a day finds those neighbours (dayTotals.near), so the figures do not
// depend on the order the sources arrive in.
//
// The records a provider sends by the interval (intradayOf) can be one a minute, and
// most providers that send them send the total of the day too. So they are first read
// without opening them, for their times alone: which days have some, and which days
// beside them they can change. Only the days without a total are then read again.

const (
	// derivedReadDays bounds the days of one statement, and so the records held
	// at a time.
	derivedReadDays = 31
	// derivedMargin widens the bounds of a local day: when the clocks change at
	// midnight, the day can start an hour from where time.Date puts it. Most
	// records that run past midnight end within it.
	derivedMargin = time.Hour
	// zoneAhead and zoneBehind are how far a local midnight is from midnight UTC.
	zoneAhead, zoneBehind = 14 * time.Hour, 12 * time.Hour
)

// dayTotals is what derivedTotals found.
type dayTotals struct {
	// of holds the totals of each day by quantity type. A day without any
	// record has no entry.
	of map[dayKey]map[string]DayTotal
	// zone is the zone of the first record a day counts.
	zone map[dayKey]*time.Location
	// near holds the days that were not asked for and have a record that one of
	// another source, dated on a day that was, overlaps, or that belongs to a figure
	// of such a day (derivedFigures).
	near map[dayKey]*time.Location
}

// dayRun is a run of neighbouring days of one provider, expected in one zone.
type dayRun struct {
	provider    string
	first, last time.Time // calendar dates
	zone        *time.Location
}

// dayRead asks for the records of a run that start in [from, until).
// A record of the zone named zone is left out unless it touches [lo, hi]; nil
// leaves none out.
type dayRead struct {
	run                 int
	provider            string
	zone                *string
	lo, hi, from, until time.Time
}

// dayRow is one record as a run holds it: small, because a month of a watch is
// some hundred thousand of them. Times are in microseconds.
type dayRow struct {
	start, end int64
	day        int64 // its local date, in days since the Unix epoch
	value      float64
	source     int32 // position in dayRows.sources
	zone       int32 // position in dayRows.zones
	typed      int8  // -1 when the record does not say
}

func (r dayRow) capped() int64 { return min(r.end, r.start+dayMaxSpan.Microseconds()) }

// hiddenIn reports whether b, of a better source, would hide r: the rule of
// hiddenBy. A record hides nothing that started more than dayMaxSpan before it
// either, which bounds what a day has to read.
func (r dayRow) hiddenIn(b dayRow) bool {
	span := dayMaxSpan.Microseconds()
	if b.end < r.start || b.start > r.capped() || b.start < r.start-span {
		return false
	}
	return r.start == r.end || b.start == b.end || b.start != r.end && b.end != r.start
}

// dayRows are the records of one statement, by run and quantity type, with the
// sources and the zones they name.
type dayRows struct {
	runs    []map[string][]dayRow
	sources []DaySource
	keys    []string // DaySource.key of each source
	zones   []*time.Location
	sourceN map[DaySource]int32
	zoneN   map[string]int32
}

// derivedSamples selects, for each read in $3 to $9 (run, provider, zone, lo,
// hi, from, until: see dayRead), the samples of the types $10 of that provider,
// with the position of the run. Those of the types $13 come without their sealed value
// ("unread"). The values may be sealed, so SQL only selects
// and Go merges. A zone is compared by name, since a stored name that is no zone
// would fail the statement. $11 and $12 bound every read, so chunks outside them
// are excluded when it is planned. OFFSET 0 keeps one index range per read, as
// in hourSamples.
const derivedSamples = `SELECT d.i, q.*
	FROM unnest($3::int[], $4::text[], $5::text[], $6::timestamptz[], $7::timestamptz[], $8::timestamptz[], $9::timestamptz[])
	  AS d(i, provider, zone, lo, hi, since, until)
	CROSS JOIN LATERAL (
		SELECT q.quantity_type, q.content_hash, q.start_date, q.end_date, q.tz, q.provider, q.source_slug, q.value,
			q.quantity_type = ANY($13) AS unread, CASE WHEN q.quantity_type <> ALL($13) THEN q.sealed END AS sealed,
			q.source_bundle_id, q.source_name, q.device_id, q.product_type, q.device_model, q.was_user_entered, q.metadata
		FROM ohs_data.quantity_samples q
		WHERE q.tenant_id = $1 AND q.user_id = $2 AND q.quantity_type = ANY($10) AND q.provider = d.provider
		  AND q.start_date >= d.since AND q.start_date < d.until
		  AND q.start_date >= $11 AND q.start_date < $12
		  AND (coalesce(q.tz, 'UTC') IS DISTINCT FROM d.zone
		    OR q.start_date <= d.hi AND greatest(q.end_date, q.start_date) >= d.lo)
		OFFSET 0) q`

// derivedTotals merges the records of days (the zone expected for each is only a
// hint for the read) and finds the days beside them that these records change. A day
// in own has a summary from its provider: it gets no total, but its records can hide
// one of the day before.
func derivedTotals(ctx context.Context, tx TxLike, sc scope, days map[dayKey]*time.Location, own map[dayKey]bool, pol fusion.Policy) (dayTotals, error) {
	out := dayTotals{of: map[dayKey]map[string]DayTotal{}, zone: map[dayKey]*time.Location{}, near: map[dayKey]*time.Location{}}
	for runs := range runBatches(dayRuns(sc, days)) {
		rows, err := readRuns(ctx, tx, sc, runs, dayTypes, intradayTypes)
		if err != nil {
			return out, err
		}
		without := map[string]map[dayKey]*time.Location{} // by additive type, the days to add up from their intervals
		for i, run := range runs {
			for qt, recs := range rows.runs[i] {
				rows.neighbours(run, recs, days, slices.Contains(intradayTypes, qt), &out)
			}
			for _, qt := range additiveTypes {
				dated := rows.merge(run, qt, rows.runs[i][qt], own, pol.Order(qt), &out)
				for _, r := range rows.runs[i][intradayOf[qt]] {
					if k := run.key(r.day); run.has(r.day) && !own[k] && !dated[r.day] {
						if without[qt] == nil {
							without[qt] = map[dayKey]*time.Location{}
						}
						without[qt][k] = days[k]
					}
				}
			}
		}
		for _, qt := range additiveTypes {
			for runs := range runBatches(dayRuns(sc, without[qt])) {
				rows, err := readRuns(ctx, tx, sc, runs, []string{intradayOf[qt]}, nil)
				if err != nil {
					return out, err
				}
				for i, run := range runs {
					rows.merge(run, qt, rows.runs[i][intradayOf[qt]], nil, pol.Order(qt), &out)
				}
			}
		}
	}
	for k, totals := range out.of {
		out.zone[k] = firstZone(totals)
	}
	return out, nil
}

// runBatches cuts runs into those of one statement: derivedReadDays days at most.
func runBatches(runs []dayRun) iter.Seq[[]dayRun] {
	return func(yield func([]dayRun) bool) {
		for len(runs) > 0 {
			n, size := 0, 0
			for n < len(runs) && (n == 0 || size+runs[n].days() <= derivedReadDays) {
				size += runs[n].days()
				n++
			}
			if !yield(runs[:n]) {
				return
			}
			runs = runs[n:]
		}
	}
}

// dayRuns cuts days into runs of at most derivedReadDays days.
func dayRuns(sc scope, days map[dayKey]*time.Location) []dayRun {
	var out []dayRun
	for _, k := range sortedDays(days) {
		zone := days[k]
		if zone == nil {
			zone = sc.location(nil)
		}
		if n := len(out); n > 0 {
			if r := &out[n-1]; r.provider == k.provider && r.zone.String() == zone.String() &&
				r.last.AddDate(0, 0, 1).Equal(k.day) && r.days() < derivedReadDays {
				r.last = k.day
				continue
			}
		}
		out = append(out, dayRun{provider: k.provider, first: k.day, last: k.day, zone: zone})
	}
	return out
}

func (r dayRun) days() int { return int(r.last.Sub(r.first)/(24*time.Hour)) + 1 }

// has reports whether a record is dated in the run.
func (r dayRun) has(day int64) bool { return day >= epochDay(r.first) && day <= epochDay(r.last) }

func (r dayRun) key(day int64) dayKey {
	return dayKey{provider: r.provider, day: time.Unix(day*86400, 0).UTC()}
}

// localStart is where the day starts in the run's zone.
func (r dayRun) localStart(day time.Time) time.Time {
	return civil.Start(day.Year(), day.Month(), day.Day(), r.zone)
}

func epochDay(day time.Time) int64 { return day.Unix() / 86400 }

// read is the first read of a run: the records of its zone that touch its days,
// and those of any other zone that can be dated on them or start within
// dayMaxSpan before.
func (r dayRun) read(i int) dayRead {
	name := r.zone.String()
	next := r.last.AddDate(0, 0, 1)
	return dayRead{run: i, provider: r.provider, zone: &name,
		lo: r.localStart(r.first).Add(-derivedMargin), hi: r.localStart(next).Add(derivedMargin),
		from: r.first.Add(-zoneAhead - dayMaxSpan), until: next.Add(zoneBehind + derivedMargin + time.Microsecond)}
}

// readRuns reads the records of types of runs, those of unread without opening them
// (they have times and a zone, no value and no source), in one statement, and in a second one what
// the first left out: everything near a run that has a record of another zone
// outside the days of its own, and what starts after a run while its last
// records still last.
func readRuns(ctx context.Context, tx TxLike, sc scope, runs []dayRun, types, unread []string) (*dayRows, error) {
	rows := &dayRows{runs: make([]map[string][]dayRow, len(runs)), sourceN: map[DaySource]int32{}, zoneN: map[string]int32{}}
	reads := make([]dayRead, len(runs))
	for i, run := range runs {
		rows.runs[i] = map[string][]dayRow{}
		reads[i] = run.read(i)
	}
	if err := rows.load(ctx, tx, sc, reads, types, unread); err != nil {
		return nil, err
	}
	var more []dayRead
	for i, run := range runs {
		rd := reads[i]
		lo, hi := rd.lo.UnixMicro(), rd.hi.UnixMicro()
		first, reach := lo, hi
		for _, recs := range rows.runs[i] {
			for _, r := range recs {
				if run.has(r.day) {
					first, reach = min(first, r.start), max(reach, r.capped())
				}
			}
		}
		switch {
		case first < lo:
			rows.runs[i] = map[string][]dayRow{}
			more = append(more, dayRead{run: i, provider: run.provider, from: rd.from, until: rd.until.Add(dayMaxSpan)})
		case reach > hi:
			for qt, recs := range rows.runs[i] {
				rows.runs[i][qt] = slices.DeleteFunc(recs, func(r dayRow) bool { return r.start > hi })
			}
			more = append(more, dayRead{run: i, provider: run.provider,
				from: time.UnixMicro(hi + 1), until: time.UnixMicro(reach + 1)})
		}
	}
	return rows, rows.load(ctx, tx, sc, more, types, unread)
}

// load runs derivedSamples for reads and adds the records to their runs.
func (d *dayRows) load(ctx context.Context, tx TxLike, sc scope, reads []dayRead, types, unread []string) error {
	if len(reads) == 0 {
		return nil
	}
	n := len(reads)
	idx, providers, zones := make([]int32, n), make([]string, n), make([]*string, n)
	los, his, froms, untils := make([]time.Time, n), make([]time.Time, n), make([]time.Time, n), make([]time.Time, n)
	var all window
	for i, r := range reads {
		idx[i], providers[i], zones[i] = int32(r.run), r.provider, r.zone
		los[i], his[i], froms[i], untils[i] = r.lo, r.hi, r.from, r.until
		all.extend(r.from)
		all.extend(r.until)
	}
	for r, err := range openRows(ctx, tx, sc.uv, tQuantity, derivedSamples,
		[]any{sc.tenant, sc.user, idx, providers, zones, los, his, froms, untils, types, all.lo, all.hi, append([]string{}, unread...)}) {
		if err != nil {
			return fmt.Errorf("read daily samples: %w", err)
		}
		unread, _ := r["unread"].(bool)
		v, ok := r.float("value")
		if !ok && !unread {
			continue
		}
		start, _ := r["start_date"].(time.Time)
		end, _ := r["end_date"].(time.Time)
		zone := d.zone(r.text("tz"))
		rec := dayRow{start: start.UnixMicro(), end: start.UnixMicro(), value: v, typed: -1,
			day: epochDay(dateOnly(start.In(d.zones[zone]))), zone: zone}
		if !unread {
			rec.source = d.source(r)
		}
		if end.After(start) {
			rec.end = end.UnixMicro()
		}
		if typed, ok := r["was_user_entered"].(bool); ok {
			rec.typed = 0
			if typed {
				rec.typed = 1
			}
		}
		i, _ := r.int("i")
		qt := r.text("quantity_type")
		d.runs[i][qt] = append(d.runs[i][qt], rec)
	}
	return nil
}

// zone is the position of the zone stored with a record, UTC when it names none.
func (d *dayRows) zone(name string) int32 {
	n, ok := d.zoneN[name]
	if !ok {
		loc, known := loadZone(name)
		if !known {
			loc = time.UTC
		}
		n = int32(len(d.zones))
		d.zones, d.zoneN[name] = append(d.zones, loc), n
	}
	return n
}

// source is the position of the source of an opened record.
func (d *dayRows) source(r Row) int32 {
	get := func(c string) any { return r[c] }
	slug := recordSlug(get)
	s := DaySource{Source: slug, Name: r.text("source_name"), BundleID: r.text("source_bundle_id"), DeviceID: r.text("device_id"),
		ProductType: r.text("product_type"), DeviceType: textOf(metaText(r["metadata"], metaDeviceType)),
		Worn: quantityWorn(slug, r["metadata"], get)}
	if s.DeviceID == "" {
		s.device = unnamedDevice(r["metadata"])
	}
	n, ok := d.sourceN[s]
	if !ok {
		n = int32(len(d.sources))
		d.sources, d.keys, d.sourceN[s] = append(d.sources, s), append(d.keys, s.key()), n
	}
	return n
}

// unnamedDevice is what metadata says of the device and the application of a record
// without a device id, "" when it says nothing. Two devices of one account can send the
// same minute under one source name (connectors/fitbit).
func unnamedDevice(md any) string {
	var parts []string
	for _, k := range []string{"device_manufacturer", "device_name", "device_form_factor", "application"} {
		parts = append(parts, textOf(metaText(md, k)))
	}
	if s := strings.Join(parts, "|"); s != "|||" {
		return s
	}
	return ""
}

// daySpans are records by start, with the latest end up to each.
type daySpans struct {
	recs []dayRow
	ends []int64
}

func newDaySpans(recs []dayRow) daySpans {
	s := daySpans{recs: recs, ends: make([]int64, len(recs))}
	for i, r := range recs {
		s.ends[i] = r.end
		if i > 0 {
			s.ends[i] = max(s.ends[i], s.ends[i-1])
		}
	}
	return s
}

// any reports whether match holds for a record that touches [start, end].
func (s daySpans) any(start, end int64, match func(dayRow) bool) bool {
	for i := sort.Search(len(s.ends), func(i int) bool { return s.ends[i] >= start }); i < len(s.recs) && s.recs[i].start <= end; i++ {
		if match(s.recs[i]) {
			return true
		}
	}
	return false
}

// byStart sorts the records of one quantity type of a run by start, then end.
func byStart(recs []dayRow) {
	slices.SortFunc(recs, func(a, b dayRow) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
}

// neighbours adds to out.near the days that are not in days and have a record one
// dated in the run can hide. Two records that were not opened (unread) can be of one
// source: the day is then derived for nothing.
func (d *dayRows) neighbours(run dayRun, recs []dayRow, days map[dayKey]*time.Location, unread bool, out *dayTotals) {
	byStart(recs)
	var inside, outside []dayRow
	for _, r := range recs {
		if run.has(r.day) {
			inside = append(inside, r)
		} else {
			outside = append(outside, r)
		}
	}
	all := newDaySpans(inside)
	for _, r := range outside {
		k := run.key(r.day)
		if _, asked := days[k]; asked {
			continue
		}
		if _, found := out.near[k]; !found && all.any(r.start, r.capped(), func(b dayRow) bool {
			return (unread || d.keys[b.source] != d.keys[r.source]) && r.hiddenIn(b)
		}) {
			out.near[k] = d.zones[r.zone]
		}
	}
}

// merge merges the records of one quantity type of a run into the total qt of each
// day, but those of own, and returns the days that have a record.
func (d *dayRows) merge(run dayRun, qt string, recs []dayRow, own map[dayKey]bool, order []string, out *dayTotals) map[int64]bool {
	byStart(recs)
	dated, has := map[int64][]dayRow{}, map[int64]bool{}
	for _, r := range recs {
		if run.has(r.day) {
			dated[r.day], has[r.day] = append(dated[r.day], r), true
		}
	}
	var buf []dayRecord
	for day, on := range dated {
		k := run.key(day)
		if own[k] {
			continue
		}
		buf = buf[:0]
		for _, r := range on {
			buf = append(buf, d.record(r))
		}
		spans := newDaySpans(on)
		reach := on[0].start
		for _, r := range on {
			reach = max(reach, r.capped())
		}
		since := on[0].start - dayMaxSpan.Microseconds()
		for i := sort.Search(len(recs), func(i int) bool { return recs[i].start >= since }); i < len(recs) && recs[i].start <= reach; i++ {
			if b := recs[i]; b.day != day && spans.any(b.start, b.end, func(r dayRow) bool { return r.hiddenIn(b) }) {
				buf = append(buf, d.record(b))
			}
		}
		total, ok := mergeDayType(k.day, buf, order)
		if !ok {
			continue
		}
		if out.of[k] == nil {
			out.of[k] = map[string]DayTotal{}
		}
		out.of[k][qt] = total
	}
	return has
}

func (d *dayRows) record(r dayRow) dayRecord {
	rec := dayRecord{start: time.UnixMicro(r.start).UTC(), end: time.UnixMicro(r.end).UTC(), value: r.value,
		zone: d.zones[r.zone], source: d.sources[r.source]}
	if r.typed >= 0 {
		typed := r.typed == 1
		rec.typed = &typed
	}
	return rec
}

// firstZone is the zone of the first record the totals of a day count.
func firstZone(totals map[string]DayTotal) *time.Location {
	var first DayTotal
	for _, t := range totals {
		if c := t.from.Compare(first.from); first.zone == nil || c < 0 || c == 0 && t.zone.String() < first.zone.String() {
			first = t
		}
	}
	return first.zone
}
