// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// A page of the merged view of quantity samples is decided in memory, with
// the code of the export sweep (EachSample), so a page and an export cannot
// disagree. The rule written in SQL (family.covered) looks a better ranked
// record up once per record of the page, a thousand index scans; here the
// page costs a handful of statements whatever its size:
//
//   - blocks: the rows of the list in its order, as the view of every record
//     reads them, until enough of them are kept to fill the page;
//   - neighbours: the time and the stream of the records just outside those
//     blocks, which can cover a record at either edge.
//
// What a page knows is an interval of starts, [floor, ceil]: every record of
// the read's metrics starting there is in the classes' hist. A record is
// kept once every record that could cover it starts inside the interval.

const (
	// blockExtra is how many rows beyond the page the first block reads, so
	// that a small page is not read two rows at a time.
	blockExtra = 16
	// maxBlock bounds one block.
	maxBlock = 5000
)

// pageRow is one row of a block. Its sealed columns are filled by open,
// which only a record of the page is asked to do.
type pageRow struct {
	sweepItem
	open func(context.Context) error
}

type mergedPage struct {
	// sweep holds the rules, the classes and their order.
	*sweep
	db               Querier
	tenantID, userID uuid.UUID
	reader           *vault.Reader

	// tol and span are the largest of the rules of the read's metrics.
	tol, span int64
	// rows are the rows read and not covered, in the order of the list.
	rows []*pageRow
	// floor and ceil bound the starts of the records known, inclusive.
	floor, ceil int64
	// next is the read of the next block; more is false after the last.
	next normalized
	more bool
	read int
}

// mergedSamples is the page of q in the merged view.
func mergedSamples(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q normalized) (Page[Sample], error) {
	p, err := policy(ctx, db, tenantID, userID, q.Query)
	if err != nil {
		return Page[Sample]{}, err
	}
	m := newMergedPage(ctx, p, db, tenantID, userID, q)
	for {
		if err := m.block(ctx); err != nil {
			return Page[Sample]{}, err
		}
		m.judge()
		if len(m.rows) <= q.Limit && m.more {
			continue
		}
		if err := m.settle(ctx); err != nil {
			return Page[Sample]{}, err
		}
		if len(m.rows) > q.Limit || !m.more {
			break
		}
	}
	out := Page[Sample]{Records: []Sample{}}
	if len(m.rows) > q.Limit {
		m.rows = m.rows[:q.Limit]
		last := m.rows[q.Limit-1].s
		out.NextCursor = EncodeCursor(last.StartDate, last.ID)
	}
	for _, r := range m.rows {
		if err := r.open(ctx); err != nil {
			return Page[Sample]{}, fmt.Errorf("read: samples: scan: %w", err)
		}
		out.Records = append(out.Records, r.s)
	}
	return out, nil
}

func newMergedPage(ctx context.Context, p fusion.Policy, db Querier, tenantID, userID uuid.UUID, q normalized) *mergedPage {
	m := &mergedPage{
		sweep: newSweep(p, q, nil), db: db, tenantID: tenantID, userID: userID,
		reader: keysFor(ctx, tenantID, userID),
		floor:  math.MinInt64, ceil: math.MaxInt64, next: q, more: true,
	}
	widen := func(metric string) {
		r := m.rule(metric)
		m.tol, m.span = max(m.tol, r.tol), max(m.span, r.span)
	}
	widen(q.Type)
	if q.Type == "" {
		for metric := range m.metrics {
			widen(metric)
		}
	}
	// The rows before the first of the list are not known: those outside
	// the range, and those the cursor has passed.
	if q.desc() {
		if !q.End.IsZero() {
			m.ceil = q.End.UnixMicro() - 1
		}
		if q.paged {
			m.ceil = min(m.ceil, q.afterT.UnixMicro()-1)
		}
	} else {
		m.ceil = math.MinInt64
		if !q.Start.IsZero() {
			m.floor = q.Start.UnixMicro()
		}
		if q.paged {
			m.floor = max(m.floor, q.afterT.UnixMicro()+1)
		}
	}
	return m
}

// block reads the next rows of the list.
func (m *mergedPage) block(ctx context.Context) error {
	m.next.Limit = blockSize(m.q.Limit, m.read, len(m.rows))
	type found struct {
		row  *pageRow
		wear int
		key  string
	}
	pg, err := runOnce(ctx, m.db, m.tenantID, m.userID, list{
		table: "ohs_data.quantity_samples", timeCol: "start_date", typeCol: "quantity_type",
		cols: sampleSel.List("") + ", " + streamCols,
	}, m.next, func(r pgx.Rows) (found, time.Time, int64, error) {
		f := found{row: &pageRow{}}
		s := &f.row.s
		var err error
		f.row.open, err = sampleSel.ScanLater(m.reader, r, s.dest(), &f.wear, &f.key)
		s.utc()
		return f, s.StartDate, s.ID, err
	})
	if err != nil {
		return err
	}
	fresh := map[*sweepClass][]sweepSpan{}
	for _, f := range pg.Records {
		r := f.row
		slug := r.s.Provider
		if r.s.Source != nil {
			slug = *r.s.Source
		}
		r.cls = m.class(r.s.Type, slug, f.wear, f.key, false)
		r.start = r.s.StartDate.UnixMicro()
		r.end = r.start
		if r.s.EndDate != nil {
			r.end = r.s.EndDate.UnixMicro()
		}
		fresh[r.cls] = append(fresh[r.cls], sweepSpan{r.start, r.end})
		m.rows = append(m.rows, r)
	}
	m.read += len(pg.Records)
	m.more = pg.NextCursor != ""
	if m.more {
		last := pg.Records[len(pg.Records)-1].row.s
		m.next.afterT, m.next.afterID, m.next.paged = last.StartDate, last.ID, true
	}
	m.advance()
	return m.learn(ctx, fresh)
}

// blockSize is how many rows to read next for a page of limit records, when
// kept of the read rows so far are not covered: what is missing, at the rate
// seen, and a quarter more.
func blockSize(limit, read, kept int) int {
	if read == 0 {
		return limit + 1 + blockExtra
	}
	return min((limit+1-kept)*read/max(kept, 1)*5/4+blockExtra, maxBlock)
}

// advance moves the edge of the interval the list reads toward to the last
// row read. Another row may start at the same time as that one.
func (m *mergedPage) advance() {
	if m.q.desc() {
		// Not the lower of the two: the neighbours read below an earlier
		// block are only those that end late enough to cover its records.
		switch {
		case m.more:
			m.floor = m.next.afterT.UnixMicro() + 1
		case m.q.Start.IsZero():
			m.floor = math.MinInt64
		default:
			m.floor = m.q.Start.UnixMicro()
		}
		return
	}
	switch {
	case m.more:
		m.ceil = max(m.ceil, m.next.afterT.UnixMicro()-1)
	case m.q.End.IsZero():
		m.ceil = math.MaxInt64
	default:
		m.ceil = max(m.ceil, m.q.End.UnixMicro()-1)
	}
}

// learn adds records to the hist of their classes, and orders the streams
// only their key tells apart.
func (m *mergedPage) learn(ctx context.Context, fresh map[*sweepClass][]sweepSpan) error {
	byStart := func(a, b sweepSpan) int { return cmp.Compare(a.start, b.start) }
	for c, spans := range fresh {
		for _, x := range spans {
			c.maxLen = max(c.maxLen, x.end-x.start)
		}
		slices.SortFunc(spans, byStart)
		// A block comes whole before or after the ones read, most often.
		switch n := len(c.hist); {
		case n == 0 || c.hist[n-1].start <= spans[0].start:
			c.hist = append(c.hist, spans...)
		case spans[len(spans)-1].start <= c.hist[0].start:
			c.hist = append(spans, c.hist...)
		default:
			c.hist = append(c.hist, spans...)
			slices.SortFunc(c.hist, byStart)
		}
	}
	var tied []string
	for _, cs := range m.classes {
		for i, a := range cs {
			for _, b := range cs[:i] {
				if a.rank == b.rank && a.wear == b.wear {
					tied = append(tied, a.key, b.key)
				}
			}
		}
	}
	return m.sortKeys(ctx, m.db, tied)
}

// judge drops the rows a known record covers, and decides those no other
// record can.
func (m *mergedPage) judge() {
	m.rows = slices.DeleteFunc(m.rows, func(r *pageRow) bool {
		if r.decided {
			return false
		}
		if m.coveredByPast(&r.sweepItem) {
			return true
		}
		r.decided = r.start-m.span-m.tol >= m.floor && r.end+m.tol <= m.ceil
		return false
	})
}

// settle decides every row read: it widens the interval to the records that
// can cover one, then judges again.
func (m *mergedPage) settle(ctx context.Context) error {
	low, high := int64(math.MaxInt64), int64(math.MinInt64)
	for _, r := range m.rows {
		if !r.decided {
			low = min(low, r.start)
			high = max(high, min(r.end, r.start+m.span))
		}
	}
	if low == math.MaxInt64 {
		return nil // every row is decided
	}
	if err := m.neighbours(ctx, low, high); err != nil {
		return err
	}
	m.judge()
	return m.ask(ctx)
}

// neighbours reads the records outside the interval that can cover one that
// starts at low at the earliest and ends at high at the latest.
func (m *mergedPage) neighbours(ctx context.Context, low, high int64) error {
	var sets []string
	args := []any{customPlan, m.tenantID, m.userID}
	at := func(us int64) string {
		args = append(args, time.UnixMicro(us).UTC())
		return "$" + strconv.Itoa(len(args)-1) + "::timestamptz"
	}
	rows := "SELECT quantity_type, coalesce(source_slug, provider), " + streamCols +
		", start_date, coalesce(end_date, start_date) FROM ohs_data.quantity_samples r WHERE tenant_id = $1 AND user_id = $2"
	if m.q.Type != "" {
		args = append(args, m.q.Type)
		rows += " AND quantity_type = $3"
	}
	if from := low - m.span - m.tol; from < m.floor {
		// The records before the interval are many (a day of steps) and
		// few of them last until it.
		sets = append(sets, rows+" AND start_date >= "+at(from)+" AND start_date < "+at(m.floor)+
			" AND coalesce(end_date, start_date) >= "+at(low-m.tol))
		m.floor = from
	}
	if to := high + m.tol; to > m.ceil {
		sets = append(sets, rows+" AND start_date > "+at(m.ceil)+" AND start_date <= "+at(to))
		m.ceil = to
	}
	if len(sets) == 0 {
		return nil
	}
	found, err := m.db.Query(ctx, strings.Join(sets, " UNION ALL "), args...)
	if err != nil {
		return fmt.Errorf("read: samples: neighbours: %w", err)
	}
	defer found.Close()
	fresh := map[*sweepClass][]sweepSpan{}
	for found.Next() {
		var metric, slug, key string
		var wear int
		var start, end time.Time
		if err := found.Scan(&metric, &slug, &wear, &key, &start, &end); err != nil {
			return fmt.Errorf("read: samples: neighbours: %w", err)
		}
		c := m.class(metric, slug, wear, key, false)
		fresh[c] = append(fresh[c], sweepSpan{start.UnixMicro(), end.UnixMicro()})
	}
	if err := found.Err(); err != nil {
		return fmt.Errorf("read: samples: neighbours: %w", err)
	}
	return m.learn(ctx, fresh)
}

// ask decides the rows left with the rule written in SQL: records longer
// than their metric's longest span, near the edge of what was read, which
// any record starting before their end can cover. They are few, and reading
// every record up to the end of a week long one would not be cheap.
func (m *mergedPage) ask(ctx context.Context) error {
	var ids []int64
	first, last, end := int64(math.MaxInt64), int64(math.MinInt64), int64(math.MinInt64)
	for _, r := range m.rows {
		if !r.decided {
			ids = append(ids, r.s.ID)
			first, last, end = min(first, r.start), max(last, r.start), max(end, r.end)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	args := []any{customPlan, m.tenantID, m.userID}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args)-1)
	}
	at := func(us int64) time.Time { return time.UnixMicro(us).UTC() }
	sql := "SELECT id FROM ohs_data.quantity_samples r WHERE tenant_id = $1 AND user_id = $2 AND id = ANY(" + arg(ids) +
		") AND start_date >= " + arg(at(first)) + " AND start_date <= " + arg(at(last))
	if m.q.Type != "" {
		sql += " AND quantity_type = " + arg(m.q.Type)
	}
	sql += " AND " + quantityFamily.covered(bindMerge(m.p, nil, arg).window(at(first), at(end)), "r", m.q.Type)
	rows, err := m.db.Query(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("read: samples: long records: %w", err)
	}
	covered, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return fmt.Errorf("read: samples: long records: %w", err)
	}
	m.rows = slices.DeleteFunc(m.rows, func(r *pageRow) bool {
		if r.decided {
			return false
		}
		r.decided = true
		return slices.Contains(covered, r.s.ID)
	})
	return nil
}
