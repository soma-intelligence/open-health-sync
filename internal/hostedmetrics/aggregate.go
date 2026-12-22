// SPDX-License-Identifier: AGPL-3.0-only

package hostedmetrics

import (
	"time"

	"github.com/google/uuid"
)

// What hosted_counters names its rows.
const (
	metricRequests = "api_requests"       // every answer, by response class
	metricResults  = "api_sample_results" // every complete read, empty or nonempty
	samplesRead    = "samples_read"
)

// counterKey names one row of hosted_counters.
type counterKey struct {
	day                          time.Time // midnight UTC
	tenant                       uuid.UUID // uuid.Nil: no valid credential
	metric, operation, dimension string
}

// firstKey names one row of hosted_read_events.
type firstKey struct {
	tenant uuid.UUID
	day    time.Time // midnight UTC
}

// aggregate is what was observed between two flushes. Counters hold what to
// add to a row, firsts the earliest complete read.
type aggregate struct {
	counters map[counterKey]int64
	firsts   map[firstKey]time.Time
	// reads is how many observations came in, dropped how many of them did
	// not fit whole.
	reads, dropped int64
}

func newAggregate() aggregate {
	return aggregate{counters: map[counterKey]int64{}, firsts: map[firstKey]time.Time{}}
}

// keys is how many rows the aggregate touches: what it is bounded by.
func (a *aggregate) keys() int { return len(a.counters) + len(a.firsts) }

// count adds n to a counter. It reports false when the counter is new and
// there is no room for it.
func (a *aggregate) count(k counterKey, n int64, room int) bool {
	if _, ok := a.counters[k]; !ok && a.keys() >= room {
		return false
	}
	a.counters[k] += n
	return true
}

// first keeps at when it is the earliest read of the tenant on its day. It
// reports false when there is no room for that day.
func (a *aggregate) first(tenant uuid.UUID, at time.Time, room int) bool {
	k := firstKey{tenant, utcDay(at)}
	kept, ok := a.firsts[k]
	if !ok && a.keys() >= room {
		return false
	}
	if !ok || at.Before(kept) {
		a.firsts[k] = at
	}
	return true
}

// clamp moves what was observed before from to from.
func (a *aggregate) clamp(from time.Time) {
	old := *a
	a.counters, a.firsts = map[counterKey]int64{}, map[firstKey]time.Time{}
	for k, n := range old.counters {
		k.day = later(k.day, utcDay(from))
		a.count(k, n, old.keys())
	}
	for k, at := range old.firsts {
		a.first(k.tenant, later(at, from), old.keys())
	}
}

func utcDay(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
