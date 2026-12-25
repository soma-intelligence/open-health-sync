// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/applehealth"
	"github.com/soma-intelligence/open-health-sync/internal/api/read"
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
