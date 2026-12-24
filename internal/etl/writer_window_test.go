// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// recordingTx records the statements the writer runs and answers every one
// with an empty result, except a Query, which answers one single-column row
// per value of found.
type recordingTx struct {
	sql    []string
	args   [][]any
	copied [][]any
	found  []any
}

func (r *recordingTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	r.sql, r.args = append(r.sql, sql), append(r.args, args)
	return pgconn.NewCommandTag("INSERT 0 0"), nil
}

func (r *recordingTx) QueryRow(context.Context, string, ...any) pgx.Row { panic("not used") }

func (r *recordingTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	r.sql, r.args = append(r.sql, sql), append(r.args, args)
	return &valueRows{vals: r.found}, nil
}

// valueRows is a query answer of one single-column row per value. It
// implements what pgx.CollectRows calls; any other method panics.
type valueRows struct {
	pgx.Rows
	vals []any
	i    int
}

func (v *valueRows) Close()     {}
func (v *valueRows) Err() error { return nil }
func (v *valueRows) Next() bool { v.i++; return v.i <= len(v.vals) }
func (v *valueRows) Scan(dest ...any) error {
	switch d := dest[0].(type) {
	case *time.Time:
		*d = v.vals[v.i-1].(time.Time)
	default:
		*d.(*any) = v.vals[v.i-1]
	}
	return nil
}

func (r *recordingTx) CopyFrom(_ context.Context, _ pgx.Identifier, _ []string, src pgx.CopyFromSource) (int64, error) {
	var n int64
	for src.Next() {
		row, err := src.Values()
		if err != nil {
			return n, err
		}
		r.copied = append(r.copied, row)
		n++
	}
	return n, src.Err()
}

// find returns the arguments of the first recorded statement containing part.
func (r *recordingTx) find(t *testing.T, part string) (string, []any) {
	t.Helper()
	for i, s := range r.sql {
		if strings.Contains(s, part) {
			return s, r.args[i]
		}
	}
	t.Fatalf("no statement contains %q", part)
	return "", nil
}

// A sparse part (years of one type, a day of another) reads the stored rows of
// each type over that type's own window, not every type over the whole span.
func TestInsertMissingReadsStoredRowsPerType(t *testing.T) {
	sc := scope{tenant: uuid.New(), user: uuid.New(), provider: "dev"}
	y2021 := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	y2026 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	steps := time.Date(2026, 3, 3, 9, 0, 0, 0, time.UTC)
	sample := func(qt, hash string, at time.Time) model.QuantitySample {
		return model.QuantitySample{QuantityType: qt, StartDate: at, ContentHash: hash, Value: 1}
	}
	tx := &recordingTx{}
	_, _, err := NewWriter(WriterConfig{}).writeQuantitySamples(context.Background(), tx, sc, []model.QuantitySample{
		sample("body_mass", "w1", y2021),
		sample("body_mass", "w2", y2026),
		sample("step_count", "s1", steps),
		sample("step_count", "s2", steps.Add(time.Hour)),
		sample("step_count", "s2", steps.Add(time.Hour)), // in-batch duplicate
	})
	require.NoError(t, err)
	assert.Len(t, tx.copied, 4, "the in-batch duplicate is not staged")

	sql, args := tx.find(t, "WITH stored AS MATERIALIZED")
	assert.Contains(t, sql, `t."quantity_type" = k.kind`)
	assert.Contains(t, sql, `t."start_date" BETWEEN k.lo AND k.hi`)
	assert.Contains(t, sql, "OFFSET 0", "one index range per type")
	require.Len(t, args, 7)
	assert.Equal(t, []string{"body_mass", "step_count"}, args[2])
	assert.Equal(t, []time.Time{y2021, steps}, args[3])
	assert.Equal(t, []time.Time{y2026, steps.Add(time.Hour)}, args[4])
	assert.Equal(t, y2021, args[5], "the batch window still bounds the statement")
	assert.Equal(t, steps.Add(time.Hour), args[6])
}

// A Replaceable sample finds its stored copy through the type index, and is
// held back when the stored copy is newer.
func TestUpdateStoredJoinsOnTypeAndGuardsOnCapture(t *testing.T) {
	sc := scope{tenant: uuid.New(), user: uuid.New(), provider: "dev", captured: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)}
	at := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
	tx := &recordingTx{found: []any{at}}
	_, _, err := NewWriter(WriterConfig{}).writeQuantitySamples(context.Background(), tx, sc, []model.QuantitySample{
		{QuantityType: "step_count", StartDate: at, ContentHash: "d", Value: 1, Replaceable: true},
	})
	require.NoError(t, err)
	find, _ := tx.find(t, "SELECT DISTINCT")
	assert.Contains(t, find, `t."quantity_type" = s."quantity_type"`)
	assert.Contains(t, find, "s.captured_at >= t.captured_at")
	sql, args := tx.find(t, "UPDATE ohs_data.quantity_samples")
	assert.Contains(t, sql, `t."quantity_type" = s."quantity_type"`)
	assert.Contains(t, sql, "s.captured_at >= t.captured_at")
	assert.Contains(t, sql, "captured_at = s.captured_at")
	assert.Contains(t, sql, `t."start_date" BETWEEN $3 AND $4`, "bounded by the run of stored times, not the window")
	assert.Equal(t, at, args[2])
	assert.Equal(t, at, args[3])
	require.Len(t, tx.copied, 1)
	assert.Equal(t, sc.captured, tx.copied[0][len(quantitySampleColumns)-1], "the staged row carries the capture time")
}

// A batch that changes nothing stored runs no UPDATE: on a compressed chunk
// even an UPDATE that changes no row decompresses every batch its bounds meet.
func TestUpdateStoredRunsNoUpdateWhenNothingChanges(t *testing.T) {
	sc := scope{tenant: uuid.New(), user: uuid.New(), provider: "dev"}
	tx := &recordingTx{}
	_, _, err := NewWriter(WriterConfig{}).writeQuantitySamples(context.Background(), tx, sc, []model.QuantitySample{
		{QuantityType: "step_count", StartDate: time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC), ContentHash: "d", Value: 1, Replaceable: true},
	})
	require.NoError(t, err)
	for _, sql := range tx.sql {
		assert.NotContains(t, sql, "UPDATE ohs_data.quantity_samples")
	}
}

// A re-pull of a day of per-minute steps updates the stored rows in a few
// runs, not one statement per minute.
func TestUpdateStoredUpdatesRunsOfTimes(t *testing.T) {
	sc := scope{tenant: uuid.New(), user: uuid.New(), provider: "dev"}
	day := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
	var in []model.QuantitySample
	var found []any
	for i := range 1440 {
		at := day.Add(time.Duration(i) * time.Minute)
		in = append(in, model.QuantitySample{QuantityType: "step_count", StartDate: at, ContentHash: fmt.Sprint(i), Value: 1, Replaceable: true})
		found = append(found, at)
	}
	tx := &recordingTx{found: found}
	_, _, err := NewWriter(WriterConfig{}).writeQuantitySamples(context.Background(), tx, sc, in)
	require.NoError(t, err)
	var bounds [][2]any
	for i, sql := range tx.sql {
		if strings.Contains(sql, "UPDATE ohs_data.quantity_samples") {
			bounds = append(bounds, [2]any{tx.args[i][2], tx.args[i][3]})
		}
	}
	require.Len(t, bounds, 8, "runs of at most 3 h")
	assert.Equal(t, [2]any{day, day.Add(3 * time.Hour)}, bounds[0])
	assert.Equal(t, day.Add(1439*time.Minute), bounds[7][1])
}

func TestRunsSplitOnGapAndSpan(t *testing.T) {
	at := func(m int) time.Time {
		return time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC).Add(time.Duration(m) * time.Minute)
	}
	var dense []time.Time
	for m := 300; m <= 500; m++ {
		dense = append(dense, at(m))
	}
	got := runs(append([]time.Time{at(0), at(15), at(31), at(100)}, dense...))
	assert.Equal(t, []window{
		{at(0), at(15)},  // 15 min apart: one run
		{at(31), at(31)}, // 16 min after the last: a new run
		{at(100), at(100)},
		{at(300), at(480)}, // 3 h from its first time
		{at(481), at(500)},
	}, got)
	assert.Empty(t, runs(nil))
}

// The rows a sealed upsert left as they were get their capture time moved one
// run of stored times at a time, each statement bounded by its run.
func TestAdvanceCapturedByRun(t *testing.T) {
	sc := scope{tenant: uuid.New(), user: uuid.New(), captured: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)}
	day := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
	var adv advanceSet
	adv.add(3, day.Add(10*time.Hour), "step_count") // out of order
	adv.add(1, day, "step_count")
	adv.add(2, day.Add(time.Minute), "heart_rate")
	tx := &recordingTx{}
	require.NoError(t, advanceCaptured(context.Background(), tx, sc, tQuantity, "start_date", "timestamptz", "quantity_type", adv))
	require.Len(t, tx.sql, 2)
	assert.Contains(t, tx.sql[0], `t."start_date" BETWEEN $4 AND $5`)
	assert.Contains(t, tx.sql[0], `t."quantity_type" = a.kind`)
	assert.Equal(t, []any{day, day.Add(time.Minute), []int64{1, 2}, []time.Time{day, day.Add(time.Minute)}, []string{"step_count", "heart_rate"}}, tx.args[0][3:])
	assert.Equal(t, []any{day.Add(10 * time.Hour), day.Add(10 * time.Hour), []int64{3}, []time.Time{day.Add(10 * time.Hour)}, []string{"step_count"}}, tx.args[1][3:])
}

func TestLatestWinsGuardsOnCapture(t *testing.T) {
	clause := latestWins("daily_summaries", "tenant_id, user_id, content_hash, summary_date", []string{"step_count"}, nil)
	assert.Contains(t, clause, "captured_at = EXCLUDED.captured_at")
	assert.Contains(t, clause,
		"AND (daily_summaries.captured_at IS NULL OR EXCLUDED.captured_at IS NULL OR EXCLUDED.captured_at >= daily_summaries.captured_at)")
}

// A batch without a Replaceable row is passed through, not copied.
func TestReplaceableSplitDoesNotCopyAnInsertOnlyBatch(t *testing.T) {
	in := []model.QuantitySample{{ContentHash: "a"}, {ContentHash: "b"}}
	insertOnly, upsert, superseded := replaceableSplit(in,
		func(s model.QuantitySample) bool { return s.Replaceable },
		func(s model.QuantitySample) copyDedupeKey { return copyDedupeKey{hash: s.ContentHash} })
	assert.Same(t, &in[0], &insertOnly[0])
	assert.Empty(t, upsert)
	assert.Zero(t, superseded)
}

func TestLazyRowsSkipsAndBuildsOnDemand(t *testing.T) {
	built := 0
	src := lazyRows([]int{1, 2, 3, 4}, func(v int) ([]any, error) { built++; return []any{v}, nil },
		func(v int) bool { return v%2 == 0 })
	require.True(t, src.Next())
	assert.Equal(t, 1, built, "rows are built one at a time")
	v, err := src.Values()
	require.NoError(t, err)
	assert.Equal(t, []any{1}, v)
	require.True(t, src.Next())
	v, _ = src.Values()
	assert.Equal(t, []any{3}, v)
	assert.False(t, src.Next())
	assert.NoError(t, src.Err())
}
