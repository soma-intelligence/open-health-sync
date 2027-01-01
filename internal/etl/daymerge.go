// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"cmp"
	"maps"
	"math"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"time"
)

// The total of a day is merged as /samples is: source by source, best ranked first, a record of a source is
// left out when a better one has a record that overlaps it. A day adds one rule of its own: between two
// sources of one provider that are both worn, or both not, the one that recorded more of the day goes first.

// dayRecord is one opened record near a day.
type dayRecord struct {
	start, end time.Time
	value      float64
	typed      *bool          // was_user_entered
	zone       *time.Location // the zone its own local day was attributed in
	source     DaySource
}

// DaySource is a source behind a total, with the names a sample gives it.
type DaySource struct {
	Source      string  `json:"source"` // slug
	Name        string  `json:"source_name,omitempty"`
	BundleID    string  `json:"source_bundle_id,omitempty"`
	DeviceID    string  `json:"device_id,omitempty"`
	ProductType string  `json:"product_type,omitempty"`
	DeviceType  string  `json:"device_type,omitempty"`
	Worn        bool    `json:"worn,omitempty"`
	Share       float64 `json:"share"`

	// device stands for the device id of a record that has none (unnamedDevice).
	device string
}

// key tells two sources apart: the bundle id alone when there is one, so a
// device renamed during the day stays one source, otherwise the name and the
// device id. /samples groups by the first non-empty of bundle id, name and
// device id; here two trackers of one provider that have no bundle id stay
// apart even when they share a name, because they can each record the whole
// day and the day must not add them. Without a device id, what the metadata says
// of the device stands for it.
func (s DaySource) key() string {
	if s.BundleID != "" {
		return s.Source + "|" + s.BundleID
	}
	return s.Source + "||" + s.Name + "|" + s.DeviceID + s.device
}

// DayTotal is the total of one quantity type over one day.
type DayTotal struct {
	Value float64 `json:"value"`
	// Measured is the total without what was typed by hand, set when a record dated on the day was typed,
	// or when typed records change the total.
	Measured *float64 `json:"measured,omitempty"`
	// Unknown is true when a counted record does not say whether it was typed.
	Unknown bool        `json:"unknown,omitempty"`
	Records int         `json:"records"`
	Min     float64     `json:"min"`
	Max     float64     `json:"max"`
	Sources []DaySource `json:"sources"`

	// from and zone are the start and the time zone of the first counted record.
	from time.Time
	zone *time.Location
}

// dayMaxSpan is how long before a record another one may have started and
// still hide it, the span of the rule /samples uses for a cumulative quantity
// (fusion.cumulativeRule, read/stream.go matches).
const dayMaxSpan = 25 * time.Hour

type dayStream struct {
	src     DaySource
	recs    []dayRecord // by start
	rank    int
	covered time.Duration // of the day, by its own records
	daySum  *big.Rat      // exact sum of its records dated on the day
	// hide holds the records of at most dayMaxSpan, by start, and hideEnd[i]
	// the latest end among hide[:i+1]. long holds the longer ones, few.
	hide    []dayRecord
	hideEnd []time.Time
	long    []dayRecord
}

// near returns the records of the stream worth checking against a record from
// start to end: those of at most dayMaxSpan that reach start and begin before
// end is passed, then the longer ones that began no earlier than dayMaxSpan
// before start.
func (s *dayStream) near(start, end time.Time) []dayRecord {
	end = latest(start, end)
	// Nothing before first reaches start; nothing from last on starts before end.
	first := sort.Search(len(s.hide), func(i int) bool { return !s.hideEnd[i].Before(start) })
	last := sort.Search(len(s.hide), func(i int) bool { return s.hide[i].start.After(end) })
	out := s.hide[first:max(first, last)]
	for _, b := range s.long {
		if !b.start.Before(start.Add(-dayMaxSpan)) && !b.start.After(end) {
			out = append(out[:len(out):len(out)], b)
		}
	}
	return out
}

// mergeDayType merges the records of one quantity type near day, a calendar
// date as midnight UTC. It reports false when no record belongs to that day.
func mergeDayType(day time.Time, recs []dayRecord, order []string) (DayTotal, bool) {
	total, ok := mergeDayRecords(day, recs, order)
	isTyped := func(r dayRecord) bool { return r.typed != nil && *r.typed }
	if !ok || !slices.ContainsFunc(recs, isTyped) {
		return total, ok
	}
	// A typed record counts even when a better source hides it: it can hide
	// others once it is left out.
	without, _ := mergeDayRecords(day, slices.DeleteFunc(slices.Clone(recs), isTyped), order)
	onTheDay := slices.ContainsFunc(recs, func(r dayRecord) bool {
		return isTyped(r) && dateOnly(r.start.In(r.zone)).Equal(day)
	})
	if onTheDay || without.Value != total.Value {
		total.Measured = &without.Value
		total.Unknown = total.Unknown || without.Unknown
	}
	return total, true
}

func mergeDayRecords(day time.Time, recs []dayRecord, order []string) (DayTotal, bool) {
	streams := dayStreams(day, recs, order)
	out := DayTotal{}
	sum := new(big.Rat)
	for i, s := range streams {
		part, n := new(big.Rat), 0
		for _, r := range s.recs {
			if !dateOnly(r.start.In(r.zone)).Equal(day) || hiddenBy(streams[:i], r) {
				continue
			}
			part.Add(part, ratOf(r.value))
			n++
			if out.Records == 0 {
				out.Min, out.Max = r.value, r.value
			}
			out.Records++
			out.Min, out.Max = min(out.Min, r.value), max(out.Max, r.value)
			out.Unknown = out.Unknown || r.typed == nil
			if c := r.start.Compare(out.from); out.zone == nil || c < 0 || c == 0 && r.zone.String() < out.zone.String() {
				out.from, out.zone = r.start, r.zone
			}
		}
		if n > 0 {
			sum.Add(sum, part)
			src := s.src
			src.Share, _ = part.Float64() // the part for now, a share below
			out.Sources = append(out.Sources, src)
		}
	}
	out.Value, _ = sum.Float64()
	for i := range out.Sources {
		if out.Value != 0 {
			out.Sources[i].Share /= out.Value
		} else {
			out.Sources[i].Share = 1 / float64(len(out.Sources))
		}
	}
	slices.SortStableFunc(out.Sources, func(a, b DaySource) int { return cmp.Compare(b.Share, a.Share) })
	return out, out.Records > 0
}

// dayStreams groups the records by source, best ranked source first. A record
// whose value is not finite is dropped: it never reaches a stored row.
func dayStreams(day time.Time, recs []dayRecord, order []string) []*dayStream {
	by := map[string]*dayStream{}
	for _, r := range recs {
		if math.IsNaN(r.value) || math.IsInf(r.value, 0) {
			continue
		}
		k := r.source.key()
		s := by[k]
		if s == nil {
			s = &dayStream{rank: slices.Index(order, r.source.Source), daySum: new(big.Rat)}
			if s.rank < 0 {
				s.rank = len(order)
			}
			by[k] = s
		}
		if r.end.Before(r.start) {
			r.end = r.start
		}
		s.recs = append(s.recs, r)
	}
	out := slices.Collect(maps.Values(by))
	for _, s := range out {
		slices.SortFunc(s.recs, func(a, b dayRecord) int {
			return cmp.Or(a.start.Compare(b.start), a.end.Compare(b.end), cmp.Compare(a.value, b.value))
		})
		s.src = describeSource(day, s.recs)
		var until time.Time
		for _, r := range s.recs {
			if r.end.Sub(r.start) > dayMaxSpan {
				s.long = append(s.long, r)
			} else {
				s.hide = append(s.hide, r)
				end := r.end
				if n := len(s.hideEnd); n > 0 && s.hideEnd[n-1].After(end) {
					end = s.hideEnd[n-1]
				}
				s.hideEnd = append(s.hideEnd, end)
			}
			// Known limit: a record that starts the day before and runs past midnight adds no coverage here.
			if !dateOnly(r.start.In(r.zone)).Equal(day) {
				continue
			}
			s.daySum.Add(s.daySum, ratOf(r.value))
			if r.end.After(until) {
				s.covered += r.end.Sub(latest(r.start, until))
				until = r.end
			}
		}
	}
	slices.SortFunc(out, func(a, b *dayStream) int {
		wear := func(s *dayStream) int {
			if s.src.Worn {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(wear(a), wear(b)),
			cmp.Compare(b.covered, a.covered), b.daySum.Cmp(a.daySum), cmp.Compare(a.src.key(), b.src.key()))
	})
	return out
}

// describeSource gives a source the same description whatever the order its
// records arrive in: each field comes from the latest record that has it, ties
// broken by the text. A source is worn when any of its records says so. Only
// the records dated on the day describe it, the others when there is none.
func describeSource(day time.Time, all []dayRecord) DaySource {
	recs := slices.DeleteFunc(slices.Clone(all), func(r dayRecord) bool { return !dateOnly(r.start.In(r.zone)).Equal(day) })
	if len(recs) == 0 {
		recs = all
	}
	return describeRecords(recs)
}

// describeRecords is describeSource over all of recs, which are of one source.
func describeRecords(recs []dayRecord) DaySource {
	src := DaySource{Source: recs[0].source.Source}
	pick := func(get func(DaySource) string) string {
		var best dayRecord
		var text string
		for _, r := range recs {
			v := get(r.source)
			if v == "" {
				continue
			}
			if text == "" || r.end.After(best.end) || r.end.Equal(best.end) && (r.start.After(best.start) ||
				r.start.Equal(best.start) && v > text) {
				best, text = r, v
			}
		}
		return text
	}
	src.Name = pick(func(s DaySource) string { return s.Name })
	src.BundleID = pick(func(s DaySource) string { return s.BundleID })
	src.DeviceID = pick(func(s DaySource) string { return s.DeviceID })
	src.device = pick(func(s DaySource) string { return s.device })
	src.ProductType = pick(func(s DaySource) string { return s.ProductType })
	src.DeviceType = pick(func(s DaySource) string { return s.DeviceType })
	for _, r := range recs {
		src.Worn = src.Worn || r.source.Worn
	}
	return src
}

// hiddenBy reports whether a better ranked stream has a record that overlaps r: the rule of
// fusion.GroupActivity, where two intervals that only touch are two records. A record that
// started more than dayMaxSpan before r hides nothing, as in /samples.
func hiddenBy(better []*dayStream, r dayRecord) bool {
	end := latest(r.start, r.end)
	for _, s := range better {
		for _, b := range s.near(r.start, r.end) {
			if b.end.Before(r.start) {
				continue
			}
			if r.start.Before(end) && b.start.Before(b.end) && (b.start.Equal(end) || b.end.Equal(r.start)) {
				continue
			}
			return true
		}
	}
	return false
}

// ratOf converts a finite value with 15 significant digits, as value::numeric
// does, so a day computed again gives the same bits whatever the order of its
// records. The caller has dropped values that are not finite.
func ratOf(v float64) *big.Rat {
	// A whole number needs no text: most counts are one.
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return new(big.Rat).SetInt64(int64(v))
	}
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(v, 'g', 15, 64))
	return r
}
