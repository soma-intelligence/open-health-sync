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
