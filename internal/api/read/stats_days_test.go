// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Every quantity type in a unit that can be a part of a total is decided on purpose, by its line in the table.
func TestAddsUp(t *testing.T) {
	for qt, unit := range model.StorageUnits() {
		if slices.Contains([]string{"count", "kcal", "m", "min", "g", "mg", "mcg", "mL"}, unit) {
			assert.Contains(t, addsUp, qt, "a type in %s: say whether it adds up", unit)
		}
	}
	for qt := range addsUp {
		_, known := model.StorageUnit(qt)
		assert.True(t, known, "%s is no quantity type", qt)
	}
	for _, m := range fusion.KnownMetrics() {
		if fusion.Group(m) == fusion.GroupActivity {
			assert.True(t, AddsUp(m), m)
		}
	}
	for _, n := range model.Nutrients {
		assert.True(t, AddsUp(n.Name), n.Name)
	}
	for _, qt := range []string{"water", "insulin_delivery", "time_in_daylight", model.QTSedentaryTime} {
		assert.True(t, AddsUp(qt), qt)
	}
	for _, qt := range []string{model.QTHeartRate, "body_mass", "underwater_depth", "walking_step_length", "basal_metabolic_rate", "no_such_type"} {
		assert.False(t, AddsUp(qt), qt)
	}
}

// The five types whose merged days are figures of the daily summary, and no other.
func TestDailyFigure(t *testing.T) {
	var got []string
	for qt := range addsUp {
		if i := dailyFigure(qt); i >= 0 {
			assert.Equal(t, qt, dailyFields[i].metric)
			got = append(got, qt)
		}
	}
	assert.ElementsMatch(t, []string{model.QTStepCount, model.QTActiveEnergyBurned, model.QTTotalEnergyBurned,
		model.QTDistanceWalkingRunning, model.QTFlightsClimbed}, got)
	assert.Equal(t, -1, dailyFigure(model.QTRestingHeartRate), "a mean is no total")
}
