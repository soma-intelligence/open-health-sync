// SPDX-License-Identifier: AGPL-3.0-only

package healthconnect_test

import (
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

// TestBiomarkerRecordsAreWritten: the 19 record types of the biomarkers work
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
