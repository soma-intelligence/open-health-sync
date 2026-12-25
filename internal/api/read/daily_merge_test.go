// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// The day's total energy follows the order of total energy: an order for the
// basal part alone says nothing of it.
func TestTotalEnergyOfTheDayFollowsItsOwnOrder(t *testing.T) {
	rows := []dailyRow{
		{d: DailySummary{ID: 1, TotalKcal: ptr(2300.0)}, slug: "oura"},
		{d: DailySummary{ID: 2, TotalKcal: ptr(2600.0)}, slug: "whoop"},
	}
	source := func(p fusion.Priorities) string {
		return mergeDay(rows, fusion.NewPolicy(p, nil)).Sources["total_kcal"]
	}
	assert.Equal(t, "whoop", source(nil), "the built-in order of activity")
	assert.Equal(t, "oura", source(fusion.Priorities{model.QTTotalEnergyBurned: {"oura"}}))
	assert.Equal(t, "whoop", source(fusion.Priorities{model.QTBasalEnergyBurned: {"oura"}}))
}

// A provider's own summary names the day, not the row derived from its samples, whichever was stored first.
func TestTheProvidersOwnSummaryNamesTheDay(t *testing.T) {
	rows := []dailyRow{
		{d: DailySummary{ID: 1, HRVAvgMs: ptr(44.0)}, slug: "whoop", derived: true},
		{d: DailySummary{ID: 2, RestingHR: ptr(50.0)}, slug: "whoop"},
	}
	day := mergeDay(rows, fusion.NewPolicy(nil, nil))
	assert.EqualValues(t, 2, day.ID)
	assert.Equal(t, []float64{44, 50}, []float64{*day.HRVAvgMs, *day.RestingHR})
	first := mergeDay(rows, fusion.NewPolicy(fusion.Priorities{fusion.All: {"oura", "whoop"}}, nil))
	assert.EqualValues(t, 2, first.ID)
}
