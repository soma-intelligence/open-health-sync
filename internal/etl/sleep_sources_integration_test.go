// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/applehealth"
	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// One night that a watch and a sleep application both score, with the times in bed of a phone.
var (
	bedEvening = sourcedSleep(hkInBed, "2026-02-03T21:30:00Z", "2026-02-03T22:15:00Z", "iPhone", "com.apple.health.P")
	bedNight   = sourcedSleep(hkInBed, "2026-02-03T22:40:00Z", "2026-02-04T07:00:00Z", "iPhone", "com.apple.health.P")
	bedFirst   = sourcedSleep(hkInBed, "2026-02-03T22:30:00Z", "2026-02-04T02:00:00Z", "iPhone", "com.apple.health.P")
	bedSecond  = sourcedSleep(hkInBed, "2026-02-04T02:10:00Z", "2026-02-04T07:00:00Z", "iPhone", "com.apple.health.P")
	watchFile  = watchStages(watchBundle, "")
	appFile    = []string{
		sourcedSleep(hkREM, "2026-02-03T22:50:00Z", "2026-02-04T01:30:00Z", appName, appBundle),
		sourcedSleep(hkREM, "2026-02-04T01:30:00Z", "2026-02-04T07:05:00Z", appName, appBundle),
	}
)

const watchAsleep, watchDeep = 29700, 3600

// watchStages are the watch's stages of the night: 8 h 15 asleep, 1 h of it deep. bundle is empty in an
// export; fraction is what the SDK writes after the seconds.
func watchStages(bundle, fraction string) []string {
	at := func(s string) string { return s + fraction + "Z" }
	return []string{
		sourcedSleep(hkCore, at("2026-02-03T22:45:00"), at("2026-02-04T01:00:00"), watchName, bundle),
		sourcedSleep(hkDeep, at("2026-02-04T01:00:00"), at("2026-02-04T02:00:00"), watchName, bundle),
		sourcedSleep(hkCore, at("2026-02-04T02:00:00"), at("2026-02-04T07:00:00"), watchName, bundle),
	}
}

// eachLine cuts files into uploads of one line, which ChunkRecords cannot do: it counts bulk records only.
func eachLine(files [][]string) [][]string {
	var out [][]string
	for _, f := range files {
		for _, l := range f {
			out = append(out, []string{l})
		}
	}
	return out
}

// mergedSleep is the time asleep and the deep sleep the merged view adds up to.
func (e *env) mergedSleep() (total, deep int) {
	e.t.Helper()
	pg, err := read.Sleep(vault.NewContext(context.Background(), e.v), e.pool, e.tenant, e.user, read.Query{})
	require.NoError(e.t, err)
	for _, s := range pg.Records {
		if s.TotalSleepSeconds != nil {
			total += *s.TotalSleepSeconds
		}
		if s.DeepSleepSeconds != nil {
			deep += *s.DeepSleepSeconds
		}
	}
	return total, deep
}

// sleepOrders runs check on a new user for every order of files, whole and cut into one line per upload,
// sealed and clear, after each of the two readings of all of them.
func sleepOrders(t *testing.T, files [][]string, orders [][]int, check func(t *testing.T, e *env)) {
	for _, order := range orders {
		var whole [][]string
		for _, i := range order {
			whole = append(whole, files[i])
		}
		for cut, uploads := range map[string][][]string{"whole": whole, "one line each": eachLine(whole)} {
			for _, clear := range []bool{false, true} {
				t.Run(fmt.Sprintf("%v, %s, clear %v", order, cut, clear), func(t *testing.T) {
					e := newEnv(t)
					e.reg.Register(applehealth.New())
					opts := e.opts()
					if clear {
						opts = e.clearOpts()
					}
					for range 2 {
						for _, u := range uploads {
							_, err := ProcessWith(context.Background(), e.pool, e.rs, e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", u...), opts)
							require.NoError(t, err)
						}
						check(t, e)
					}
				})
			}
		}
	}
}

func assertWatchNight(t *testing.T, e *env) {
	t.Helper()
	total, deep := e.mergedSleep()
	assert.Equal(t, watchAsleep, total, "the merged view gives the watch's time asleep")
	assert.Equal(t, watchDeep, deep, "the merged view gives the watch's deep sleep")
}

// Two times in bed in one night, and a sleep application in a file of its own: the application's night does
// not land in the time in bed the watch left empty.
func TestTwoTimesInBedTakeOneSource(t *testing.T) {
	sleepOrders(t, [][]string{slices.Concat([]string{bedEvening, bedNight}, watchFile), appFile}, [][]int{{0, 1}, {1, 0}}, func(t *testing.T, e *env) {
		assertWatchNight(t, e)
		assert.Equal(t, 7, e.count("sleep_phases"), "two times in bed, three stages of the watch, two of the application")
	})
}

// A time in bed that ends before the person sleeps does not meet the application's night, so the watch's
// stages cannot be in it: the view would list both nights.
func TestTimeInBedOutsideTheNight(t *testing.T) {
	sleepOrders(t, [][]string{{bedEvening}, watchFile, appFile}, [][]int{{0, 1, 2}, {0, 2, 1}, {2, 1, 0}}, func(t *testing.T, e *env) {
		assertWatchNight(t, e)
		assert.Equal(t, 6, e.count("sleep_phases"))
	})
}

// An export names the watch without its bundle and to the second, the SDK gives both the bundle and the
// milliseconds: one watch, one night.
func TestExportAndSDKAreOneWatch(t *testing.T) {
	for name, bed := range map[string][]string{"no time in bed": nil, "in bed": {bedNight}} {
		t.Run(name, func(t *testing.T) {
			files := [][]string{slices.Concat(bed, watchStages("", "")), watchStages(watchBundle, ".432")}
			sleepOrders(t, files, [][]int{{0, 1}, {1, 0}}, func(t *testing.T, e *env) {
				assertWatchNight(t, e)
				assert.Len(t, e.nights(), 1)
				assert.Equal(t, 3+len(bed), e.count("sleep_phases"))
			})
		})
	}
}

// A time in bed that holds the watch's stages is worn: a sleep application of the same night does not win,
// whatever its name.
func TestTimeInBedWithTheWatchIsWorn(t *testing.T) {
	app := []string{sourcedSleep(hkREM, "2026-02-03T22:50:00Z", "2026-02-04T07:05:00Z", "Aube", "aaa.aube")}
	other := []string{sourcedSleep(hkREM, "2026-02-03T22:55:00Z", "2026-02-04T07:05:00Z", "Brume", "bbb.brume")}
	sleepOrders(t, [][]string{slices.Concat([]string{bedNight}, watchFile), app, other}, [][]int{{0, 1, 2}, {2, 1, 0}}, func(t *testing.T, e *env) {
		assertWatchNight(t, e)
		require.Len(t, e.nights(), 3)
		// Only the session with the watch's stages is worn: the time in bed, or the watch's own session
		// when the time in bed was given an application before the watch came.
		rows, err := e.read().Query(context.Background(), `SELECT worn, coalesce(deep_sleep_seconds, 0) = 3600
			FROM ohs_data.sleep_sessions WHERE tenant_id = $1 AND user_id = $2`, e.tenant, e.user)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var worn, watch bool
			require.NoError(t, rows.Scan(&worn, &watch))
			assert.Equal(t, watch, worn)
		}
		require.NoError(t, rows.Err())
	})
}

// The first time in bed holds the whole night when the second one arrives, then the first file is read
// again: no stage is written twice.
func TestSecondTimeInBedArrivesLater(t *testing.T) {
	sleepOrders(t, [][]string{slices.Concat([]string{bedFirst}, watchFile), {bedSecond}, appFile}, [][]int{{0, 1, 0}, {0, 1, 2, 0}, {1, 0, 2}}, func(t *testing.T, e *env) {
		assertWatchNight(t, e)
		var stages int
		require.NoError(t, e.read().QueryRow(context.Background(), `SELECT count(*) FROM ohs_data.sleep_phases
			WHERE tenant_id = $1 AND user_id = $2 AND phase IN ('light', 'deep')`, e.tenant, e.user).Scan(&stages))
		assert.Equal(t, 3, stages)
	})
}

// A night whose first hours were stored before the stages kept their source gets the hours that follow.
func TestNightHalfStoredBeforeTheUpgrade(t *testing.T) {
	for name, bed := range map[string][]string{"built": nil, "in bed": {bedNight}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.reg.Register(applehealth.New())
			upload := func(lines ...string) {
				e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", lines...))
			}
			upload(slices.Concat(bed, []string{line(map[string]any{"categoryType": "HKCategoryTypeIdentifierSleepAnalysis",
				"value": hkCore, "startDate": "2026-02-03T22:45:00Z", "endDate": "2026-02-04T01:00:00Z"})})...)
			for range 2 {
				for _, l := range watchFile {
					upload(l)
				}
				require.Len(t, e.nights(), 1)
				assertFigures(t, e.nights()[0], watchAsleep, watchDeep, 0, watchAsleep-watchDeep, 0)
				assertWatchNight(t, e)
			}
			for range 2 { // the application has its own session, and the night still names the watch first
				upload(appFile...)
				upload(watchFile...)
				require.Len(t, e.nights(), 2)
				assertWatchNight(t, e)
				assert.Equal(t, 5+len(bed), e.count("sleep_phases"))
			}
		})
	}
}

// A time in bed that ends before the stages it holds is found again by those stages: the ones that follow
// join it, one upload at a time.
func TestStagesFollowTheirTimeInBed(t *testing.T) {
	sleepOrders(t, [][]string{{bedEvening}, watchFile}, [][]int{{0, 1}}, func(t *testing.T, e *env) {
		require.Len(t, e.nights(), 1)
		assertFigures(t, e.nights()[0], watchAsleep, watchDeep, 0, watchAsleep-watchDeep, 0)
		assertWatchNight(t, e)
	})
}

// assertOneNight checks that the merged view serves the night of one application, whole: which one comes first
// depends on their names on clear rows and on the hashes of these on sealed ones.
func assertOneNight(t *testing.T, e *env, want ...int) {
	t.Helper()
	total, _ := e.mergedSleep()
	assert.Contains(t, want, total, "the merged view gives one night")
}

// A time in bed that holds no sleep does not hide the session that has the stages, and neither does a
// session that is hidden itself.
func TestEmptyTimeInBedHidesNoSleep(t *testing.T) {
	bed := func(start, end, name, bundle string) []string {
		return []string{sourcedSleep(hkInBed, start, end, name, bundle)}
	}
	app := func(value int, start, end, name, bundle string) []string {
		return []string{sourcedSleep(value, start, end, name, bundle)}
	}
	orders := [][]int{{0, 1, 2}, {2, 1, 0}, {1, 2, 0}}
	t.Run("two times in bed", func(t *testing.T) {
		sleepOrders(t, [][]string{
			bed("2026-02-03T22:40:00Z", "2026-02-04T07:00:00Z", "iPhone", "com.apple.health.P"),
			bed("2026-02-03T22:45:00Z", "2026-02-04T06:55:00Z", appName, appBundle),
			app(hkDeep, "2026-02-03T22:50:00Z", "2026-02-04T06:50:00Z", appName, appBundle),
		}, orders, func(t *testing.T, e *env) { assertOneNight(t, e, 8*3600) })
	})
	t.Run("an evening in bed and two applications", func(t *testing.T) {
		sleepOrders(t, [][]string{
			bed("2026-02-03T21:30:00Z", "2026-02-03T23:20:00Z", "iPhone", "com.apple.health.P"),
			app(hkDeep, "2026-02-03T22:00:00Z", "2026-02-04T07:00:00Z", appName, appBundle),
			app(hkREM, "2026-02-03T23:30:00Z", "2026-02-04T07:00:00Z", "Aube", "aaa.aube"),
		}, orders, func(t *testing.T, e *env) { assertOneNight(t, e, 9*3600, 7*3600+1800) })
	})
	t.Run("a nap beside the night of a watch", func(t *testing.T) {
		sleepOrders(t, [][]string{
			slices.Concat(watchFile, bed("2026-02-04T13:50:00Z", "2026-02-04T14:45:00Z", "iPhone", "com.apple.health.P")),
			bed("2026-02-04T13:55:00Z", "2026-02-04T14:40:00Z", appName, appBundle),
			app(hkCore, "2026-02-04T14:00:00Z", "2026-02-04T14:30:00Z", appName, appBundle),
		}, orders, func(t *testing.T, e *env) { assertOneNight(t, e, watchAsleep+1800) })
	})
	// The watch stops at 01:00: it hides the first application, which hid the second one, whose hours the
	// watch does not have.
	t.Run("a hidden session hides nothing", func(t *testing.T) {
		sleepOrders(t, [][]string{
			app(hkCore, "2026-02-03T22:00:00Z", "2026-02-04T01:00:00Z", watchName, watchBundle),
			app(hkDeep, "2026-02-03T22:10:00Z", "2026-02-04T07:00:00Z", appName, appBundle),
			app(hkREM, "2026-02-04T00:40:00Z", "2026-02-04T07:00:00Z", "Aube", "aaa.aube"),
			app(hkREM, "2026-02-04T00:40:00Z", "2026-02-04T07:00:00Z", "Nuit", "zzz.nuit"),
		}, [][]int{{0, 1, 2}, {3, 1, 0}}, func(t *testing.T, e *env) { assertOneNight(t, e, 3*3600+6*3600+1200) })
	})
}

// A stage that names no source is not the watch's, whichever comes first.
func TestStageWithoutASourceBesideTheWatch(t *testing.T) {
	alone := line(map[string]any{"categoryType": "HKCategoryTypeIdentifierSleepAnalysis", "value": hkREM,
		"startDate": "2026-02-03T22:50:00Z", "endDate": "2026-02-04T06:50:00Z"})
	sleepOrders(t, [][]string{{bedNight}, watchFile, {alone}}, [][]int{{0, 1, 2}, {0, 2, 1}, {2, 1, 0}, {1, 2, 0}}, assertWatchNight)
}

// A device that is the only name of a source is not read back as a bundle.
func TestSourceKnownByItsDeviceAlone(t *testing.T) {
	stage := func(value int, start, end string) string {
		return line(map[string]any{"categoryType": "HKCategoryTypeIdentifierSleepAnalysis", "value": value,
			"startDate": start, "endDate": end, "device": "Strap 3"})
	}
	e := newEnv(t)
	e.reg.Register(applehealth.New())
	upload := func(lines ...string) {
		e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", lines...))
	}
	upload(bedEvening, stage(hkCore, "2026-02-03T21:35:00Z", "2026-02-03T22:10:00Z"))
	require.Equal(t, []string{"Strap 3"}, e.sleepMeta("stages_source"))
	// The watch's night empties the evening's time in bed: the strap gets a session of its own.
	upload(slices.Concat(watchFile, []string{stage(hkCore, "2026-02-03T22:30:00Z", "2026-02-04T06:50:00Z")})...)
	assert.Contains(t, e.sleepMeta("device"), "Strap 3")
	assert.NotContains(t, e.sleepMeta("sourceBundleId"), "Strap 3")
	assertWatchNight(t, e)
}

// Sealed rows stored before the column has_sleep say nothing about their sleep: they rank as they did, and
// a file of the night read again fills the column.
func TestHasSleepIsFilledWhenReadAgain(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(applehealth.New())
	files := [][]string{
		{sourcedSleep(hkInBed, "2026-02-03T22:40:00Z", "2026-02-04T07:00:00Z", "iPhone", "com.apple.health.P")},
		{sourcedSleep(hkInBed, "2026-02-03T22:45:00Z", "2026-02-04T06:55:00Z", appName, appBundle)},
		{sourcedSleep(hkDeep, "2026-02-03T22:50:00Z", "2026-02-04T06:50:00Z", appName, appBundle)},
	}
	for _, f := range files {
		e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", f...))
	}
	flags := func() (known, sleeps int) {
		require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT count(has_sleep), count(*) FILTER (WHERE has_sleep)
			FROM ohs_data.sleep_sessions WHERE tenant_id = $1 AND user_id = $2`, e.tenant, e.user).Scan(&known, &sleeps))
		return known, sleeps
	}
	for _, f := range files {
		e.exec(`UPDATE ohs_data.sleep_sessions SET has_sleep = NULL WHERE tenant_id = $1`, e.tenant)
		e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", f...))
		known, sleeps := flags()
		assert.Equal(t, 2, known)
		assert.Equal(t, 1, sleeps)
		assertOneNight(t, e, 8*3600)
	}
	// A night that does not say ranks as one that holds sleep, not after the empty ones.
	e.exec(`UPDATE ohs_data.sleep_sessions SET has_sleep = NULL WHERE tenant_id = $1 AND has_sleep`, e.tenant)
	assertOneNight(t, e, 8*3600)
}

// An application that writes sleep around the clock never ends its night: an upload reads and joins a few
// days of it, not its whole history, and no stage is stored twice.
func TestSleepAroundTheClock(t *testing.T) {
	const days = 20
	e := newEnv(t)
	e.reg.Register(applehealth.New())
	start := utc("2026-02-01T00:00:00Z")
	var files [][]string
	for d := range days {
		var f []string
		for h := 0; h < 24; h += 2 {
			at := start.Add(time.Duration(24*d+h) * time.Hour)
			f = append(f, sourcedSleep(hkCore, at.Format(time.RFC3339), at.Add(2*time.Hour).Format(time.RFC3339), appName, appBundle))
		}
		files = append(files, f)
	}
	for range 3 {
		for _, f := range files {
			e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", f...))
		}
		assert.Equal(t, 12*days, e.count("sleep_phases"))
		for _, n := range e.nights() {
			assert.LessOrEqual(t, n.end.Sub(n.start), 12*24*time.Hour)
		}
	}
	total := 0
	for _, n := range e.nights() {
		total += *n.total
	}
	assert.Equal(t, days*24*3600, total)
}

// The nights of the two clock changes: the hour that is skipped and the one that comes twice.
func TestNightAcrossAClockChange(t *testing.T) {
	for name, tc := range map[string]struct {
		times  [4]string // of the watch's three stages, in Paris
		asleep int
	}{
		"spring": {[4]string{"2026-03-28T23:00:00+01:00", "2026-03-29T01:30:00+01:00", "2026-03-29T03:30:00+02:00", "2026-03-29T07:00:00+02:00"}, 7 * 3600},
		"autumn": {[4]string{"2025-10-25T23:00:00+02:00", "2025-10-26T02:30:00+02:00", "2025-10-26T02:30:00+01:00", "2025-10-26T07:00:00+01:00"}, 9 * 3600},
	} {
		t.Run(name, func(t *testing.T) {
			stage := func(value int, start, end, name, bundle string) string {
				return line(map[string]any{"categoryType": "HKCategoryTypeIdentifierSleepAnalysis", "value": value, "startDate": start,
					"endDate": end, "metadata": map[string]any{"HKTimeZone": "Europe/Paris"}, "sourceName": name, "sourceBundleId": bundle})
			}
			at := tc.times
			sleepOrders(t, [][]string{
				{stage(hkInBed, at[0], at[3], "iPhone", "com.apple.health.P")},
				{stage(hkCore, at[0], at[1], watchName, watchBundle), stage(hkDeep, at[1], at[2], watchName, watchBundle),
					stage(hkREM, at[2], at[3], watchName, watchBundle)},
				{stage(hkCore, at[0], at[3], appName, appBundle)},
			}, [][]int{{0, 1, 2}, {2, 1, 0}}, func(t *testing.T, e *env) {
				total, deep := e.mergedSleep()
				assert.Equal(t, tc.asleep, total)
				assert.Equal(t, 3600, deep)
				assert.Contains(t, e.sleepMeta("timezone"), "Europe/Paris")
			})
		})
	}
}

// The nights of another provider are none of the job's business: they are left out where they start near, so
// they are not looked for in every chunk of the history.
func TestNightsOfAnotherProviderAreLeftOut(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(applehealth.New())
	e.process(e.upload(e.tenant, e.user, applehealth.Slug, "sleep_analysis", watchFile...))
	e.register("other", func(r connector.RawRecord) (model.MapResult, error) {
		from, to := utc("2026-02-03T23:00:00Z"), utc("2026-02-04T06:00:00Z")
		return model.MapResult{
			SleepSessions: []model.SleepSession{{Provider: "other", BedtimeStart: from, BedtimeEnd: to, ContentHash: "other-night"}},
			SleepPhases: []model.SleepPhase{{ParentContentHash: "other-night", Phase: model.SleepStageDeep, StartDate: from,
				EndDate: to, DurationS: int(to.Sub(from).Seconds())}},
		}, nil
	})
	e.process(e.upload(e.tenant, e.user, "other", "x", line(map[string]any{"a": 1})))
	require.Equal(t, 2, e.count("sleep_sessions"))

	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	from, to := utc("2026-02-03T22:00:00Z"), utc("2026-02-04T08:00:00Z")
	for _, provider := range []string{applehealth.Slug, "other"} {
		sc := scope{tenant: e.tenant, user: e.user, provider: provider}
		_, ids, err := phaseSpans(ctx, tx, sc, from, to, from.Add(-sleepReach), to.Add(sleepReach))
		require.NoError(t, err)
		require.Len(t, ids, 1, provider)
		var got string
		require.NoError(t, tx.QueryRow(ctx, `SELECT provider FROM ohs_data.sleep_sessions WHERE id = $1`, ids[0]).Scan(&got))
		assert.Equal(t, provider, got)
	}
}
