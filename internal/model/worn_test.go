// SPDX-License-Identifier: AGPL-3.0-only

package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWorn(t *testing.T) {
	for _, tc := range []struct {
		slug, device string
		names        []string
		want         bool
	}{
		{"apple_health", "", []string{"Watch7,1", "", "Apple Watch"}, true},
		{"apple_health", "", []string{"iPhone16,1", "", "iPhone"}, false},
		{"oura", "", nil, true},
		{"garmin", "", []string{"edge_530"}, true},
		{"fitbit", "", []string{"", "", "Fitbit"}, false},
		{"samsung_health", "ring", nil, true},
		{"samsung_health", "fitness_band", nil, true},
		{"withings", "scale", nil, false},
		{"garmin", "phone", []string{"Watch companion"}, false},
		{"oura", "unknown", nil, true},
		{"samsung_health", "WATCH", nil, true},
		{"oura", "phone", nil, false},
		{"samsung_health", "applewatch", nil, false}, // not a type we know: the names decide
		{"samsung_health", "applewatch", []string{"Galaxy Watch"}, true},
		{"oura", "HBF-702T", nil, true},
	} {
		assert.Equal(t, tc.want, Worn(tc.slug, tc.device, tc.names...), "%+v", tc)
	}
}

func TestStoredWorn(t *testing.T) {
	for _, tc := range []struct {
		provider, slug string
		worn, want     bool
	}{
		{"oura", "oura", false, true},
		{"apple_health", "apple_health", false, false},
		{"apple_health", "apple_health", true, true},
		{"health_connect", "garmin", false, false}, // recorded by the phone
		{"health_connect", "samsung_health", true, true},
	} {
		assert.Equal(t, tc.want, StoredWorn(tc.provider, tc.slug, tc.worn), "%+v", tc)
	}
}
