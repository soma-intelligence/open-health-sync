// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// A Replaceable copy with the same figures and other metadata writes nothing,
// sealed or clear: metadata follows the figures it describes. A row stored
// with a key the mapper no longer writes keeps it until the row is deleted
// (the Garmin stress figures stored before this release).
func TestWriter_ReplaceableCopyWithOtherMetadata(t *testing.T) {
	eachMode(t, testWriterReplaceableCopyWithOtherMetadata)
}

func testWriterReplaceableCopyWithOtherMetadata(t *testing.T, e *env) {
	day := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	steps := 8000
	batch := func(md map[string]any) *model.MapResult {
		return &model.MapResult{
			QuantitySamples: []model.QuantitySample{{Provider: "dev", ExternalID: "d-1", QuantityType: "step_count", Value: 8000, Unit: "count",
				StartDate: day, EndDate: day.Add(24*time.Hour - time.Second), ContentHash: "q", Replaceable: true, Metadata: md}},
			DailySummaries: []model.DailySummary{{Provider: "dev", SummaryDate: day, StepCount: &steps,
				ContentHash: "d", Replaceable: true, Metadata: md}},
		}
	}
	stress := func(table string) any {
		return e.scalar(`SELECT metadata->>'average_stress_level' FROM ohs_data.`+table+` WHERE tenant_id = $1 AND user_id = $2`, e.tenant, e.user)
	}

	e.writeAt(t1, batch(map[string]any{"average_stress_level": 30.0, "date": "2026-08-18"}))
	assert.Equal(t, "30", stress("quantity_samples"))
	assert.Equal(t, "30", stress("daily_summaries"))

	c := e.writeAt(t1.Add(time.Hour), batch(map[string]any{"date": "2026-08-18"}))
	assert.Equal(t, TableCount{Skipped: 1}, c[tQuantity])
	assert.Equal(t, TableCount{Skipped: 1}, c[tDaily])
	assert.Equal(t, "30", stress("quantity_samples"), "the old metadata stays")
	assert.Equal(t, "30", stress("daily_summaries"))

	// New figures replace the row, and the metadata with them.
	steps = 8100
	c = e.writeAt(t1.Add(2*time.Hour), batch(map[string]any{"date": "2026-08-18"}))
	assert.Equal(t, 1, c[tDaily].Written)
	assert.Nil(t, stress("daily_summaries"))
}
