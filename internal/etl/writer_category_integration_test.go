// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// interval is one Replaceable category interval of the tests below; a zero end
// is an entry that is still running.
func interval(start, end time.Time, label string) model.CategorySample {
	s := model.CategorySample{Provider: "dev", CategoryType: "c", ValueInt: len(label), ValueLabel: label, StartDate: start, EndDate: end,
		SourceName: "app " + label, ContentHash: "i", Metadata: map[string]any{"label": label}, Replaceable: true}
	if end.IsZero() {
		s.Metadata["ongoing"] = true
	}
	return s
}

func categories(s ...model.CategorySample) *model.MapResult {
	return &model.MapResult{CategorySamples: s}
}

// A later copy of a Replaceable category sample replaces the stored one whole,
// and a copy without an end never replaces one that has it, whatever the order
// they arrive in or were captured in.
func TestWriter_ReplaceableCategory(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		start := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
		end := start.AddDate(0, 0, 5)
		at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		var open time.Time
		check := func(end time.Time, label string, captured time.Time) {
			t.Helper()
			require.Equal(t, 1, e.count(tCategory))
			got, _ := e.scalar(`SELECT end_date FROM ohs_data.category_samples`).(time.Time)
			assert.True(t, got.Equal(end), "end_date = %s, want %s", got, end)
			assert.EqualValues(t, len(label), e.scalar(`SELECT value_int FROM ohs_data.category_samples`))
			assert.Equal(t, label, e.scalar(`SELECT value_label FROM ohs_data.category_samples`))
			assert.Equal(t, "app "+label, e.scalar(`SELECT source_name FROM ohs_data.category_samples`))
			assert.Equal(t, label, e.scalar(`SELECT metadata->>'label' FROM ohs_data.category_samples`))
			var ongoing any
			if end.IsZero() {
				ongoing = "true"
			}
			assert.Equal(t, ongoing, e.scalar(`SELECT metadata->>'ongoing' FROM ohs_data.category_samples`), "the metadata is replaced whole")
			gotAt, _ := e.scalar(`SELECT captured_at FROM ohs_data.category_samples`).(time.Time)
			assert.True(t, gotAt.Equal(captured), "captured_at = %s, want %s", gotAt, captured)
		}
		written, skipped := TableCount{Written: 1}, TableCount{Skipped: 1}

		assert.Equal(t, written, e.writeAt(at, categories(interval(start, open, "open")))[tCategory])
		check(open, "open", at)

		// It ends.
		assert.Equal(t, written, e.writeAt(at.Add(time.Hour), categories(interval(start, end, "closed")))[tCategory])
		check(end, "closed", at.Add(time.Hour))

		// An old copy without an end, received after it, changes nothing, not
		// even the capture time: a copy captured in between still counts.
		before := e.rowVersions(tCategory)
		assert.Equal(t, skipped, e.writeAt(at.Add(3*time.Hour), categories(interval(start, open, "reopened")))[tCategory])
		assert.Equal(t, before, e.rowVersions(tCategory), "the row is not written again")
		check(end, "closed", at.Add(time.Hour))

		// Its end moves.
		end = end.AddDate(0, 0, 2)
		assert.Equal(t, written, e.writeAt(at.Add(2*time.Hour), categories(interval(start, end, "longer")))[tCategory])
		check(end, "longer", at.Add(2*time.Hour))

		// Copies of one entry in one object: the last one with an end wins.
		c := e.writeAt(at.Add(4*time.Hour), categories(interval(start, open, "a"), interval(start, end, "first"),
			interval(start, end.AddDate(0, 0, 1), "second"), interval(start, open, "b")))
		assert.Equal(t, TableCount{Written: 1, Skipped: 3}, c[tCategory])
		check(end.AddDate(0, 0, 1), "second", at.Add(4*time.Hour))
	})
}

// A copy with an end replaces a stored one without, whatever the capture times:
// a closed copy captured before the open one that is stored is not stale, or
// the entry would stay open for good. Between two copies that both have an end
// the later capture still wins, and a copy without an end still replaces nothing.
func TestWriter_ReplaceableCategoryClosedCopyCapturedEarlier(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		start := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
		end := start.AddDate(0, 0, 5)
		at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		var open time.Time
		label := func() any { return e.scalar(`SELECT value_label FROM ohs_data.category_samples`) }
		endOf := func() time.Time {
			got, _ := e.scalar(`SELECT end_date FROM ohs_data.category_samples`).(time.Time)
			return got
		}

		assert.Equal(t, TableCount{Written: 1}, e.writeAt(at.Add(time.Hour), categories(interval(start, open, "open")))[tCategory])

		// Captured an hour before the stored open copy.
		assert.Equal(t, TableCount{Written: 1}, e.writeAt(at, categories(interval(start, end, "closed")))[tCategory])
		require.Equal(t, 1, e.count(tCategory))
		assert.Equal(t, "closed", label())
		assert.True(t, endOf().Equal(end), "end_date = %s, want %s", endOf(), end)

		// Two copies with an end: the later capture wins, so this older one does not.
		assert.Equal(t, TableCount{Skipped: 1}, e.writeAt(at.Add(-time.Hour), categories(interval(start, end.AddDate(0, 0, 1), "older")))[tCategory])
		assert.Equal(t, "closed", label())
	})
}

// A category sample that is not Replaceable keeps its first copy, beside
// Replaceable ones and above the COPY threshold too.
func TestWriter_CategoryFirstWriteWins(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		start := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
		at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		batch := func(label string) *model.MapResult {
			acc := categories(interval(start, start.Add(time.Hour), label))
			for i := range smallCopy.CopyThreshold + 1 {
				s := interval(start.Add(time.Duration(i)*time.Hour), start.Add(time.Duration(i+1)*time.Hour), label)
				s.ContentHash, s.Replaceable = "fixed", false
				acc.CategorySamples = append(acc.CategorySamples, s)
			}
			return acc
		}
		n := smallCopy.CopyThreshold + 1
		assert.Equal(t, TableCount{Written: n + 1}, e.writeAt(at, batch("one"))[tCategory])
		assert.Equal(t, TableCount{Written: 1, Skipped: n}, e.writeAt(at.Add(time.Hour), batch("two"))[tCategory])
		assert.EqualValues(t, n, e.scalar(`SELECT count(*) FROM ohs_data.category_samples WHERE value_label = 'one'`))
		assert.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM ohs_data.category_samples WHERE value_label = 'two'`))
	})
}

// An entry stored in clear before the vault is converted and closed in place.
func TestWriter_ReplaceableCategoryClosesAClearRow(t *testing.T) {
	e := newEnv(t)
	start := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
	e.writeClear(categories(interval(start, time.Time{}, "open")))
	c := e.writeAt(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), categories(interval(start, start.AddDate(0, 0, 5), "closed")))
	assert.Equal(t, TableCount{Written: 1}, c[tCategory])
	require.Equal(t, 1, e.count(tCategory))
	assert.Equal(t, "closed", e.scalar(`SELECT value_label FROM ohs_data.category_samples`))
	assert.Zero(t, e.stored(`SELECT count(*) FROM ohs_data.category_samples
		WHERE sealed IS NULL OR content_mac IS NULL OR value_label IS NOT NULL OR metadata IS NOT NULL`), "sealed, with no value left in clear")
}
