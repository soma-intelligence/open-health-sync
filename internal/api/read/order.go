// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Order is the direction of a list over time.
type Order string

// Orders.
const (
	// OrderAsc, the default, lists oldest first.
	OrderAsc Order = "asc"
	// OrderDesc lists newest first: by time then id, both descending.
	OrderDesc Order = "desc"
)

// ParseOrder reads an order parameter; empty is OrderAsc.
func ParseOrder(v string) (Order, error) {
	switch Order(v) {
	case "", OrderAsc:
		return OrderAsc, nil
	case OrderDesc:
		return OrderDesc, nil
	}
	return "", &QueryError{Msg: "order must be asc or desc"}
}

// desc reports whether q lists newest first.
func (q Query) desc() bool { return q.Order == OrderDesc }

// ascOnly refuses a newest first read of a list that is served oldest first
// only; what names the list in the message.
func (q Query) ascOnly(what string) error {
	if q.desc() {
		return &QueryError{Msg: "order=desc is not supported for " + what + ": they are listed oldest first"}
	}
	return nil
}

// span is the window [since, until) the records of a page of q start in:
// the query's bounds narrowed by the cursor, a zero time open.
func (q normalized) span() (since, until time.Time) {
	since, until = q.Start, q.End
	if !q.paged {
		return since, until
	}
	if q.desc() {
		// A page newest first holds the records at or before the cursor;
		// Postgres keeps microseconds.
		if u := q.afterT.Add(time.Microsecond); until.IsZero() || u.Before(until) {
			until = u
		}
	} else if q.afterT.After(since) {
		since = q.afterT
	}
	return since, until
}

// windowedDesc is windowed newest first: it reads a page that ends at until
// and has no start back through mergedWindows. read(start, end) is the page
// of [start, end). A window that fills the page gives it, as does one before
// which no record starts. last(t) is the start of the latest record before
// t (any record when t is zero), zero when none; when until is zero, the
// first window ends just after the latest record.
func windowedDesc[T any](until time.Time, last func(time.Time) (time.Time, error),
	read func(start, end time.Time) (Page[T], error)) (Page[T], error) {
	if until.IsZero() {
		t, err := last(time.Time{})
		if err != nil {
			return Page[T]{}, err
		}
		if t.IsZero() {
			return read(time.Time{}, time.Time{})
		}
		until = t.Add(time.Microsecond)
	}
	for _, w := range mergedWindows {
		start := until.Add(-w)
		pg, err := read(start, until)
		if err != nil || pg.NextCursor != "" {
			return pg, err
		}
		prev, err := last(start)
		if err != nil {
			return Page[T]{}, err
		}
		if prev.IsZero() {
			return pg, nil
		}
	}
	return read(time.Time{}, until)
}

// lastBefore is the latest time of the rows of sets (args bound as $1...)
// before before (any row when before is zero), or the zero time.
func lastBefore(ctx context.Context, db Querier, sets []timed, args []any, before time.Time) (time.Time, error) {
	parts := make([]string, len(sets))
	n := len(args)
	if !before.IsZero() {
		args = append(args, before)
	}
	for i, s := range sets {
		q := "SELECT " + s.time + " AS t FROM " + s.rows
		if !before.IsZero() {
			q += fmt.Sprintf(" AND %s < $%d::timestamptz", s.time, n+1)
		}
		parts[i] = "(" + q + " ORDER BY 1 DESC LIMIT 1)"
	}
	var t *time.Time
	if err := db.QueryRow(ctx, "SELECT max(t) FROM ("+strings.Join(parts, " UNION ALL ")+") f", args...).Scan(&t); err != nil {
		return time.Time{}, fmt.Errorf("read: last record: %w", err)
	}
	if t == nil {
		return time.Time{}, nil
	}
	return *t, nil
}
