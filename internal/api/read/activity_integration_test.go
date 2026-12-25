// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// One sport has one name: a workout stored under an old name is served under the listed one, and a
// filter on any of the names finds it.
func TestWorkoutsOfOneSportWhateverItsName(t *testing.T) {
	f := newStatsFixture(t, [2]time.Time{time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC)})
	ctx := vault.NewContext(context.Background(), f.v)
	at := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	for _, user := range []uuid.UUID{f.clear, f.sealed} {
		var write *vault.Vault
		if user == f.sealed {
			write = f.v
		}
		for i, w := range []struct{ provider, kind string }{
			{"health_connect", "rowing_machine"}, {"garmin", "rowing"},
			{"garmin", "swimming_open_water"}, {"apple_health", "swimming_open_water"},
			{"dev", "Underwater_Hockey"},
		} {
			start := at.Add(time.Duration(i) * 24 * time.Hour)
			_, err := etl.WriteSynthetic(ctx, f.pool, write, f.tenant, user, w.provider, &model.MapResult{Workouts: []model.Workout{{
				Provider: w.provider, ActivityType: w.kind, StartDate: start, EndDate: start.Add(time.Hour),
				ContentHash: fmt.Sprintf("w%d", i),
			}}})
			require.NoError(t, err)
		}
		types := func(filter string) []string {
			pg, err := Workouts(ctx, f.pool, f.tenant, user, Query{Type: filter})
			require.NoError(t, err)
			var out []string
			for _, w := range pg.Records {
				out = append(out, w.Provider+":"+w.ActivityType)
			}
			return out
		}
		want := []string{"health_connect:rowing", "garmin:rowing"}
		assert.Equal(t, want, types("rowing"))
		assert.Equal(t, want, types("rowing_machine"))
		assert.Equal(t, []string{"garmin:swimming_open_water"}, types("swimming_open_water"))
		assert.Equal(t, []string{"apple_health:transition"}, types("transition"))
		assert.Equal(t, []string{"dev:underwater_hockey"}, types("Underwater_Hockey"), "a name stored in mixed case")
		assert.Len(t, types(""), 5)
	}
}

// A stand hour stored with the label of the old table (0 idle, 1 stood) is served with the right one.
func TestStandHourIsServedWithItsRightLabel(t *testing.T) {
	f := newStatsFixture(t, [2]time.Time{time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC)})
	ctx := vault.NewContext(context.Background(), f.v)
	at := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	for _, user := range []uuid.UUID{f.clear, f.sealed} {
		var write *vault.Vault
		if user == f.sealed {
			write = f.v
		}
		var samples []model.CategorySample
		for i, old := range []struct {
			value int
			label string
		}{{0, "idle"}, {1, "stood"}} {
			start := at.Add(time.Duration(i) * time.Hour)
			samples = append(samples, model.CategorySample{
				Provider: "apple_health", CategoryType: "apple_stand_hour", ValueInt: old.value, ValueLabel: old.label,
				StartDate: start, EndDate: start.Add(time.Hour), ContentHash: fmt.Sprintf("s%d", i),
			})
		}
		_, err := etl.WriteSynthetic(ctx, f.pool, write, f.tenant, user, "apple_health", &model.MapResult{CategorySamples: samples})
		require.NoError(t, err)
		pg, err := CategorySamples(ctx, f.pool, f.tenant, user, Query{Type: "apple_stand_hour"})
		require.NoError(t, err)
		var got []string
		for _, s := range pg.Records {
			require.NotNil(t, s.ValueLabel)
			got = append(got, *s.ValueLabel)
		}
		assert.Equal(t, []string{"stood", "idle"}, got)
	}
}
