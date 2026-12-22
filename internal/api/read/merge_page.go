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
)

// A page of the merged view of quantity samples (a list of samples, or the
// samples of an observation list) is decided in memory, with the code of the
// export sweep (EachSample), so a page and an export cannot disagree. The rule written in SQL (family.covered) looks a better ranked
// record up once per record of the page, a thousand index scans; here the
// page costs a handful of statements whatever its size:
//
//   - blocks: the rows of the list in its order, as the view of every record
//     reads them, until enough of them are kept to fill the page;
//   - neighbours: the time and the stream of the records just outside those
//     blocks, which can cover a record at either edge.
//
// What a page knows is an interval of starts: every record of the read's
// metrics starting there is in the classes' hist. The neighbours of a metric
// widen the interval for that metric alone, since only a record of the same
// metric covers one, and a step count of the day before says nothing of a
// heart rate. A record is kept once every record that could cover it starts
// inside its metric's interval.

const (
	// blockExtra is how many rows beyond the page the first block reads, so
	// that a small page is not read two rows at a time.
	blockExtra = 16
	// maxBlock bounds one block.
	maxBlock = 5000
)

// pageRow is one row of a block. Its sealed columns, when the page reads
// them, are filled by open, which only a record of the page is asked to do.
type pageRow struct {
	sweepItem
	open func(context.Context) error
}

// pageColumns are the columns of a block: at least the id, the type, the
// provider, the source and the times of a sample, which scan reads into the
// row, and extra after them.
type pageColumns struct {
	cols string
	scan func(r pgx.Rows, row *pageRow, extra ...any) error
}

// interval bounds starts, inclusive.
type interval struct{ floor, ceil int64 }

type mergedPage struct {
	// sweep holds the rules, the classes and their order.
	*sweep
	db               Querier
	tenantID, userID uuid.UUID
	columns          pageColumns
	// types are the metrics read when they are several but not all of them
	// (q.Type names a single one).
	types []string
	// hide, when set, names the rows of a block the list leaves out, by id.
	// They still cover the others.
	hide func(context.Context, []*pageRow) (map[int64]bool, error)

	// rows are the rows read and not covered, in the order of the list.
	rows []*pageRow
	// blocks is the interval of the blocks read, known that of the metrics
	// whose neighbours were read too.
	blocks interval
	known  map[string]interval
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
	reader := keysFor(ctx, tenantID, userID)
	m := newMergedPage(p, db, tenantID, userID, q, nil, pageColumns{sampleSel.List(""),
		func(r pgx.Rows, row *pageRow, extra ...any) (err error) {
			row.open, err = sampleSel.ScanLater(reader, r, row.s.dest(), extra...)
			return err
		}})
	if err := m.fill(ctx); err != nil {
		return Page[Sample]{}, err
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

// newMergedPage is a page of q: of the samples of q.Type, of types when q
// names no type, or of every type when types is nil too.
func newMergedPage(p fusion.Policy, db Querier, tenantID, userID uuid.UUID, q normalized, types []string, columns pageColumns) *mergedPage {
	m := &mergedPage{
		sweep: newSweep(p, q, nil), db: db, tenantID: tenantID, userID: userID,
		columns: columns, types: types,
		blocks: interval{math.MinInt64, math.MaxInt64}, known: map[string]interval{}, next: q, more: true,
	}
	for _, t := range types {
		m.metrics[t] = true
	}
	// The rows before the first of the list are not known: those outside
	// the range, and those the cursor has passed.
	if q.desc() {
		if !q.End.IsZero() {
			m.blocks.ceil = q.End.UnixMicro() - 1
		}
		if q.paged {
			m.blocks.ceil = min(m.blocks.ceil, q.afterT.UnixMicro()-1)
		}
	} else {
		m.blocks.ceil = math.MinInt64
		if !q.Start.IsZero() {
			m.blocks.floor = q.Start.UnixMicro()
		}
		if q.paged {
			m.blocks.floor = max(m.blocks.floor, q.afterT.UnixMicro()+1)
		}
	}
	return m
}

// fill reads the list until rows holds more than q.Limit records, all of
// them decided, or every record left of it.
func (m *mergedPage) fill(ctx context.Context) error {
	for {
		if err := m.block(ctx); err != nil {
			return err
		}
		m.judge()
		if len(m.rows) <= m.q.Limit && m.more {
			continue
		}
		if err := m.settle(ctx); err != nil {
			return err
		}
		if len(m.rows) > m.q.Limit || !m.more {
			return nil
		}
	}
}

// block reads the next rows of the list.
func (m *mergedPage) block(ctx context.Context) error {
	m.next.Limit = blockSize(m.q.Limit, m.read, len(m.rows))
	type found struct {
		row  *pageRow
		wear int
		key  string
	}
	l := list{table: "ohs_data.quantity_samples", timeCol: "start_date", typeCol: "quantity_type",
		cols: m.columns.cols + ", " + streamCols}
	if m.types != nil {
		l.where = func(arg func(any) string, _ normalized) []string {
			return []string{"quantity_type = ANY(" + arg(m.types) + "::text[])"}
		}
	}
	pg, err := runOnce(ctx, m.db, m.tenantID, m.userID, l, m.next, func(r pgx.Rows) (found, time.Time, int64, error) {
		f := found{row: &pageRow{}}
		err := m.columns.scan(r, f.row, &f.wear, &f.key)
		f.row.s.utc()
		return f, f.row.s.StartDate, f.row.s.ID, err
	})
	if err != nil {
		return err
	}
	var hidden map[int64]bool
	if m.hide != nil {
		rows := make([]*pageRow, len(pg.Records))
		for i, f := range pg.Records {
			rows[i] = f.row
		}
		if hidden, err = m.hide(ctx, rows); err != nil {
			return err
		}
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
		if !hidden[r.s.ID] {
			m.rows = append(m.rows, r)
		}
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

// advance moves the edge of the intervals the list reads toward to the last
// row read. Another row may start at the same time as that one.
func (m *mergedPage) advance() {
	if m.q.desc() {
		switch {
		case m.more:
			m.blocks.floor = m.next.afterT.UnixMicro() + 1
		case m.q.Start.IsZero():
			m.blocks.floor = math.MinInt64
		default:
			m.blocks.floor = m.q.Start.UnixMicro()
		}
		// Not the lower of the two: the neighbours read below an earlier
		// block are only those that end late enough to cover its records.
		for metric, k := range m.known {
			m.known[metric] = interval{m.blocks.floor, k.ceil}
		}
		return
	}
	switch {
	case m.more:
		m.blocks.ceil = max(m.blocks.ceil, m.next.afterT.UnixMicro()-1)
	case m.q.End.IsZero():
		m.blocks.ceil = math.MaxInt64
	default:
		m.blocks.ceil = max(m.blocks.ceil, m.q.End.UnixMicro()-1)
	}
	for metric, k := range m.known {
		m.known[metric] = interval{k.floor, max(k.ceil, m.blocks.ceil)}
	}
}

// interval is what the page knows of metric.
func (m *mergedPage) interval(metric string) interval {
	if k, ok := m.known[metric]; ok {
		return k
	}
	return m.blocks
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
		rule, k := m.rule(r.s.Type), m.interval(r.s.Type)
		r.decided = r.start-rule.span-rule.tol >= k.floor && r.end+rule.tol <= k.ceil
		return false
	})
}

// edge is the undecided rows of the metrics whose rules reach alike: the
// first starts at low and the last ends at high.
type edge struct {
	tol, span int64
	metrics   []string
	low, high int64
}

// settle decides every row read: it widens the intervals to the records that
// can cover one, then judges again.
func (m *mergedPage) settle(ctx context.Context) error {
	var edges []*edge
	for _, r := range m.rows {
		if r.decided {
			continue
		}
		rule := m.rule(r.s.Type)
		i := slices.IndexFunc(edges, func(e *edge) bool { return e.tol == rule.tol && e.span == rule.span })
		if i < 0 {
			i = len(edges)
			edges = append(edges, &edge{tol: rule.tol, span: rule.span, low: math.MaxInt64, high: math.MinInt64})
		}
		e := edges[i]
		if !slices.Contains(e.metrics, r.s.Type) {
			e.metrics = append(e.metrics, r.s.Type)
		}
		e.low = min(e.low, r.start)
		e.high = max(e.high, min(r.end, r.start+rule.span))
	}
	if len(edges) == 0 {
		return nil // every row is decided
	}
	if err := m.neighbours(ctx, edges); err != nil {
		return err
	}
	m.judge()
	return m.ask(ctx)
}

// neighbours reads, for each edge, the records outside the interval of its
// metrics that can cover one of its rows.
func (m *mergedPage) neighbours(ctx context.Context, edges []*edge) error {
	var sets []string
	args := []any{customPlan, m.tenantID, m.userID}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args)-1)
	}
	at := func(us int64) string { return arg(time.UnixMicro(us).UTC()) + "::timestamptz" }
	for _, e := range edges {
		all := interval{math.MinInt64, math.MaxInt64} // what is known of every metric of the edge
		for _, metric := range e.metrics {
			k := m.interval(metric)
			all = interval{max(all.floor, k.floor), min(all.ceil, k.ceil)}
		}
		from, to := e.low-e.span-e.tol, e.high+e.tol
		if from >= all.floor && to <= all.ceil {
			continue
		}
		var of string
		if len(e.metrics) == 1 {
			of = " = " + arg(e.metrics[0])
		} else {
			of = " = ANY(" + arg(e.metrics) + "::text[])"
		}
		rows := "SELECT quantity_type, coalesce(source_slug, provider), " + streamCols +
			", start_date, coalesce(end_date, start_date) FROM ohs_data.quantity_samples r" +
			" WHERE tenant_id = $1 AND user_id = $2 AND quantity_type" + of
		if from < all.floor {
			// The records before the interval are many (a day of steps) and
			// few of them last until it.
			sets = append(sets, rows+" AND start_date >= "+at(from)+" AND start_date < "+at(all.floor)+
				" AND coalesce(end_date, start_date) >= "+at(e.low-e.tol))
		}
		if to > all.ceil {
			sets = append(sets, rows+" AND start_date > "+at(all.ceil)+" AND start_date <= "+at(to))
		}
		for _, metric := range e.metrics {
			k := m.interval(metric)
			m.known[metric] = interval{min(k.floor, from), max(k.ceil, to)}
		}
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
	sql += " AND " + quantityFamily.covered(bindMerge(m.p, m.types, arg).window(at(first), at(end)), "r", m.q.Type)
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
