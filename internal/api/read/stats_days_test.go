// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

func TestWithingsDayEndChecksOriginalDateAndSpan(t *testing.T) {
	loc := zone(t, "America/Santiago")
	zones := map[string]*time.Location{loc.String(): loc}
	device := "tracker_a"
	const id = "2026-09-06_moderate_activity_time_tracker_a"
	start := time.Date(2026, 9, 6, 3, 0, 0, 0, time.UTC)
	end := time.Date(2026, 9, 7, 1, 59, 59, 0, time.UTC)
	for _, c := range []struct {
		id         string
		start, end time.Time
		want       bool
	}{
		{id, start, end, true},
		{id, start.Add(time.Hour), end.Add(time.Hour), true},
		{id + "_other", start, end, false},
		{"2026-09-05_moderate_activity_time_tracker_a", start, end, false},
		{"2026-09-06_light_activity_time_tracker_a", start, end, false},
		{id, start.Add(time.Hour), end, false},
		{id, start, end.Add(time.Second), false},
		{"", start, end, false},
	} {
		s := Sample{Provenance: Provenance{Provider: "withings", Device: &device}, Type: model.QTModerateActivityTime,
			StartDate: c.start, EndDate: &c.end, ExternalID: &c.id, Metadata: []byte(`{"timezone":"America/Santiago"}`)}
		_, _, ok := withingsSpan(&s, zones)
		assert.Equal(t, c.want, ok, "%s %s %s", c.id, c.start, c.end)
	}
}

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
