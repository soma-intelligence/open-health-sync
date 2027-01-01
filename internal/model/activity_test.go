// SPDX-License-Identifier: AGPL-3.0-only

package model

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalActivity(t *testing.T) {
	for _, tc := range []struct{ provider, in, want string }{
		{"fitbit", "running", "running"},
		{"health_connect", "rowing_machine", "rowing"},
		{"health_connect", "stair_climbing_machine", "stair_climbing"},
		{"health_connect", "exercise_class", "mixed_cardio"},
		{"apple_health", "stairs", "stair_climbing"},
		{"apple_health", "mixed_metabolic_cardio_training", "mixed_cardio"},
		// HealthKit's 83 is the time between two sports. It was stored as swimming.
		{"apple_health", "swimming_open_water", "transition"},
		{"garmin", "swimming_open_water", "swimming_open_water"},
		{"dev", " Underwater_Hockey ", "underwater_hockey"},
		{"dev", "", "other"},
	} {
		assert.Equal(t, tc.want, CanonicalActivity(tc.provider, tc.in), "%s of %s", tc.in, tc.provider)
	}
}

func TestActivitiesAreTheirOwnName(t *testing.T) {
	list := Activities()
	require.True(t, slices.IsSorted(list))
	for _, a := range list {
		assert.Equal(t, a, CanonicalActivity("", a))
		assert.Contains(t, ActivityAliases(a), a)
	}
	assert.Equal(t, []string{"rowing", "rowing_machine"}, ActivityAliases("rowing"))
	assert.Equal(t, []string{"rowing", "rowing_machine"}, ActivityAliases("rowing_machine"), "an alias finds the sport")
	assert.Equal(t, []string{"underwater_hockey"}, ActivityAliases(" Underwater_Hockey "))
}

func TestAliasesNameAListedActivity(t *testing.T) {
	list := Activities()
	for alias, name := range activityAliases {
		assert.Contains(t, list, name, "alias %q", alias)
		assert.NotContains(t, list, alias, "an alias is not also a listed name")
	}
}

func TestStandHourLabel(t *testing.T) {
	assert.Equal(t, "stood", StandHourLabel(0))
	assert.Equal(t, "idle", StandHourLabel(1))
	assert.Equal(t, "", StandHourLabel(2))
}
