// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"cmp"
	"context"
	"fmt"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// perDayDerive is a naive derivation, day by day, kept as the reference the set
// based one is compared with: a lookup, a read of the records around the day, a
// quadratic merge (naiveTotals) and an upsert (or a delete) per day.
func perDayDerive(ctx context.Context, tx TxLike, sc scope, days map[dayKey]*time.Location) (written, skipped int, err error) {
	const drop = `DELETE FROM ohs_data.daily_summaries
		WHERE tenant_id = $1 AND user_id = $2 AND content_hash = $3 AND summary_date = $4`
	columns := dailyShape.columns(sc)
	tail := derivedUpsertTail
	if sc.uv != nil {
		tail = derivedUpsertTailSealed
	}
	upsert := insertHead(tDaily, columns) + placeholders(1, len(columns)) + tail
	for _, k := range sortedDays(days) {
		hash := derivedHash(sc, k.provider, k.day)
		sums, loc, err := naiveTotals(ctx, tx, sc, k)
		if err != nil {
			return written, skipped, err
		}
		figures, heartLoc, err := naiveFigures(ctx, tx, sc, k)
		if err != nil {
			return written, skipped, err
		}
		for r, err := range openRows(ctx, tx, sc.uv, tDaily, `SELECT * FROM ohs_data.daily_summaries
			WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 AND summary_date = $4 AND content_hash <> $5`,
			[]any{sc.tenant, sc.user, k.provider, k.day, hash}) {
			if err != nil {
				return written, skipped, err
			}
			sums = nil
			for f := range figures {
				if r[f] != nil {
					delete(figures, f)
				}
			}
		}
		if len(sums) == 0 {
			loc = heartLoc
		}
		if len(sums)+len(figures) == 0 {
			if _, err := tx.Exec(ctx, drop, sc.tenant, sc.user, hash, k.day); err != nil {
				return written, skipped, err
			}
			continue
		}
		row, err := dailyShape.finish(sc, derivedRow(sc, k, loc, hash, sums, figures))
		if err != nil {
			return written, skipped, err
		}
		tag, err := tx.Exec(ctx, upsert, row...)
		if err != nil {
			return written, skipped, err
		}
		if tag.RowsAffected() > 0 {
			written++
		} else {
			skipped++
		}
	}
	return written, skipped, nil
}

// naiveTotals merges each additive type of one provider and day by comparing
// every record around it with every other. A type without a record dated on the day
// takes the total of its intervals. It knows nothing of typed records, and takes a
// source to have one name.
func naiveTotals(ctx context.Context, tx TxLike, sc scope, k dayKey) (map[string]DayTotal, *time.Location, error) {
	orders, err := fusion.LoadPriorities(ctx, tx, sc.tenant, sc.user)
	if err != nil {
		return nil, nil, err
	}
	byType := map[string][]dayRecord{}
	for r, err := range openRows(ctx, tx, sc.uv, tQuantity, `
		SELECT * FROM ohs_data.quantity_samples
		WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 AND quantity_type = ANY($4)
		  AND start_date >= $5 AND start_date < $6`,
		[]any{sc.tenant, sc.user, k.provider, dayTypes, k.day.AddDate(0, 0, -3), k.day.AddDate(0, 0, 4)}) {
		if err != nil {
			return nil, nil, err
		}
		get := func(c string) any { return r[c] }
		rec := dayRecord{start: r["start_date"].(time.Time), zone: sampleLocation(map[string]any{MetadataTimezone: r.text("tz")})}
		rec.end = rec.start
		if end, ok := r["end_date"].(time.Time); ok && end.After(rec.start) {
			rec.end = end
		}
		rec.value, _ = r.float("value")
		rec.source = DaySource{Source: recordSlug(get), Name: r.text("source_name"), BundleID: r.text("source_bundle_id"),
			DeviceID: r.text("device_id"), Worn: quantityWorn(recordSlug(get), r["metadata"], get)}
		byType[r.text("quantity_type")] = append(byType[r.text("quantity_type")], rec)
	}
	totals := map[string]DayTotal{}
	var first dayRecord
	on := func(r dayRecord) bool { return dateOnly(r.start.In(r.zone)).Equal(k.day) }
	for _, qt := range additiveTypes {
		recs := byType[qt]
		if !slices.ContainsFunc(recs, on) {
			recs = byType[intradayOf[qt]]
		}
		order := fusion.NewPolicy(orders, nil).Order(qt)
		// better ranks source a before source b on the day.
		better := func(a, b DaySource) bool {
			rank := func(s DaySource) int {
				if i := slices.Index(order, s.Source); i >= 0 {
					return i
				}
				return len(order)
			}
			if x, y := rank(a), rank(b); x != y {
				return x < y
			}
			if a.Worn != b.Worn {
				return a.Worn
			}
			measure := func(s DaySource) (covered time.Duration, sum *big.Rat) {
				sum = new(big.Rat)
				var edges []time.Time
				for _, r := range recs {
					if r.source == s && on(r) {
						sum.Add(sum, ratOf(r.value))
						edges = append(edges, r.start, r.end)
					}
				}
				slices.SortFunc(edges, time.Time.Compare)
				for i := 1; i < len(edges); i++ {
					if slices.ContainsFunc(recs, func(r dayRecord) bool {
						return r.source == s && on(r) && !r.start.After(edges[i-1]) && !r.end.Before(edges[i])
					}) {
						covered += edges[i].Sub(edges[i-1])
					}
				}
				return covered, sum
			}
			ca, sa := measure(a)
			cb, sb := measure(b)
			if ca != cb {
				return ca > cb
			}
			if c := sa.Cmp(sb); c != 0 {
				return c > 0
			}
			return a.key() < b.key()
		}
		t, sum, parts := DayTotal{Unknown: true}, new(big.Rat), map[DaySource]*big.Rat{}
		for _, r := range recs {
			if !on(r) || slices.ContainsFunc(recs, func(b dayRecord) bool {
				if b.source == r.source || b.end.Before(r.start) || b.start.After(r.end) || b.start.Before(r.start.Add(-dayMaxSpan)) {
					return false
				}
				touch := r.start.Before(r.end) && b.start.Before(b.end) && (b.start.Equal(r.end) || b.end.Equal(r.start))
				return !touch && better(b.source, r.source)
			}) {
				continue
			}
			if t.Records == 0 {
				t.Min, t.Max = r.value, r.value
			}
			t.Records++
			t.Min, t.Max = min(t.Min, r.value), max(t.Max, r.value)
			sum.Add(sum, ratOf(r.value))
			if parts[r.source] == nil {
				parts[r.source] = new(big.Rat)
			}
			parts[r.source].Add(parts[r.source], ratOf(r.value))
			if first.zone == nil || r.start.Before(first.start) || r.start.Equal(first.start) && r.zone.String() < first.zone.String() {
				first = r
			}
		}
		if t.Records == 0 {
			continue
		}
		t.Value, _ = sum.Float64()
		for s, part := range parts {
			s.Share, _ = part.Float64()
			s.Share /= t.Value
			t.Sources = append(t.Sources, s)
		}
		slices.SortFunc(t.Sources, func(a, b DaySource) int {
			if a.Share != b.Share {
				return cmp.Compare(b.Share, a.Share)
			}
			a.Share, b.Share = 0, 0
			if better(a, b) {
				return -1
			}
			return 1
		})
		totals[qt] = t
	}
	return totals, first.zone, nil
}

// naiveFigures looks for the heart records of a day among all those of the user. A record of HRV shorter than three hours
// that names no date counts for nothing within three hours of a longer one of its source, and beside one on its day.
func naiveFigures(ctx context.Context, tx TxLike, sc scope, k dayKey) (map[string]DayFigure, *time.Location, error) {
	orders, err := fusion.LoadPriorities(ctx, tx, sc.tenant, sc.user)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]DayFigure{}
	var first dayRecord
	for qt, field := range map[string]string{model.QTRestingHeartRate: "resting_hr", model.QTHRVRMSSD: "hrv_avg_ms"} {
		bySource := map[DaySource][]dayRecord{}
		long := func(r dayRecord) bool { return field == "hrv_avg_ms" && r.end.Sub(r.start) >= 3*time.Hour }
		type dated struct {
			dayRecord
			date  string
			named bool
		}
		var all []dated
		for r, err := range openRows(ctx, tx, sc.uv, tQuantity, `SELECT * FROM ohs_data.quantity_samples
			WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 AND quantity_type = $4`, []any{sc.tenant, sc.user, k.provider, qt}) {
			if err != nil {
				return nil, nil, err
			}
			rec := dayRecord{start: r["start_date"].(time.Time), zone: sampleLocation(map[string]any{MetadataTimezone: r.text("tz")})}
			last := rec.start
			rec.end = rec.start
			if end, ok := r["end_date"].(time.Time); ok && end.After(rec.start) {
				rec.end, last = end, end.Add(-time.Microsecond)
			}
			date, s := last.In(rec.zone).Format(time.DateOnly), textOf(metaText(r["metadata"], model.MetadataSummaryDate))
			if s != "" {
				date = s
			}
			rec.value, _ = r.float("value")
			get := func(c string) any { return r[c] }
			rec.source = DaySource{Source: recordSlug(get), Name: r.text("source_name"), Worn: quantityWorn(recordSlug(get), r["metadata"], get), Share: 1}
			all = append(all, dated{rec, date, s != ""})
		}
		for _, r := range all {
			if r.date != k.day.Format(time.DateOnly) || field == "hrv_avg_ms" && !long(r.dayRecord) && slices.ContainsFunc(all, func(l dated) bool {
				if !long(l.dayRecord) || l.source != r.source {
					return false
				}
				near := !r.named && !r.end.Before(l.start.Add(-3*time.Hour)) && !r.start.After(l.end.Add(3*time.Hour))
				return near || l.date == r.date
			}) {
				continue
			}
			bySource[r.source] = append(bySource[r.source], r.dayRecord)
		}
		order := fusion.NewPolicy(orders, nil).Order(qt)
		var best *DaySource
		for src := range bySource {
			rank := func(s DaySource) string {
				i, unworn := slices.Index(order, s.Source), 0
				if i < 0 {
					i = len(order)
				}
				if !s.Worn {
					unworn = 1
				}
				windows := 1
				if field != "hrv_avg_ms" || slices.ContainsFunc(bySource[s], long) {
					windows = 0
				}
				return fmt.Sprintf("%06d|%d|%d|%06d|%s", i, unworn, windows, 999999-len(bySource[s]), s.key())
			}
			if best == nil || rank(src) < rank(*best) {
				best = &src
			}
		}
		if best == nil {
			continue
		}
		sum := new(big.Rat)
		for _, r := range bySource[*best] {
			sum.Add(sum, ratOf(r.value))
			if first.zone == nil || r.start.Before(first.start) || r.start.Equal(first.start) && r.zone.String() < first.zone.String() {
				first = r
			}
		}
		f := DayFigure{Records: len(bySource[*best]), Source: *best}
		f.value, _ = sum.Quo(sum, big.NewRat(int64(f.Records), 1)).Float64()
		out[field] = f
	}
	return out, first.zone, nil
}

type deriveFunc func(context.Context, TxLike, scope, map[dayKey]*time.Location) (int, int, error)

func (e *env) deriveWith(user uuid.UUID, fn deriveFunc, days map[dayKey]*time.Location) (int, int) {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	require.NoError(e.t, err)
	defer tx.Rollback(ctx) //nolint:errcheck
	n, k, err := fn(ctx, tx, e.modeScope(user), days)
	require.NoError(e.t, err)
	require.NoError(e.t, tx.Commit(ctx))
	return n, k
}

// modeScope is the scope of a write for user: with the user's keys, or
// without when the env writes clear rows (eachMode).
func (e *env) modeScope(user uuid.UUID) scope {
	sc := scope{tenant: e.tenant, user: user, provider: "dev"}
	if !e.clear {
		sc.uv = e.keys(e.tenant, user)
	}
	return sc
}

// writeMode is writeFor in the env's mode.
func (e *env) writeMode(user uuid.UUID, acc *model.MapResult) Counts {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	require.NoError(e.t, err)
	defer tx.Rollback(ctx) //nolint:errcheck
	c, err := NewWriter(smallCopy).WriteAccumulated(ctx, tx, e.modeScope(user), acc)
	require.NoError(e.t, err)
	require.NoError(e.t, tx.Commit(ctx))
	return c
}

// summaries dumps a user's daily summaries, opened, without the columns that
// name the user (the derived hash covers the user id).
func (e *env) summaries(user uuid.UUID) []string {
	e.t.Helper()
	rows, err := e.read().Query(context.Background(), `
		SELECT concat_ws('|', provider, source_slug, summary_date, step_count, active_kcal, total_kcal, distance_m,
		                 floors_climbed, readiness_score, resting_hr, hrv_avg_ms, metadata::text, captured_at)
		FROM ohs_data.daily_summaries WHERE tenant_id = $1 AND user_id = $2
		ORDER BY provider, summary_date, derived`, e.tenant, user)
	require.NoError(e.t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(e.t, err)
	return out
}

// The set based derivation writes exactly what the per-day one wrote, on days
// in several zones (a DST day among them), two providers, overlapping
// sources, a day that has a provider summary and a day whose samples are gone.
func TestDeriveDailySummariesMatchesPerDayReference(t *testing.T) {
	eachMode(t, testDeriveDailySummariesMatchesPerDayReference)
}

func testDeriveDailySummariesMatchesPerDayReference(t *testing.T, e *env) {
	ref, set := e.user, e.newUser(e.tenant)
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	paris, err := time.LoadLocation("Europe/Paris")
	require.NoError(t, err)

	n := 0
	sample := func(provider, qt string, v float64, at time.Time, tz, source string) model.QuantitySample {
		n++
		md := map[string]any{}
		if tz != "" {
			md[MetadataTimezone] = tz
		}
		return model.QuantitySample{Provider: provider, QuantityType: qt, Value: v, Unit: "count", StartDate: at.UTC(), EndDate: at.UTC(),
			SourceName: source, Metadata: md, ContentHash: fmt.Sprintf("h%d", n)}
	}
	var samples []model.QuantitySample
	// Los Angeles, around the 2026-03-08 spring forward (a 23 hour day), two
	// sources that count the same steps.
	for d := 6; d <= 9; d++ {
		for h := 0; h < 24; h += 5 {
			at := time.Date(2026, 3, d, h, 30, 0, 0, la)
			samples = append(samples,
				sample("dev", model.QTStepCount, float64(100+d*h), at, "America/Los_Angeles", "phone"),
				sample("dev", model.QTStepCount, float64(90+d*h)+0.1, at, "America/Los_Angeles", "watch"),
				sample("dev", model.QTActiveEnergyBurned, 12.3+float64(h), at, "America/Los_Angeles", "watch"),
				sample("dev", model.QTBasalEnergyBurned, 70.07, at, "America/Los_Angeles", "watch"),
			)
		}
	}
	// Paris, the same instants land on other calendar days.
	for h := 0; h < 48; h += 7 {
		at := time.Date(2026, 3, 20, h, 10, 0, 0, paris)
		samples = append(samples,
			sample("dev", model.QTDistanceWalkingRunning, 300.5+float64(h), at, "Europe/Paris", "phone"),
			sample("dev", "distance_cycling", 1000.25, at, "Europe/Paris", "bike"),
			sample("dev", model.QTFlightsClimbed, 2, at, "Europe/Paris", "phone"),
			sample("dev", model.QTTotalEnergyBurned, 99.9, at, "Europe/Paris", "phone"),
		)
	}
	// No zone: UTC days. A second provider on the same days.
	for h := 0; h < 72; h += 9 {
		at := time.Date(2026, 4, 1, h, 0, 0, 0, time.UTC)
		samples = append(samples,
			sample("dev", model.QTStepCount, 250, at, "", ""),
			sample("other", model.QTStepCount, 333, at, "", "ring"),
			sample("other", model.QTHeartRate, 61, at, "", "ring"), // in no daily figure
			sample("other", model.QTRestingHeartRate, 50+float64(h), at, "", "ring"),
		)
	}
	steps := 4321
	// A figure the summary of the 7th does not hold.
	samples = append(samples, sample("dev", model.QTHRVRMSSD, 44, time.Date(2026, 3, 7, 5, 0, 0, 0, la), "America/Los_Angeles", "watch"))
	acc := &model.MapResult{
		QuantitySamples: samples,
		// 2026-03-07 has a provider summary of its own: no total is derived.
		DailySummaries: []model.DailySummary{{Provider: "dev", SummaryDate: time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC),
			StepCount: &steps, ContentHash: "own"}},
	}
	gone := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)
	for _, user := range []uuid.UUID{ref, set} {
		e.writeMode(user, acc)
		// A day whose only sample is deleted after its derived row was written.
		e.writeMode(user, &model.MapResult{QuantitySamples: []model.QuantitySample{
			sample("dev", model.QTStepCount, 10, gone, "", "")}})
	}
	days := touchedDays(scope{provider: "dev"}, acc)
	goneDays := map[dayKey]*time.Location{{provider: "dev", day: dateOnly(gone)}: time.UTC}
	require.Greater(t, len(days), 10)

	for _, fn := range []struct {
		user uuid.UUID
		fn   deriveFunc
	}{{ref, perDayDerive}, {set, deriveDailySummaries}} {
		e.deriveWith(fn.user, fn.fn, goneDays)
	}
	require.Equal(t, e.summaries(ref), e.summaries(set))
	e.exec(`DELETE FROM ohs_data.quantity_samples WHERE tenant_id = $1 AND start_date = $2`, e.tenant, gone)
	for k, loc := range goneDays {
		days[k] = loc
	}

	// First derivation, then a second that changes nothing, then one after a
	// sample changed: same counts and same rows each time.
	for round := 0; round < 3; round++ {
		if round == 2 {
			// More steps from the watch on the 23 hour day: its total changes.
			more := sample("dev", model.QTStepCount, 5000, time.Date(2026, 3, 8, 12, 0, 0, 0, la), "America/Los_Angeles", "watch")
			for _, user := range []uuid.UUID{ref, set} {
				e.writeMode(user, &model.MapResult{QuantitySamples: []model.QuantitySample{more}})
			}
		}
		wantN, wantK := e.deriveWith(ref, perDayDerive, days)
		gotN, gotK := e.deriveWith(set, deriveDailySummaries, days)
		assert.Equal(t, [2]int{wantN, wantK}, [2]int{gotN, gotK}, "round %d", round)
		want := e.summaries(ref)
		require.NotEmpty(t, want)
		assert.Equal(t, want, e.summaries(set), "round %d", round)
	}
	assert.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM ohs_data.daily_summaries
		WHERE tenant_id = $1 AND summary_date = $2`, e.tenant, dateOnly(gone)), "the emptied day lost its derived row")
}

// The statements a derivation runs grow by one for every 31 days it touches.
func TestDeriveDailySummariesStatementCount(t *testing.T) {
	eachMode(t, testDeriveDailySummariesStatementCount)
}

func testDeriveDailySummariesStatementCount(t *testing.T, e *env) {
	days := map[dayKey]*time.Location{}
	var samples []model.QuantitySample
	for d := 0; d < 40; d++ {
		at := time.Date(2026, 1, 1+d, 12, 0, 0, 0, time.UTC)
		samples = append(samples, model.QuantitySample{Provider: "dev", QuantityType: model.QTStepCount, Value: 10, Unit: "count",
			StartDate: at, EndDate: at, ContentHash: fmt.Sprintf("s%d", d)})
		days[dayKey{provider: "dev", day: dateOnly(at)}] = time.UTC
	}
	e.writeMode(e.user, &model.MapResult{QuantitySamples: samples})

	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx) //nolint:errcheck
	counting := &countingTx{Tx: tx}
	n, k, err := deriveDailySummaries(ctx, counting, e.modeScope(e.user), days)
	require.NoError(t, err)
	assert.Equal(t, [2]int{40, 0}, [2]int{n, k})
	// One lock, one read of the order of sources, one summary lookup, two reads of
	// the samples (31 days and 9) and two of the heart records, one upsert; with
	// keys, one more lookup for derived rows still stored clear.
	want := 8
	if !e.clear {
		want = 9
	}
	assert.Equal(t, want, counting.n)
}

// countingTx counts the statements sent through a transaction.
type countingTx struct {
	pgx.Tx
	n int
}

func (c *countingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.n++
	return c.Tx.Exec(ctx, sql, args...)
}

func (c *countingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.n++
	return c.Tx.Query(ctx, sql, args...)
}

func (c *countingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.n++
	return c.Tx.QueryRow(ctx, sql, args...)
}
