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
}

// key tells two sources apart. Every name takes part, so two devices of one
// provider that differ only by device id stay two sources.
func (s DaySource) key() string {
	return s.Source + "|" + s.BundleID + "|" + s.Name + "|" + s.DeviceID
}

// DayTotal is the total of one quantity type over one day.
type DayTotal struct {
	Value float64 `json:"value"`
	// Measured is the total without what was typed by hand, set when a record says it was.
	Measured *float64 `json:"measured,omitempty"`
	// Unknown is true when a counted record does not say whether it was typed.
	Unknown bool        `json:"unknown,omitempty"`
	Records int         `json:"records"`
	Min     float64     `json:"min"`
	Max     float64     `json:"max"`
	Sources []DaySource `json:"sources"`
}

type dayStream struct {
	src     DaySource
	recs    []dayRecord // by start
	rank    int
	covered time.Duration // of the day, by its own records
	longest time.Duration
}

// mergeDayType merges the records of one quantity type near day, a calendar
// date as midnight UTC. It reports false when no record belongs to that day.
func mergeDayType(day time.Time, recs []dayRecord, order []string) (DayTotal, bool) {
	total, ok := mergeDayRecords(day, recs, order)
	if !ok || !total.hasTyped {
		return total.DayTotal, ok
	}
	kept := slices.DeleteFunc(slices.Clone(recs), func(r dayRecord) bool { return r.typed != nil && *r.typed })
	measured := 0.0
	if m, ok := mergeDayRecords(day, kept, order); ok {
		measured, total.Unknown = m.Value, total.Unknown || m.Unknown
	}
	total.Measured = &measured
	return total.DayTotal, true
}

type typedTotal struct {
	DayTotal
	hasTyped bool
}

func mergeDayRecords(day time.Time, recs []dayRecord, order []string) (typedTotal, bool) {
	streams := dayStreams(day, recs, order)
	out := typedTotal{}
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
			out.hasTyped = out.hasTyped || r.typed != nil && *r.typed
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
			s = &dayStream{src: r.source, rank: slices.Index(order, r.source.Source)}
			if s.rank < 0 {
				s.rank = len(order)
			}
			by[k] = s
		}
		if r.end.Before(r.start) {
			r.end = r.start
		}
		s.src.Worn = s.src.Worn || r.source.Worn
		s.recs = append(s.recs, r)
		s.longest = max(s.longest, r.end.Sub(r.start))
	}
	out := slices.Collect(maps.Values(by))
	for _, s := range out {
		slices.SortFunc(s.recs, func(a, b dayRecord) int {
			return cmp.Or(a.start.Compare(b.start), a.end.Compare(b.end), cmp.Compare(a.value, b.value))
		})
		var until time.Time
		for _, r := range s.recs {
			if !dateOnly(r.start.In(r.zone)).Equal(day) || !r.end.After(until) {
				continue
			}
			s.covered += r.end.Sub(latest(r.start, until))
			until = r.end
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
			cmp.Compare(b.covered, a.covered), cmp.Compare(a.src.key(), b.src.key()))
	})
	return out
}

// hiddenBy reports whether a better ranked stream has a record that overlaps r: the rule of
// fusion.GroupActivity, where two intervals that only touch are two records.
func hiddenBy(better []*dayStream, r dayRecord) bool {
	end := latest(r.start, r.end)
	for _, s := range better {
		from := r.start.Add(-s.longest)
		i := sort.Search(len(s.recs), func(i int) bool { return !s.recs[i].start.Before(from) })
		for ; i < len(s.recs) && !s.recs[i].start.After(end); i++ {
			b := s.recs[i]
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

// ratOf converts a finite value with 15 significant digits, so a day computed
// again gives the same bits. The caller has dropped values that are not finite.
func ratOf(v float64) *big.Rat {
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(v, 'g', 15, 64))
	return r
}
