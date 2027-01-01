// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/healthconnect"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// hcNight is a Health Connect night from start to end whose stages, of an hour each, follow each other from
// its start. Without stages the record has none.
func hcNight(id string, start, end time.Time, stages ...string) string {
	rec := map[string]any{"recordType": "SleepSession", "metadata": map[string]any{"id": id, "dataOrigin": "com.example.sleep"},
		"startTime": start.Format(time.RFC3339), "endTime": end.Format(time.RFC3339)}
	var list []map[string]any
	for i, st := range stages {
		list = append(list, map[string]any{"stage": st, "startTime": start.Add(time.Duration(i) * time.Hour).Format(time.RFC3339),
			"endTime": start.Add(time.Duration(i+1) * time.Hour).Format(time.RFC3339)})
	}
	if list != nil {
		rec["stages"] = list
	}
	return line(rec)
}

const asleepPhases = `SELECT count(*) FROM ohs_data.sleep_phases WHERE tenant_id = $1 AND user_id = $2 AND phase = 'asleep'`

var fourStages = []string{"light", "deep", "rem", "awake"}

// A night sent again without stages and with other times: the stored stages stay while the new times hold
// them all, within the tolerance. Else the night is the one asleep phase of its new copy.
func TestNightCorrectedWithoutStages(t *testing.T) {
	at := time.Date(2026, 9, 2, 22, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		stages []string
		start  time.Time
		length time.Duration
		kept   bool
	}{
		"the end moves before the last stage":      {fourStages, at, 3 * time.Hour, false},
		"the end moves within the tolerance":       {fourStages, at, 4*time.Hour - 4*time.Minute, true},
		"the start moves after the first stage":    {fourStages, at.Add(30 * time.Minute), 7 * time.Hour, false},
		"asleep alone is no stage, shorter":        {[]string{"sleeping", "sleeping"}, at, time.Hour, false},
		"asleep alone is no stage, the same night": {[]string{"sleeping", "sleeping"}, at, 8 * time.Hour, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.register(healthconnect.Slug, healthConnectMap)
			e.process(e.uploadedAt(at.Add(24*time.Hour), healthconnect.Slug, hcNight("n-1", at, at.Add(8*time.Hour), tc.stages...)))
			again := e.uploadedAt(at.Add(25*time.Hour), healthconnect.Slug, hcNight("n-1", tc.start, tc.start.Add(tc.length)))
			for range 2 {
				e.process(again)
				got := e.nights()
				require.Len(t, got, 1)
				assert.True(t, got[0].start.Equal(tc.start))
				assert.True(t, got[0].end.Equal(tc.start.Add(tc.length)))
				if tc.kept {
					assertFigures(t, got[0], 10800, 3600, 3600, 3600, 3600)
					assert.Equal(t, 4, got[0].phases)
					continue
				}
				assertFigures(t, got[0], int(tc.length/time.Second), 0, 0, 0, 0)
				assert.Equal(t, 1, got[0].phases)
				assert.Equal(t, 1, openedInt(e, asleepPhases))
			}
		})
	}
}

// The copy with stages is captured first and processed last: the stored night takes its stages when they fit
// and keeps its own times and capture time, as if the two had come in order.
func TestNightWithStagesProcessedLast(t *testing.T) {
	at := time.Date(2026, 9, 2, 22, 0, 0, 0, time.UTC)
	t1, t2 := at.Add(24*time.Hour), at.Add(25*time.Hour)
	for name, tc := range map[string]struct {
		start  time.Time
		length time.Duration
		taken  bool
	}{
		"same times":  {at, 8 * time.Hour, true},
		"start moved": {at.Add(-10 * time.Minute), 8 * time.Hour, true},
		"too short":   {at, 3 * time.Hour, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.register(healthconnect.Slug, healthConnectMap)
			staged := e.uploadedAt(t1, healthconnect.Slug, hcNight("n-1", at, at.Add(8*time.Hour), fourStages...))
			bare := e.uploadedAt(t2, healthconnect.Slug, hcNight("n-1", tc.start, tc.start.Add(tc.length)))
			e.process(bare)
			c := e.process(staged)
			if tc.taken {
				assert.Equal(t, TableCount{Written: 1}, c[tSleep])
				assert.Equal(t, TableCount{Written: 4}, c[tPhases])
			} else {
				assert.Equal(t, TableCount{Skipped: 1}, c[tSleep])
				assert.Equal(t, TableCount{Skipped: 4}, c[tPhases])
			}
			check := func() {
				t.Helper()
				got := e.nights()
				require.Len(t, got, 1)
				assert.True(t, got[0].start.Equal(tc.start))
				assert.True(t, got[0].end.Equal(tc.start.Add(tc.length)))
				captured := e.scalar(`SELECT captured_at FROM ohs_data.sleep_sessions WHERE tenant_id = $1`, e.tenant).(time.Time)
				assert.True(t, captured.Equal(t2), "the times are those of the newer copy: %s", captured)
				if tc.taken {
					assertFigures(t, got[0], 10800, 3600, 3600, 3600, 3600)
					assert.Equal(t, 4, got[0].phases)
					assert.Zero(t, openedInt(e, asleepPhases))
					return
				}
				assert.Equal(t, int(tc.length/time.Second), *got[0].total)
				assert.Equal(t, 1, got[0].phases)
				assert.Equal(t, 1, openedInt(e, asleepPhases))
			}
			check()
			before := e.rowVersions("sleep_sessions") + e.rowVersions("sleep_phases")
			e.process(bare)
			e.process(staged)
			check()
			assert.Equal(t, before, e.rowVersions("sleep_sessions")+e.rowVersions("sleep_phases"), "a replay writes nothing")
		})
	}
}

// One upload holds the night with its stages and without: the last line gives the times, and the stages
// stay when these times hold them.
func TestBothCopiesOfANightInOneUpload(t *testing.T) {
	at := time.Date(2026, 9, 2, 22, 0, 0, 0, time.UTC)
	staged := hcNight("n-1", at, at.Add(8*time.Hour), fourStages...)
	fits, short := hcNight("n-1", at, at.Add(7*time.Hour)), hcNight("n-1", at, at.Add(3*time.Hour))
	for name, tc := range map[string]struct {
		lines  []string
		hours  int
		stages bool
	}{
		"stages first":               {[]string{staged, fits}, 7, true},
		"stages last":                {[]string{fits, staged}, 8, true},
		"stages first, do not fit":   {[]string{staged, short}, 3, false},
		"stages last, did not fit":   {[]string{short, staged}, 8, true},
		"stages between two copies":  {[]string{short, staged, fits}, 7, true},
		"a copy that fits, then not": {[]string{staged, fits, short}, 3, false},
		"no stages, longer last":     {[]string{short, fits}, 7, false},
		"no stages, shorter last":    {[]string{fits, short}, 3, false},
		"no stages, the same twice":  {[]string{fits, fits}, 7, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.register(healthconnect.Slug, healthConnectMap)
			job := e.upload(e.tenant, e.user, healthconnect.Slug, "SleepSession", tc.lines...)
			for range 2 {
				e.process(job)
				got := e.nights()
				require.Len(t, got, 1)
				assert.True(t, got[0].end.Equal(at.Add(time.Duration(tc.hours)*time.Hour)))
				if tc.stages {
					assertFigures(t, got[0], 10800, 3600, 3600, 3600, 3600)
					assert.Equal(t, 4, got[0].phases)
					assert.Zero(t, openedInt(e, asleepPhases))
					continue
				}
				require.NotNil(t, got[0].total)
				assert.Equal(t, tc.hours*3600, *got[0].total)
				assert.Nil(t, got[0].deep)
				assert.Equal(t, 1, got[0].phases)
				assert.Equal(t, 1, openedInt(e, asleepPhases))
			}
		})
	}
}

// Two copies without stages in one upload, and a stored night whose stages they hold: the stages stay, and
// the figures are theirs, not the length of one of the copies.
func TestTwoCopiesWithoutStagesKeepTheStoredOnes(t *testing.T) {
	at := time.Date(2026, 9, 2, 22, 0, 0, 0, time.UTC)
	e := newEnv(t)
	e.register(healthconnect.Slug, healthConnectMap)
	e.process(e.uploadedAt(at.Add(24*time.Hour), healthconnect.Slug, hcNight("n-1", at, at.Add(6*time.Hour), fourStages...)))
	again := e.uploadedAt(at.Add(25*time.Hour), healthconnect.Slug,
		hcNight("n-1", at, at.Add(7*time.Hour)), hcNight("n-1", at, at.Add(8*time.Hour)))
	for range 2 {
		e.process(again)
		got := e.nights()
		require.Len(t, got, 1)
		assert.True(t, got[0].end.Equal(at.Add(8*time.Hour)))
		assertFigures(t, got[0], 10800, 3600, 3600, 3600, 3600)
		assert.Equal(t, 4, got[0].phases)
		assert.Zero(t, openedInt(e, asleepPhases))
	}
}

// The same rules with sealed rows and with clear ones (no vault configured).
func TestNightCopiesSealedAndClear(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2026, 9, 2, 22, 0, 0, 0, time.UTC)
		write := func(captured time.Duration, raw string) {
			t.Helper()
			var fields map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &fields))
			res, err := healthconnect.New().Map(connector.RawRecord{UserID: e.user.String(), Provider: healthconnect.Slug, Fields: fields})
			require.NoError(t, err)
			require.Len(t, res.SleepSessions, 1)
			e.writeAt(at.Add(24*time.Hour+captured), &model.MapResult{SleepSessions: res.SleepSessions, SleepPhases: res.SleepPhases})
		}
		staged := hcNight("n-1", at, at.Add(8*time.Hour), fourStages...)
		write(2*time.Hour, hcNight("n-1", at, at.Add(7*time.Hour)))
		write(time.Hour, staged)
		got := e.nights()
		require.Len(t, got, 1)
		assert.True(t, got[0].end.Equal(at.Add(7*time.Hour)))
		assertFigures(t, got[0], 10800, 3600, 3600, 3600, 3600)
		assert.Equal(t, 4, got[0].phases)

		write(3*time.Hour, hcNight("n-1", at, at.Add(3*time.Hour)))
		write(time.Hour, staged)
		got = e.nights()
		require.Len(t, got, 1)
		assertFigures(t, got[0], 10800, 0, 0, 0, 0)
		assert.Equal(t, 1, got[0].phases)
	})
}
