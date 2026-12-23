// SPDX-License-Identifier: AGPL-3.0-only

package healthconnect_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	conn "github.com/soma-intelligence/open-health-sync/connectors/healthconnect"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/synth"
	"github.com/soma-intelligence/open-health-sync/internal/synth/healthconnect"
	"github.com/soma-intelligence/open-health-sync/internal/synth/synthtest"
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

func TestSuite(t *testing.T) {
	synthtest.Suite(t, func() connector.Connector { return conn.New() }, healthconnect.Lines)
}

// TestBiomarkerRecordsAreWritten: the 19 record types added after the first 22
// are each written for some persona, and the cycle records only for the one
// that tracks a cycle.
func TestBiomarkerRecordsAreWritten(t *testing.T) {
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	types := func(p synth.Persona) map[string]bool {
		out := map[string]bool{}
		for _, l := range healthconnect.Lines(synth.Build(synth.Options{Seed: 1, Days: 30, Persona: p, Now: now})) {
			out[l.DataType] = true
		}
		return out
	}
	cycle := []string{"MenstruationPeriod", "SexualActivity", "OvulationTest", "CervicalMucus", "BasalBodyTemperature"}
	everywhere := []string{"Vo2Max", "LeanBodyMass", "BoneMass", "BodyWaterMass", "FloorsClimbed", "ElevationGained",
		"StepsCadence", "CyclingPedalingCadence", "Power", "Speed", "SkinTemperature", "ActivityIntensity", "MindfulnessSession"}
	seen := map[string]bool{}
	for _, p := range synth.Personas {
		got := types(p)
		for k := range got {
			seen[k] = true
		}
		for _, k := range cycle {
			if p == synth.PersonaCycle {
				require.True(t, got[k], "%s for %s", k, p)
			} else {
				require.False(t, got[k], "%s for %s", k, p)
			}
		}
	}
	for _, k := range append(everywhere, "WheelchairPushes") {
		require.True(t, seen[k], k)
	}
	for _, k := range everywhere {
		require.True(t, types(synth.PersonaActive)[k], "%s for the default persona", k)
	}
}

// TestScaleMassesAddUpAsWithings: the generator's scale is a Withings one, whose
// app writes the muscle mass as LeanBodyMass. With the bone it gives the weight
// without its fat, and the connector stores it as muscle_mass.
func TestScaleMassesAddUpAsWithings(t *testing.T) {
	weighs := map[string]map[string]float64{}
	for _, l := range healthconnect.Lines(synth.Build(synth.Options{Seed: 1, Days: 30, Persona: synth.PersonaActive,
		Now: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)})) {
		switch l.DataType {
		case "Weight", "BodyFat", "LeanBodyMass", "BoneMass":
		default:
			continue
		}
		var r struct {
			Time   string  `json:"time"`
			Weight float64 `json:"weightKilograms"`
			Fat    float64 `json:"percentage"`
			Mass   float64 `json:"massKilograms"`
		}
		require.NoError(t, json.Unmarshal(l.JSON, &r))
		if weighs[r.Time] == nil {
			weighs[r.Time] = map[string]float64{}
		}
		weighs[r.Time][l.DataType] = r.Weight + r.Fat + r.Mass
	}
	require.NotEmpty(t, weighs)
	for at, w := range weighs {
		require.Len(t, w, 4, at)
		require.InDelta(t, w["Weight"]*(1-w["BodyFat"]/100), w["LeanBodyMass"]+w["BoneMass"], 0.1, at)
	}
}
