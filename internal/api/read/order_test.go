// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/vault/series"
)

func TestParseOrder(t *testing.T) {
	for in, want := range map[string]Order{"": OrderAsc, "asc": OrderAsc, "desc": OrderDesc} {
		got, err := ParseOrder(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"DESC", "newest", "descending", " desc"} {
		_, err := ParseOrder(bad)
		var qe *QueryError
		require.ErrorAs(t, err, &qe, bad)
		assert.Equal(t, "order must be asc or desc", qe.Msg)
	}

	n, err := Query{}.normalize(false)
	require.NoError(t, err)
	assert.False(t, n.desc(), "ascending by default")
	n, err = Query{Order: OrderDesc}.normalize(false)
	require.NoError(t, err)
	assert.True(t, n.desc())
	_, err = Query{Order: "sideways"}.normalize(false)
	var qe *QueryError
	assert.ErrorAs(t, err, &qe)
}

// windowedDesc reads back from the upper bound through the windows: it
// stops at the first window that fills the page or before which no record
// starts, and reads with no start after the last window.
func TestWindowedDesc(t *testing.T) {
	latest := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	type call struct{ start, end time.Time }

	run := func(until time.Time, records []time.Time, limit int) (Page[time.Time], []call) {
		var calls []call
		last := func(before time.Time) (time.Time, error) {
			var t time.Time
			for _, r := range records {
				if (before.IsZero() || r.Before(before)) && r.After(t) {
					t = r
				}
			}
			return t, nil
		}
		pg, err := windowedDesc(until, last, func(start, end time.Time) (Page[time.Time], error) {
			calls = append(calls, call{start, end})
			out := Page[time.Time]{Records: []time.Time{}}
			for i := len(records) - 1; i >= 0; i-- {
				r := records[i]
				if (!start.IsZero() && r.Before(start)) || (!end.IsZero() && !r.Before(end)) {
					continue
				}
				if len(out.Records) == limit {
					out.NextCursor = "more"
					break
				}
				out.Records = append(out.Records, r)
			}
			return out, nil
		})
		require.NoError(t, err)
		return pg, calls
	}

	// No record at all: one read with no bounds.
	pg, calls := run(time.Time{}, nil, 10)
	assert.Empty(t, pg.Records)
	assert.Equal(t, []call{{}}, calls)

	// The first window, ending just after the latest record, fills the page.
	recent := []time.Time{latest.Add(-3 * time.Hour), latest.Add(-2 * time.Hour), latest.Add(-time.Hour), latest}
	pg, calls = run(time.Time{}, recent, 2)
	assert.Equal(t, []time.Time{latest, latest.Add(-time.Hour)}, pg.Records)
	assert.Equal(t, "more", pg.NextCursor)
	end := latest.Add(time.Microsecond)
	assert.Equal(t, []call{{end.Add(-mergedWindows[0]), end}}, calls)

	// Nothing before the first window: its short page is the last one.
	pg, calls = run(time.Time{}, recent, 10)
	assert.Len(t, pg.Records, 4)
	assert.Empty(t, pg.NextCursor)
	assert.Len(t, calls, 1)

	// A record a year before: every window is read, then the open one.
	old := append([]time.Time{latest.AddDate(-1, 0, 0)}, recent...)
	pg, calls = run(time.Time{}, old, 10)
	assert.Len(t, pg.Records, 5)
	assert.Equal(t, latest.AddDate(-1, 0, 0), pg.Records[4])
	require.Len(t, calls, len(mergedWindows)+1)
	assert.Equal(t, call{end: end}, calls[len(calls)-1])

	// A given upper bound (an end, or a cursor) is the first window's end.
	until := latest.Add(-90 * time.Minute)
	pg, calls = run(until, recent, 10)
	assert.Equal(t, []time.Time{latest.Add(-2 * time.Hour), latest.Add(-3 * time.Hour)}, pg.Records)
	assert.Equal(t, []call{{until.Add(-mergedWindows[0]), until}}, calls)
}

func TestWindowedDescError(t *testing.T) {
	boom := errors.New("boom")
	_, err := windowedDesc(time.Time{}, func(time.Time) (time.Time, error) { return time.Time{}, boom },
		func(time.Time, time.Time) (Page[int], error) { return Page[int]{}, nil })
	assert.ErrorIs(t, err, boom)
}

// A route held in a blob pages newest first by the same cursor as rows.
func TestRouteOfBlobDesc(t *testing.T) {
	at := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	b := seriesBlob{ingested: at}
	for i, s := range []int{0, 60, 60, 120, 180} {
		p := series.Point{At: at.Add(time.Duration(s) * time.Second).UnixMicro()}
		p.V[series.RouteLatitude] = float64(i)
		b.points = append(b.points, p)
	}
	page := func(q Query) Page[RoutePoint] {
		n, err := q.normalize(false)
		require.NoError(t, err)
		return routeOfBlob(b, 7, Provenance{}, n)
	}
	var ids []int64
	q := Query{Order: OrderDesc, Limit: 2}
	for range 5 {
		pg := page(q)
		for _, p := range pg.Records {
			ids = append(ids, p.ID)
		}
		if pg.NextCursor == "" {
			break
		}
		q.Cursor = pg.NextCursor
	}
	assert.Equal(t, []int64{5, 4, 3, 2, 1}, ids, "newest first, the later of two points at one time first")

	pg := page(Query{Order: OrderDesc, Start: at.Add(time.Minute), End: at.Add(3 * time.Minute)})
	ids = nil
	for _, p := range pg.Records {
		ids = append(ids, p.ID)
	}
	assert.Equal(t, []int64{4, 3, 2}, ids, "the window [start, end) newest first")
}
