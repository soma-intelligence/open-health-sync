// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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

// oldNight is a stored night of a source: its sleep figures (nil is null) and one phase of seven hours.
type oldNight struct {
	provider, source      string
	at                    time.Time
	total, light, deep    *int
	phase                 string
	sealed                bool           // for the user of mixed rows
	metadata              map[string]any // instead of the source's name
	wantLight, wantServed any            // the light seconds and the phase the API serves
}

func (n oldNight) result() *model.MapResult {
	hash := n.provider + n.source + n.at.Format(time.RFC3339)
	p := model.SleepPhase{Phase: n.phase, StartDate: n.at, EndDate: n.at.Add(7 * time.Hour), DurationS: 7 * 3600, ParentContentHash: hash}
	p.ContentHash = model.SleepPhaseContentHash(p)
	md := n.metadata
	if md == nil {
		md = map[string]any{"sourceName": n.source, "sourceBundleId": "com.example." + n.source}
	}
	return &model.MapResult{
		SleepSessions: []model.SleepSession{{Provider: n.provider, BedtimeStart: n.at, BedtimeEnd: n.at.Add(8 * time.Hour),
			ContentHash: hash, TotalSleepSeconds: n.total, LightSleepSeconds: n.light, DeepSleepSeconds: n.deep,
			Metadata: md}},
		SleepPhases: []model.SleepPhase{p},
	}
}

func secs(v int) *int { return &v }

// checkNights stores the nights, oldest first, for a user of f and reads them back: in the list, one by
// one, as observations and as phases.
func checkNights(t *testing.T, f statsFixture, user uuid.UUID, sealed func(oldNight) bool, nights []oldNight) {
	t.Helper()
	ctx := vault.NewContext(context.Background(), f.v)
	for _, n := range nights {
		var write *vault.Vault
		if sealed(n) {
			write = f.v
		}
		_, err := etl.WriteSynthetic(ctx, f.pool, write, f.tenant, user, n.provider, n.result())
		require.NoError(t, err)
	}
	check := func(i int, s SleepSession) {
		n := nights[i]
		name := fmt.Sprintf("night %d of %s %s", i, n.provider, n.source)
		require.True(t, s.BedtimeStart.Equal(n.at), name)
		if n.wantLight == nil {
			assert.Nil(t, s.LightSleepSeconds, name)
		} else if assert.NotNil(t, s.LightSleepSeconds, name) {
			assert.Equal(t, n.wantLight, *s.LightSleepSeconds, name)
		}
		assert.Equal(t, n.total, s.TotalSleepSeconds, "%s: the total stays", name)
	}
	// A page of one night answers as a page of all of them: the nights around it are read, not the page.
	for _, limit := range []int{0, 1} {
		var got []SleepSession
		for q := (Query{Limit: limit}); ; {
			pg, err := Sleep(ctx, f.pool, f.tenant, user, q)
			require.NoError(t, err)
			got = append(got, pg.Records...)
			if q.Cursor = pg.NextCursor; q.Cursor == "" {
				break
			}
		}
		require.Len(t, got, len(nights))
		for i, s := range got {
			check(i, s)
			one, err := SleepPhases(ctx, f.pool, f.tenant, user, s.ID, Query{})
			require.NoError(t, err)
			require.Len(t, one.Records, 1)
			assert.Equal(t, nights[i].wantServed, one.Records[0].Phase, "phase of night %d", i)
			of, err := SleepPhasesOf(ctx, f.pool, f.tenant, user, s, Query{})
			require.NoError(t, err)
			assert.Equal(t, one, of, "the phases of a listed session")
		}
	}
	obs, err := Observations(ctx, f.pool, f.tenant, user, Query{}, ObservationFilter{Sleep: true})
	require.NoError(t, err)
	require.Len(t, obs.Records, len(nights))
	for i, r := range obs.Records {
		check(i, *r.Sleep)
	}
}

// Which stored nights are read as sleep without a stage.
func TestWhichNightsReadAsAsleep(t *testing.T) {
	const night = 7 * 3600
	at := time.Date(2026, 4, 1, 22, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return at.Add(time.Duration(d) * 24 * time.Hour) }
	for name, nights := range map[string][]oldNight{
		"a Fitbit classic night": {
			{provider: "fitbit", source: "band", at: day(0), total: secs(night), phase: "light", wantLight: nil, wantServed: "asleep"},
			{provider: "fitbit", source: "band", at: day(2), total: secs(night), light: secs(0), deep: secs(night), phase: "deep", wantLight: 0, wantServed: "deep"},
		},
		"a Fitbit night of light sleep": {
			{provider: "fitbit", source: "band", at: day(0), total: secs(night), light: secs(night), phase: "light", wantLight: night, wantServed: "light"},
		},
		"a Health Connect night read again": {
			{provider: "health_connect", source: "band", at: day(0), total: secs(night), light: secs(0), deep: secs(0), phase: "light", wantLight: 0, wantServed: "asleep"},
			{provider: "health_connect", source: "band", at: day(2), total: secs(night), light: secs(0), deep: secs(night), phase: "light", wantLight: 0, wantServed: "light"},
		},
		"no total": {
			{provider: "fitbit", source: "band", at: day(0), phase: "light", wantLight: nil, wantServed: "light"},
		},
		"providers that always had stages": {
			{provider: "oura", source: "ring", at: day(0), total: secs(night), light: secs(night), phase: "light", wantLight: night, wantServed: "light"},
			{provider: "withings", source: "mat", at: day(1), total: secs(night), light: secs(night), phase: "light", wantLight: night, wantServed: "light"},
			{provider: "polar", source: "watch", at: day(2), total: secs(night), light: secs(night), phase: "light", wantLight: night, wantServed: "light"},
		},
		// Stages that name their source were stored after the phase "asleep" existed: their light is light.
		"stages that name their source": {
			{provider: "apple_health", source: "nap", at: day(0), total: secs(night), light: secs(night), phase: "light", wantLight: night, wantServed: "light",
				metadata: map[string]any{"synthesized": true, "sourceName": "Dormir", "sourceBundleId": "com.example.dormir"}},
			{provider: "apple_health", source: "bed", at: day(1), total: secs(night), light: secs(night), phase: "light", wantLight: night, wantServed: "light",
				metadata: map[string]any{"sourceName": "iPhone", "stages_source": "com.example.dormir"}},
			{provider: "apple_health", source: "old", at: day(2), total: secs(night), light: secs(night), phase: "light", wantLight: 0, wantServed: "asleep",
				metadata: map[string]any{"synthesized": true}},
		},
		// Before a Health Connect night named its application under sourceBundleId, data_origin did.
		"one Health Connect application, before and after": {
			{provider: "health_connect", source: "watch", at: day(0), total: secs(night), light: secs(night), phase: "light", wantLight: night, wantServed: "light",
				metadata: map[string]any{"data_origin": "com.example.watch"}},
			{provider: "health_connect", source: "phone", at: day(1), total: secs(night), light: secs(night), phase: "light", wantLight: 0, wantServed: "asleep",
				metadata: map[string]any{"data_origin": "com.example.phone"}},
			{provider: "health_connect", source: "watch", at: day(2), total: secs(night), light: secs(0), deep: secs(night), phase: "deep", wantLight: 0, wantServed: "deep"},
		},
		"deep sleep 28 days later": {
			{provider: "apple_health", source: "watch", at: day(0), total: secs(night), light: secs(night), phase: "light", wantLight: night, wantServed: "light"},
			{provider: "apple_health", source: "watch", at: day(28), total: secs(night), light: secs(0), deep: secs(night), phase: "deep", wantLight: 0, wantServed: "deep"},
		},
		"deep sleep more than 28 days later": {
			{provider: "apple_health", source: "watch", at: day(0), total: secs(night), light: secs(night), phase: "light", wantLight: 0, wantServed: "asleep"},
			{provider: "apple_health", source: "watch", at: day(28).Add(time.Minute), total: secs(night), light: secs(0), deep: secs(night), phase: "deep", wantLight: 0, wantServed: "deep"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStatsFixture(t, [2]time.Time{time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC)})
			checkNights(t, f, f.clear, func(oldNight) bool { return false }, nights)
			checkNights(t, f, f.sealed, func(oldNight) bool { return true }, nights)
		})
	}
}

// While the vault seals the stored rows, one source has clear and sealed nights: it is one source.
func TestAsleepWithClearAndSealedNights(t *testing.T) {
	const night = 7 * 3600
	at := time.Date(2026, 4, 1, 22, 0, 0, 0, time.UTC)
	nights := []oldNight{
		{provider: "apple_health", source: "watch", at: at, total: secs(night), light: secs(night), phase: "light", wantLight: night, wantServed: "light"},
		{provider: "apple_health", source: "phone", at: at.Add(24 * time.Hour), total: secs(night), light: secs(night), phase: "light", wantLight: 0, wantServed: "asleep"},
		{provider: "apple_health", source: "watch", at: at.Add(48 * time.Hour), total: secs(night), light: secs(0), deep: secs(night), phase: "deep", sealed: true, wantLight: 0, wantServed: "deep"},
		{provider: "apple_health", source: "phone", at: at.Add(72 * time.Hour), total: secs(night), light: secs(night), phase: "light", sealed: true, wantLight: 0, wantServed: "asleep"},
	}
	f := newStatsFixture(t, [2]time.Time{time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC)})
	checkNights(t, f, f.sealed, func(n oldNight) bool { return n.sealed }, nights)
	var clear, sealed int
	require.NoError(t, f.pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE sealed IS NULL), count(*) FILTER (WHERE sealed IS NOT NULL)
		FROM ohs_data.sleep_sessions WHERE tenant_id = $1 AND user_id = $2`, f.tenant, f.sealed).Scan(&clear, &sealed))
	assert.Equal(t, []int{2, 2}, []int{clear, sealed})
}

// sleepReads counts the reads of sleep_sessions.
type sleepReads struct {
	Querier
	n int
}

func (c *sleepReads) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.count(sql)
	return c.Querier.Query(ctx, sql, args...)
}

func (c *sleepReads) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.count(sql)
	return c.Querier.QueryRow(ctx, sql, args...)
}

func (c *sleepReads) count(sql string) {
	if strings.Contains(sql, "sleep_sessions") {
		c.n++
	}
}

// The phases of a listed session need no other read of the sessions: the list has made the test.
func TestPhasesOfAPageReadNoSession(t *testing.T) {
	f := newStatsFixture(t, [2]time.Time{time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC)})
	ctx := vault.NewContext(context.Background(), f.v)
	n := oldNight{provider: "apple_health", source: "phone", at: time.Date(2026, 4, 1, 22, 0, 0, 0, time.UTC), total: secs(3600), light: secs(3600), phase: "light"}
	_, err := etl.WriteSynthetic(ctx, f.pool, f.v, f.tenant, f.sealed, n.provider, n.result())
	require.NoError(t, err)
	pg, err := Sleep(ctx, f.pool, f.tenant, f.sealed, Query{})
	require.NoError(t, err)
	require.Len(t, pg.Records, 1)
	db := &sleepReads{Querier: f.pool}
	ph, err := SleepPhasesOf(ctx, db, f.tenant, f.sealed, pg.Records[0], Query{})
	require.NoError(t, err)
	require.Len(t, ph.Records, 1)
	assert.Equal(t, "asleep", ph.Records[0].Phase)
	assert.Zero(t, db.n)
}
