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

// A phone that writes "asleep" was stored as light sleep. Its nights are read as sleep without a stage when
// it has neither deep nor REM in the 28 days around them; a watch's nights are read as stored.
func TestOldUnstagedSleepIsNotLight(t *testing.T) {
	f := newStatsFixture(t, [2]time.Time{time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC)})
	ctx := vault.NewContext(context.Background(), f.v)
	n := func(v int) *int { return &v }
	night := func(day int, source string, light, deep int) model.SleepSession {
		at := time.Date(2026, 4, day, 22, 0, 0, 0, time.UTC)
		return model.SleepSession{Provider: "apple_health", BedtimeStart: at, BedtimeEnd: at.Add(8 * time.Hour),
			TotalSleepSeconds: n(light + deep), LightSleepSeconds: n(light), DeepSleepSeconds: n(deep), REMSleepSeconds: n(0),
			AwakeSeconds: n(600), ContentHash: fmt.Sprintf("%s-%d", source, day),
			Metadata: map[string]any{"sourceName": source, "sourceBundleId": "com.example." + source}}
	}
	for _, user := range []uuid.UUID{f.clear, f.sealed} {
		var write *vault.Vault
		if user == f.sealed {
			write = f.v
		}
		_, err := etl.WriteSynthetic(ctx, f.pool, write, f.tenant, user, "apple_health", &model.MapResult{SleepSessions: []model.SleepSession{
			night(1, "phone", 25200, 0), night(3, "phone", 24000, 0),
			night(5, "watch", 21600, 0), night(7, "watch", 18000, 3600),
		}})
		require.NoError(t, err)
		pg, err := Sleep(ctx, f.pool, f.tenant, user, Query{})
		require.NoError(t, err)
		require.Len(t, pg.Records, 4)
		assert.Equal(t, 0, *pg.Records[0].LightSleepSeconds)
		assert.Equal(t, 25200, *pg.Records[0].TotalSleepSeconds, "the total stays")
		assert.Equal(t, 21600, *pg.Records[2].LightSleepSeconds, "the watch has deep sleep two nights later")
	}
}

// The phases of a night read as sleep without a stage are served as "asleep"; those of a watch stay light.
func TestOldUnstagedPhasesAreAsleep(t *testing.T) {
	f := newStatsFixture(t, [2]time.Time{time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC)})
	ctx := vault.NewContext(context.Background(), f.v)
	night := func(day int, source string, phase string) ([]model.SleepSession, []model.SleepPhase) {
		at := time.Date(2026, 4, day, 22, 0, 0, 0, time.UTC)
		hash := fmt.Sprintf("%s-%d", source, day)
		secs := 7 * 3600
		zero, stage := 0, &secs
		figures := func(want string) *int {
			if phase == want {
				return stage
			}
			return &zero
		}
		s := model.SleepSession{Provider: "apple_health", BedtimeStart: at, BedtimeEnd: at.Add(8 * time.Hour), ContentHash: hash,
			TotalSleepSeconds: stage, LightSleepSeconds: figures("light"), DeepSleepSeconds: figures("deep"), REMSleepSeconds: &zero,
			AwakeSeconds: &zero,
			Metadata:     map[string]any{"sourceName": source, "sourceBundleId": "com.example." + source}}
		p := model.SleepPhase{Phase: phase, StartDate: at, EndDate: at.Add(7 * time.Hour), DurationS: 7 * 3600, ParentContentHash: hash}
		p.ContentHash = model.SleepPhaseContentHash(p)
		return []model.SleepSession{s}, []model.SleepPhase{p}
	}
	for _, user := range []uuid.UUID{f.clear, f.sealed} {
		var write *vault.Vault
		if user == f.sealed {
			write = f.v
		}
		mr := &model.MapResult{}
		for _, n := range []struct {
			day           int
			source, phase string
		}{{1, "phone", "light"}, {5, "watch", "light"}, {7, "watch", "deep"}} {
			ss, ps := night(n.day, n.source, n.phase)
			mr.SleepSessions = append(mr.SleepSessions, ss...)
			mr.SleepPhases = append(mr.SleepPhases, ps...)
		}
		_, err := etl.WriteSynthetic(ctx, f.pool, write, f.tenant, user, "apple_health", mr)
		require.NoError(t, err)
		pg, err := Sleep(ctx, f.pool, f.tenant, user, Query{})
		require.NoError(t, err)
		require.Len(t, pg.Records, 3)
		phase := func(session int64) string {
			ph, err := SleepPhases(ctx, f.pool, f.tenant, user, session, Query{})
			require.NoError(t, err)
			require.Len(t, ph.Records, 1)
			return ph.Records[0].Phase
		}
		assert.Equal(t, "asleep", phase(pg.Records[0].ID))
		assert.Equal(t, "light", phase(pg.Records[1].ID))
		assert.Equal(t, "deep", phase(pg.Records[2].ID))
	}
}
