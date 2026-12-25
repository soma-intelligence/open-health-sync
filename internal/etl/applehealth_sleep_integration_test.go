// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/applehealth"
	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// HealthKit sleep analysis values, as the SDK uploads them.
const (
	hkInBed       = 0
	hkUnspecified = 1
	hkAwake       = 2
	hkCore        = 3
	hkDeep        = 4
	hkREM         = 5
)

// sleepLine is one sleep analysis sample in the SDK's upload shape.
func sleepLine(value int, start, end string) string {
	return line(map[string]any{
		"categoryType": "HKCategoryTypeIdentifierSleepAnalysis",
		"value":        value,
		"startDate":    start,
		"endDate":      end,
		"metadata":     map[string]any{"HKTimeZone": "Europe/Paris"},
		"sourceName":   "Apple Watch",
		"device":       "Apple Watch",
	})
}

// Two nights and a nap of one person in Paris (UTC+1), filed by the SDK and
// the export converter under the local day each sample starts on. Each night
// starts in one part and ends in the next one.
var (
	night1InBed = sleepLine(hkInBed, "2026-01-10T21:30:00Z", "2026-01-11T05:45:00Z")
	night1      = []string{
		sleepLine(hkCore, "2026-01-10T21:45:00Z", "2026-01-10T22:45:00Z"), // 3600 s, Paris 22:45
		sleepLine(hkDeep, "2026-01-10T22:45:00Z", "2026-01-10T23:30:00Z"), // 2700 s, Paris 23:45
		sleepLine(hkREM, "2026-01-10T23:30:00Z", "2026-01-11T00:15:00Z"),  // 2700 s, Paris 00:30, next day
		sleepLine(hkAwake, "2026-01-11T00:15:00Z", "2026-01-11T00:25:00Z"),
		sleepLine(hkCore, "2026-01-11T00:25:00Z", "2026-01-11T03:25:00Z"), // 10800 s
		sleepLine(hkREM, "2026-01-11T03:25:00Z", "2026-01-11T04:25:00Z"),  // 3600 s
		sleepLine(hkCore, "2026-01-11T04:25:00Z", "2026-01-11T05:30:00Z"), // 3900 s
	}
	nap         = sleepLine(hkCore, "2026-01-11T13:00:00Z", "2026-01-11T13:40:00Z") // 2400 s
	night2InBed = sleepLine(hkInBed, "2026-01-11T22:00:00Z", "2026-01-12T06:00:00Z")
	night2      = []string{
		sleepLine(hkCore, "2026-01-11T22:10:00Z", "2026-01-11T23:00:00Z"), // 3000 s, Paris 23:10
		sleepLine(hkDeep, "2026-01-11T23:00:00Z", "2026-01-12T00:30:00Z"), // 5400 s, Paris 00:00, next day
		sleepLine(hkCore, "2026-01-12T00:30:00Z", "2026-01-12T05:50:00Z"), // 19200 s
	}
)

// dayParts files the nights as the SDK does: one part per local start day.
// Without inBed, the iPhone recorded no time in bed (a watch alone).
func dayParts(inBed bool) [][]string {
	opt := func(l string) []string {
		if inBed {
			return []string{l}
		}
		return nil
	}
	return [][]string{
		slices.Concat(opt(night1InBed), night1[:2]), // 2026-01-10
		slices.Concat(night1[2:], []string{nap}, opt(night2InBed), // 2026-01-11
			night2[:1]),
		night2[1:], // 2026-01-12
	}
}

type storedNight struct {
	start, end                     time.Time
	total, deep, rem, light, awake *int
	phases, stagePhases            int
}

// nights returns the stored sleep sessions, oldest first, with their phases.
func (e *env) nights() []storedNight {
	e.t.Helper()
	rows, err := e.read().Query(context.Background(), `
		SELECT s.bedtime_start, s.bedtime_end, s.total_sleep_seconds, s.deep_sleep_seconds,
		       s.rem_sleep_seconds, s.light_sleep_seconds, s.awake_seconds,
		       (SELECT count(*) FROM ohs_data.sleep_phases p WHERE p.session_id = s.id),
		       (SELECT count(*) FROM ohs_data.sleep_phases p WHERE p.session_id = s.id AND p.phase <> 'in_bed')
		FROM ohs_data.sleep_sessions s
		WHERE s.tenant_id = $1 AND s.user_id = $2
		ORDER BY s.bedtime_start`, e.tenant, e.user)
	require.NoError(e.t, err)
	defer rows.Close()
	var out []storedNight
	for rows.Next() {
		var n storedNight
		require.NoError(e.t, rows.Scan(&n.start, &n.end, &n.total, &n.deep, &n.rem, &n.light, &n.awake, &n.phases, &n.stagePhases))
		out = append(out, n)
	}
	require.NoError(e.t, rows.Err())
	return out
}

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// assertFigures checks a night's figures in seconds.
func assertFigures(t *testing.T, n storedNight, total, deep, rem, light, awake int) {
	t.Helper()
	for _, f := range []struct {
		name string
		got  *int
		want int
	}{{"total", n.total, total}, {"deep", n.deep, deep}, {"rem", n.rem, rem}, {"light", n.light, light}, {"awake", n.awake, awake}} {
		if assert.NotNil(t, f.got, "%s of the night starting %s", f.name, n.start) {
			assert.Equal(t, f.want, *f.got, "%s of the night starting %s", f.name, n.start)
		}
	}
}

// A night recorded "in bed" takes its figures from the stages inside it, as
// the Health app's "time asleep" does.
func TestAppleHealthSleep_InBedNightGetsTotals(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(applehealth.New())
	e.process(e.upload(e.tenant, e.user, applehealth.Slug, "mixed", slices.Concat([]string{night1InBed}, night1)...))

	got := e.nights()
	require.Len(t, got, 1)
	assert.True(t, got[0].start.Equal(utc("2026-01-10T21:30:00Z")))
	assertFigures(t, got[0], 27300, 2700, 6300, 18300, 600)
	assert.Equal(t, 8, got[0].phases, "the in bed phase and the seven stages")
}

// Each night lands as one session with all its stages, whichever order the
// day parts are processed in and however often, with or without the
// iPhone's time in bed. The nap between the nights is a session of its own.
func TestAppleHealthSleep_NightsAcrossDayParts(t *testing.T) {
	orders := map[string][]int{"in order": {0, 1, 2}, "reversed": {2, 1, 0}, "middle first": {1, 2, 0}}
	for _, inBed := range []bool{true, false} {
		for name, order := range orders {
			label := name + ", watch only"
			if inBed {
				label = name + ", with time in bed"
			}
			t.Run(label, func(t *testing.T) {
				e := newEnv(t)
				e.reg.Register(applehealth.New())
				parts := dayParts(inBed)
				for round := range 2 { // the second round re-processes every part
					for _, i := range order {
						e.process(e.upload(e.tenant, e.user, applehealth.Slug, "mixed", parts[i]...))
					}
					got := e.nights()
					require.Len(t, got, 3, "round %d: two nights and a nap", round)

					night, napS, night2S := got[0], got[1], got[2]
					assertFigures(t, night, 27300, 2700, 6300, 18300, 600)
					assertFigures(t, napS, 2400, 0, 0, 2400, 0)
					assertFigures(t, night2S, 27600, 5400, 0, 22200, 0)
					assert.Equal(t, 7, night.stagePhases)
					assert.Equal(t, 1, napS.stagePhases)
					assert.Equal(t, 3, night2S.stagePhases)
					assert.True(t, napS.start.Equal(utc("2026-01-11T13:00:00Z")))
					if inBed {
						assert.True(t, night.start.Equal(utc("2026-01-10T21:30:00Z")))
						assert.True(t, night.end.Equal(utc("2026-01-11T05:45:00Z")))
						assert.True(t, night2S.start.Equal(utc("2026-01-11T22:00:00Z")))
					} else {
						assert.True(t, night.start.Equal(utc("2026-01-10T21:45:00Z")), "the first stage")
						assert.True(t, night.end.Equal(utc("2026-01-11T05:30:00Z")), "the last stage")
						assert.True(t, night2S.start.Equal(utc("2026-01-11T22:10:00Z")))
						assert.True(t, night2S.end.Equal(utc("2026-01-12T05:50:00Z")))
					}
					assert.Equal(t, 11+boolInt(inBed)*2, e.count("sleep_phases"), "no phase stored twice")
				}
			})
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// The day parts of one night, processed at the same time by several workers,
// still make one session per night.
func TestAppleHealthSleep_PartsProcessedAtOnce(t *testing.T) {
	for _, inBed := range []bool{true, false} {
		e := newEnv(t)
		e.reg.Register(applehealth.New())
		parts := dayParts(inBed)
		jobs := make([]queue.ETLJob, len(parts))
		for i, p := range parts {
			jobs[i] = e.upload(e.tenant, e.user, applehealth.Slug, "mixed", p...)
		}
		errs := make(chan error, len(jobs))
		var wg sync.WaitGroup
		for _, j := range jobs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := ProcessWith(context.Background(), e.pool, e.rs, j, e.opts())
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		got := e.nights()
		require.Len(t, got, 3, "time in bed: %v", inBed)
		assertFigures(t, got[0], 27300, 2700, 6300, 18300, 600)
		assertFigures(t, got[2], 27600, 5400, 0, 22200, 0)
	}
}

// repairSleepPhasesSQL and repairSleepSessionsSQL are the repair of
// docs/connectors/apple-health.md#sleep, with the two ids as parameters. Keep
// them in step.
const (
	repairSleepPhasesSQL = `DELETE FROM ohs_data.sleep_phases p USING ohs_data.sleep_sessions s
WHERE p.tenant_id = s.tenant_id AND p.user_id = s.user_id AND p.session_id = s.id
  AND s.provider = 'apple_health' AND s.tenant_id = $1 AND s.user_id = $2`
	repairSleepSessionsSQL = `DELETE FROM ohs_data.sleep_sessions
WHERE provider = 'apple_health' AND tenant_id = $1 AND user_id = $2`
)

// Nights stored wrong by an earlier version (stages under the next night's
// session, no figures) are rebuilt by the documented repair: delete the
// user's Apple Health sleep, then re-process the raw files.
func TestAppleHealthSleep_RepairRecipe(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(applehealth.New())
	var jobs []queue.ETLJob
	for _, p := range dayParts(true) {
		jobs = append(jobs, e.upload(e.tenant, e.user, applehealth.Slug, "mixed", p...))
		e.process(jobs[len(jobs)-1])
	}
	// What 0.1.0 stored: the first night's stages under the second one.
	e.exec(`UPDATE ohs_data.sleep_phases SET session_id = (SELECT max(id) FROM ohs_data.sleep_sessions WHERE tenant_id = $1)
		WHERE tenant_id = $1 AND phase <> 'in_bed' AND start_date < '2026-01-11T12:00:00Z'`, e.tenant)
	e.exec(`UPDATE ohs_data.sleep_sessions SET total_sleep_seconds = NULL WHERE tenant_id = $1`, e.tenant)

	e.exec(repairSleepPhasesSQL, e.tenant, e.user)
	e.exec(repairSleepSessionsSQL, e.tenant, e.user)
	assert.Equal(t, 0, e.count("sleep_sessions"))
	assert.Equal(t, 0, e.count("sleep_phases"))
	e.exec(reprocessUserSQL, e.tenant, e.user)
	for _, j := range jobs {
		e.process(j)
	}

	got := e.nights()
	require.Len(t, got, 3)
	assertFigures(t, got[0], 27300, 2700, 6300, 18300, 600)
	assertFigures(t, got[1], 2400, 0, 0, 2400, 0)
	assertFigures(t, got[2], 27600, 5400, 0, 22200, 0)
	assert.Equal(t, 13, e.count("sleep_phases"))
}

// Sleep a phone writes without a stage counts in the time asleep and in no stage, and a file read again
// does not count it twice.
func TestAppleHealthSleep_AsleepWithoutAStage(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(applehealth.New())
	lines := []string{
		night1InBed,
		sleepLine(hkUnspecified, "2026-01-10T21:45:00Z", "2026-01-11T00:15:00Z"), // 9000 s
		sleepLine(hkAwake, "2026-01-11T00:15:00Z", "2026-01-11T00:25:00Z"),       // 600 s
		sleepLine(hkUnspecified, "2026-01-11T00:25:00Z", "2026-01-11T05:30:00Z"), // 18300 s
	}
	for range 2 {
		e.process(e.upload(e.tenant, e.user, applehealth.Slug, "mixed", lines...))
		got := e.nights()
		require.Len(t, got, 1)
		assertFigures(t, got[0], 27300, 0, 0, 0, 600)
		assert.Equal(t, 4, got[0].phases, "the in bed phase and the three stages")
		assert.Equal(t, 4, e.count("sleep_phases"), "no phase stored twice")
	}
}

// Sleep without a stage that an older version stored as light sleep, and the same file read again: the
// stage keeps its row, nothing is counted twice and the time asleep holds.
func TestAppleHealthSleep_OldLightRowReadAgain(t *testing.T) {
	e := newEnv(t)
	real := applehealth.New()
	e.register(applehealth.Slug, func(r connector.RawRecord) (model.MapResult, error) {
		mr, err := real.Map(r)
		for i := range mr.SleepPhases {
			if mr.SleepPhases[i].Phase == model.SleepStageAsleep {
				mr.SleepPhases[i].Phase = model.SleepStageLight
			}
		}
		return mr, err
	})
	lines := []string{
		night1InBed,
		sleepLine(hkUnspecified, "2026-01-10T21:45:00Z", "2026-01-11T00:15:00Z"), // 9000 s
		sleepLine(hkUnspecified, "2026-01-11T00:25:00Z", "2026-01-11T05:30:00Z"), // 18300 s
	}
	e.process(e.upload(e.tenant, e.user, applehealth.Slug, "mixed", lines...))
	got := e.nights()
	require.Len(t, got, 1)
	assertFigures(t, got[0], 27300, 0, 0, 27300, 0)

	e.reg = connector.NewRegistry()
	e.reg.Register(real)
	e.process(e.upload(e.tenant, e.user, applehealth.Slug, "mixed", lines...))
	got = e.nights()
	require.Len(t, got, 1)
	assert.Equal(t, 27300, *got[0].total, "the time asleep is not counted twice")
	assert.Equal(t, 3, e.count("sleep_phases"), "no phase stored twice")
	assert.Equal(t, 2, openedInt(e, `SELECT count(*) FROM ohs_data.sleep_phases
		WHERE tenant_id = $1 AND user_id = $2 AND phase = 'light'`), "the rows stay as stored: the read calls them asleep")
}

// openedInt is the figure sql counts for the env's user, over opened rows.
func openedInt(e *env, sql string) int {
	e.t.Helper()
	var n int
	require.NoError(e.t, e.read().QueryRow(context.Background(), sql, e.tenant, e.user).Scan(&n))
	return n
}

// sourcedSleep is one sleep analysis sample in Tokyo, with the application that wrote it.
func sourcedSleep(value int, start, end, name, bundle string) string {
	return line(map[string]any{
		"categoryType": "HKCategoryTypeIdentifierSleepAnalysis", "value": value, "startDate": start, "endDate": end,
		"metadata": map[string]any{"HKTimeZone": "Asia/Tokyo"}, "sourceName": name, "sourceBundleId": bundle,
		"device": "Apple Watch", // both applications read the same watch
	})
}

const (
	watchName, watchBundle = "Lea's Apple Watch", "com.apple.health.W"
	appName, appBundle     = "Dormir", "com.example.dormir"
)

// sleepMeta is a metadata value of each stored session, oldest first.
func (e *env) sleepMeta(key string) []string {
	e.t.Helper()
	rows, err := e.read().Query(context.Background(), `SELECT coalesce(metadata->>'`+key+`', '')
		FROM ohs_data.sleep_sessions WHERE tenant_id = $1 AND user_id = $2 ORDER BY bedtime_start`, e.tenant, e.user)
	require.NoError(e.t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		require.NoError(e.t, rows.Scan(&v))
		out = append(out, v)
	}
	require.NoError(e.t, rows.Err())
	return out
}

// A watch and a sleep application score one night: two sessions, one night in the merged view.
func TestTwoApplicationsMakeTwoSessions(t *testing.T) {
	watch := []string{
		sourcedSleep(hkCore, "2026-02-03T14:00:00Z", "2026-02-03T17:00:00Z", watchName, watchBundle),
		sourcedSleep(hkDeep, "2026-02-03T17:00:00Z", "2026-02-03T18:00:00Z", watchName, watchBundle),
	}
	app := []string{
		sourcedSleep(hkCore, "2026-02-03T14:10:00Z", "2026-02-03T18:10:00Z", appName, appBundle),
	}
	for name, order := range map[string][][]string{"watch first": {watch, app}, "app first": {app, watch}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.reg.Register(applehealth.New())
			for range 2 { // every file is read twice
				for _, part := range order {
					e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", part...))
				}
			}
			ns := e.nights()
			require.Len(t, ns, 2)
			assertFigures(t, ns[0], 4*3600, 3600, 0, 3*3600, 0)
			assertFigures(t, ns[1], 4*3600, 0, 0, 4*3600, 0)
			assert.Equal(t, 3, e.count("sleep_phases"))
			assert.Equal(t, []string{watchName, appName}, e.sleepMeta("sourceName"))
			assert.Equal(t, []string{watchBundle, appBundle}, e.sleepMeta("sourceBundleId"))
			assert.Equal(t, []string{"Asia/Tokyo", "Asia/Tokyo"}, e.sleepMeta("timezone"))
			assert.Equal(t, []string{"true", "true"}, e.sleepMeta("synthesized"))
			pg, err := read.Sleep(vault.NewContext(context.Background(), e.v), e.pool, e.tenant, e.user, read.Query{})
			require.NoError(t, err)
			require.Len(t, pg.Records, 1, "the merged view keeps the watch's night")
			assert.Equal(t, 3600, *pg.Records[0].DeepSleepSeconds)
		})
	}
}

// The phone's time in bed frames the stages of one source; the other source keeps its own session,
// whichever file comes first and however often.
func TestTimeInBedTakesOneSource(t *testing.T) {
	inBed := sourcedSleep(hkInBed, "2026-02-03T13:30:00Z", "2026-02-03T21:00:00Z", "iPhone", "com.apple.health.P")
	watch := sourcedSleep(hkCore, "2026-02-03T14:00:00Z", "2026-02-03T20:00:00Z", watchName, watchBundle)
	app := sourcedSleep(hkCore, "2026-02-03T14:10:00Z", "2026-02-03T19:10:00Z", appName, appBundle)
	for name, files := range map[string][][]string{
		"one file":         {{inBed, watch, app}},
		"time in bed last": {{app}, {watch}, {inBed}},
		"watch first":      {{watch}, {inBed}, {app}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.reg.Register(applehealth.New())
			for range 2 {
				for _, f := range files {
					e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", f...))
				}
				ns := e.nights()
				require.Len(t, ns, 2)
				assert.Equal(t, utc("2026-02-03T13:30:00Z"), ns[0].start.UTC())
				assertFigures(t, ns[0], 6*3600, 0, 0, 6*3600, 0)
				assertFigures(t, ns[1], 5*3600, 0, 0, 5*3600, 0)
				assert.Equal(t, []string{watchBundle, ""}, e.sleepMeta("stages_source"))
				assert.Equal(t, []string{"iPhone", appName}, e.sleepMeta("sourceName"))
				assert.Equal(t, 3, e.count("sleep_phases"), "no phase stored twice")
			}
		})
	}
}

// The source a time in bed took stays, also when a watch sends its stages later.
func TestTimeInBedKeepsItsSource(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(applehealth.New())
	files := [][]string{
		{sourcedSleep(hkInBed, "2026-02-03T13:30:00Z", "2026-02-03T21:00:00Z", "iPhone", "com.apple.health.P"),
			sourcedSleep(hkCore, "2026-02-03T14:10:00Z", "2026-02-03T19:10:00Z", appName, appBundle)},
		{sourcedSleep(hkDeep, "2026-02-03T14:00:00Z", "2026-02-03T20:00:00Z", watchName, watchBundle)},
	}
	for range 2 {
		for _, f := range files {
			e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", f...))
		}
		ns := e.nights()
		require.Len(t, ns, 2)
		assertFigures(t, ns[0], 5*3600, 0, 0, 5*3600, 0)
		assertFigures(t, ns[1], 6*3600, 6*3600, 0, 0, 0)
		assert.Equal(t, []string{appBundle, ""}, e.sleepMeta("stages_source"))
	}
}

// A night stored before the stages kept their source holds those of two applications together. The
// same stages, read again with their source, add nothing.
func TestNightStoredWithoutSourcesReadAgain(t *testing.T) {
	type stage struct {
		value                    int
		start, end, name, bundle string
	}
	stages := []stage{
		{hkCore, "2026-02-03T14:00:00Z", "2026-02-03T17:00:00Z", watchName, watchBundle},
		{hkDeep, "2026-02-03T17:00:00Z", "2026-02-03T18:00:00Z", watchName, watchBundle},
		{hkUnspecified, "2026-02-03T14:10:00Z", "2026-02-03T18:10:00Z", appName, appBundle},
	}
	inBed := stage{hkInBed, "2026-02-03T13:30:00Z", "2026-02-03T21:00:00Z", "iPhone", "com.apple.health.P"}
	for name, night := range map[string][]stage{"built": stages, "in bed": append([]stage{inBed}, stages...)} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.reg.Register(applehealth.New())
			var before, after []string
			for _, s := range night {
				after = append(after, sourcedSleep(s.value, s.start, s.end, s.name, s.bundle))
				if s.value == hkInBed {
					before = append(before, after[len(after)-1]) // its source was always kept
					continue
				}
				before = append(before, line(map[string]any{
					"categoryType": "HKCategoryTypeIdentifierSleepAnalysis", "value": s.value, "startDate": s.start, "endDate": s.end}))
			}
			e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", before...))
			stored := e.nights()
			require.Len(t, stored, 1)
			for range 2 {
				e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", after...))
				assert.Equal(t, stored, e.nights(), "a file read again adds nothing")
				assert.Equal(t, len(night), e.count("sleep_phases"))
			}

			// Of the hours that follow, those of a single source go to the stored night, the others to theirs.
			late := sourcedSleep(hkREM, "2026-02-03T18:10:00Z", "2026-02-03T19:10:00Z", watchName, watchBundle)
			other := sourcedSleep(hkCore, "2026-02-03T18:10:00Z", "2026-02-03T18:40:00Z", appName, appBundle)
			for range 2 {
				e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", append([]string{late}, after...)...))
				ns := e.nights()
				require.Len(t, ns, 1)
				assertFigures(t, ns[0], *stored[0].total+3600, 3600, 3600, *stored[0].light, 0)
				assert.Equal(t, []string{watchBundle}, e.sleepMeta("stages_added"))
			}
			for range 2 {
				e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", append([]string{other, late}, after...)...))
				ns := e.nights()
				require.Len(t, ns, 2)
				assertFigures(t, ns[1], 1800, 0, 0, 1800, 0)
				assert.Equal(t, appName, e.sleepMeta("sourceName")[1])
				assert.Equal(t, len(night)+2, e.count("sleep_phases"))
			}
		})
	}
}
