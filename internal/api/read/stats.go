// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
)

// Stats intervals.
const (
	IntervalHour = "hour"
	IntervalDay  = "day"
)

// MaxStatsBuckets bounds the number of intervals one stats query spans (an
// hourly range of about 13 months, a daily range of 27 years). A variable so
// tests can lower it.
var MaxStatsBuckets = 10000

// MaxStatsRows bounds one stats answer; past it Stats.Truncated is set.
var MaxStatsRows = 50000

// StatsQuery asks for the statistics of one quantity type per interval.
type StatsQuery struct {
	Type     string
	Interval string
	// Start and End bound the range, [Start, End); both are required. They
	// are widened to whole intervals in Location.
	Start, End time.Time
	// Location is the time zone of the intervals (a day is local midnight to
	// local midnight). Nil means UTC.
	Location *time.Location
	// Provider keeps one provider when set.
	Provider string
	// View is ViewMerged (the default) or ViewAll: every stream's series,
	// or per interval only the stream the merged reads rank first.
	View View
	// Policy ranks the user's sources in the merged view; nil reads the
	// user's stored order.
	Policy *fusion.Policy
}

// Stats is the answer of SampleStats.
type Stats struct {
	Type     string `json:"type"`
	Interval string `json:"interval"`
	TimeZone string `json:"tz"`
	View     View   `json:"view"`
	// Start and End are the range after widening to whole intervals.
	Start   time.Time     `json:"start"`
	End     time.Time     `json:"end"`
	Buckets []StatsBucket `json:"buckets"`
	// Truncated is true when more than MaxStatsRows rows matched: Buckets
	// holds the earliest ones.
	Truncated bool `json:"truncated"`
}

// StatsBucket is one interval of one stream: the samples of one provider,
// source and unit whose start falls in [Start, Start + interval). Streams are
// never added up, so a phone and a watch counting the same steps do not
// count twice: the merged view keeps the best ranked one per interval, the
// all view returns each.
type StatsBucket struct {
	Start    time.Time `json:"start"`
	Provider string    `json:"provider"`
	// Source is the app, bundle or device that recorded the samples, empty
	// when the provider names none.
	Source string  `json:"source"`
	Unit   *string `json:"unit"`
	Count  int64   `json:"count"`
	Sum    float64 `json:"sum"`
	Avg    float64 `json:"avg"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`

	// The keys that rank the bucket's stream in the merged view, while the
	// buckets are folded in Go (stats_fold.go); valued is true once a value
	// was folded in. They are cleared before the answer leaves.
	slug   string
	worn   int
	key    string
	valued bool
}

// SampleStats returns count, sum, mean, min and max of a quantity type per
// hour or per local day. It reads hourly statistics when the database has
// them and every interval is a whole number of hours in UTC (zones with a
// whole-hour offset), and the samples otherwise.
//
// The values are sealed, so the statistics are computed in Go
// (sealedStats), from the sealed hourly buckets or the samples, opened with
// the keys of the read's vault (WithVault). Without one a sealed row fails
// to open (vault.ErrNoVault).
func SampleStats(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q StatsQuery) (Stats, error) {
	loc := q.Location
	if loc == nil {
		loc = time.UTC
	}
	var step time.Duration
	switch q.Interval {
	case IntervalHour:
		step = time.Hour
	case IntervalDay:
		step = 24 * time.Hour
	default:
		return Stats{}, &QueryError{Msg: `interval must be "hour" or "day"`}
	}
	if q.Type == "" {
		return Stats{}, &QueryError{Msg: "the type parameter is required"}
	}
	if _, err := ParseView(string(q.View)); err != nil {
		return Stats{}, err
	}
	if q.Start.IsZero() || q.End.IsZero() {
		return Stats{}, &QueryError{Msg: "start and end are required"}
	}
	start, end := floorInterval(q.Start, q.Interval, loc), ceilInterval(q.End, q.Interval, loc)
	if !start.Before(end) {
		return Stats{}, &QueryError{Msg: "start must be before end"}
	}
	if n := end.Sub(start) / step; n > time.Duration(MaxStatsBuckets) {
		return Stats{}, &QueryError{Msg: fmt.Sprintf("the range spans %d intervals, more than %d: narrow start and end or use a longer interval", n, MaxStatsBuckets)}
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Stats{}, err
	}
	if err := knownQuantityType(ctx, db, tenantID, userID, q.Type); err != nil {
		return Stats{}, err
	}

	return sealedStats(ctx, db, tenantID, userID, q, start, end, step, loc)
}

// floorInterval returns the start of the interval holding t in loc.
func floorInterval(t time.Time, interval string, loc *time.Location) time.Time {
	l := t.In(loc)
	if interval == IntervalDay {
		return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	}
	return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), 0, 0, 0, loc)
}

// ceilInterval returns t when it starts an interval in loc, else the start
// of the next one.
func ceilInterval(t time.Time, interval string, loc *time.Location) time.Time {
	f := floorInterval(t, interval, loc)
	if f.Equal(t) {
		return f
	}
	if interval == IntervalDay {
		l := f.In(loc)
		return time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc)
	}
	return f.Add(time.Hour)
}

// wholeHourOffsets reports whether loc's UTC offset is a whole number of
// hours over all of [start, end), so its hours and days are sums of UTC hours.
func wholeHourOffsets(start, end time.Time, loc *time.Location) bool {
	for t := start.In(loc); t.Before(end); {
		if _, off := t.Zone(); off%3600 != 0 {
			return false
		}
		_, next := t.ZoneBounds()
		if next.IsZero() || !next.After(t) {
			return true
		}
		t = next
	}
	return true
}
