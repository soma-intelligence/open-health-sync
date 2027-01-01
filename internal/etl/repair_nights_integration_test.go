// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/applehealth"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
)

// withoutSources are the lines with no source on a stage. A time in bed keeps its own, as it did in 0.6.0.
func withoutSources(t *testing.T, lines []string) (out []string) {
	t.Helper()
	for _, l := range lines {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &rec))
		if rec["value"] != float64(hkInBed) {
			for _, k := range []string{"sourceName", "sourceBundleId", "device"} {
				delete(rec, k)
			}
		}
		out = append(out, line(rec))
	}
	return out
}

// storedBefore stores the lines of files as 0.6.0 did, without the source of any stage, and returns the jobs
// of files, which are in the raw store with their sources and not read again.
func (e *env) storedBefore(opts Options, files ...[]string) []queue.ETLJob {
	e.t.Helper()
	old := e.upload(e.tenant, e.user, applehealth.Slug, "", withoutSources(e.t, slices.Concat(files...))...)
	_, err := ProcessWith(context.Background(), e.pool, e.rs, old, opts)
	require.NoError(e.t, err)
	e.exec(`DELETE FROM ohs_sync.raw_objects WHERE key = $1`, old.Key)
	var jobs []queue.ETLJob
	for _, f := range files {
		jobs = append(jobs, e.upload(e.tenant, e.user, applehealth.Slug, "", f...))
	}
	return jobs
}

func appleEnv(t *testing.T) *env {
	e := newEnv(t)
	e.reg.Register(applehealth.New())
	return e
}

func (e *env) repairer(apply bool) *NightRepairer {
	return &NightRepairer{Pool: e.pool, Raw: e.rs, Vault: e.v, Lookup: e.reg.Get, Apply: apply}
}

func (e *env) repair(n *NightRepairer) (NightSummary, []NightReport) {
	e.t.Helper()
	var reps []NightReport
	then := n.OnNight
	n.OnNight = func(r NightReport) {
		reps = append(reps, r)
		if then != nil {
			then(r)
		}
	}
	sum, err := n.Run(context.Background())
	require.NoError(e.t, err)
	return sum, reps
}

func (e *env) sleepVersions() string {
	return e.rowVersions("sleep_sessions") + e.rowVersions("sleep_phases")
}

// A night of a watch and an application in one session counts twice. The preview says so and writes nothing;
// the repair gives the night a fresh upload of the same files gives; a second one finds nothing.
func TestRepairNights(t *testing.T) {
	for name, files := range map[string][][]string{
		"built from stages": {watchFile, appFile},
		"in a time in bed":  {{bedNight}, watchFile, appFile},
		"two times in bed":  {slices.Concat([]string{bedFirst, bedSecond}, watchFile), appFile},
		"one file":          {slices.Concat(watchFile, appFile)},
	} {
		for _, clear := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", sealed", true: ", clear"}[clear], func(t *testing.T) {
				fresh := appleEnv(t)
				for _, f := range files {
					fresh.process(fresh.upload(fresh.tenant, fresh.user, applehealth.Slug, "", f...))
				}

				e := appleEnv(t)
				opts := e.opts()
				if clear {
					opts = e.clearOpts()
				}
				jobs := e.storedBefore(opts, files...)
				total, _ := e.mergedSleep()
				require.Greater(t, total, watchAsleep, "the night counts twice")
				for _, j := range jobs {
					e.process(j)
				}
				again, _ := e.mergedSleep()
				require.Greater(t, again, watchAsleep, "reading the files again does not help")

				before := e.sleepVersions()
				sum, preview := e.repair(e.repairer(false))
				assert.Equal(t, before, e.sleepVersions(), "a preview writes nothing")
				assert.Equal(t, map[NightOutcome]int{NightRepaired: 1}, sum.Nights)

				sum, done := e.repair(e.repairer(true))
				assert.Equal(t, map[NightOutcome]int{NightRepaired: 1}, sum.Nights)
				assert.Equal(t, preview, done, "the preview said what the repair does")
				assertWatchNight(t, e)
				assert.Equal(t, fresh.nights(), e.nights())
				for _, key := range []string{"sourceName", metaStagesSource, metaStagesAdded} {
					assert.Equal(t, fresh.sleepMeta(key), e.sleepMeta(key), key)
				}

				after := e.sleepVersions()
				sum, _ = e.repair(e.repairer(true))
				assert.Empty(t, sum.Nights)
				for _, j := range jobs {
					e.process(j)
				}
				assert.Equal(t, after, e.sleepVersions(), "neither a second run nor the files change a repaired night")
			})
		}
	}
}

// A night whose raw files are not all there stays as it is and is reported, whichever part is gone: the row
// of the file, or the file alone.
func TestRepairNightsWithoutTheRawFile(t *testing.T) {
	for name, lose := range map[string]func(e *env, jobs []queue.ETLJob){
		"every row": func(e *env, jobs []queue.ETLJob) {
			e.exec(`DELETE FROM ohs_sync.raw_objects WHERE tenant_id = $1`, e.tenant)
		},
		"the watch's row": func(e *env, jobs []queue.ETLJob) {
			e.exec(`DELETE FROM ohs_sync.raw_objects WHERE key = $1`, jobs[0].Key)
		},
		"the application's file": func(e *env, jobs []queue.ETLJob) {
			require.NoError(e.t, e.rs.DeletePrefix(context.Background(), jobs[1].Key))
		},
		"a file that does not open": func(e *env, jobs []queue.ETLJob) {
			require.NoError(e.t, e.rs.DeletePrefix(context.Background(), jobs[1].Key))
			require.NoError(e.t, e.rs.Put(context.Background(), jobs[1].Key, strings.NewReader("\x1f\x8b broken")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := appleEnv(t)
			jobs := e.storedBefore(e.opts(), watchFile, appFile)
			lose(e, jobs)
			before := e.sleepVersions()
			sum, reps := e.repair(e.repairer(true))
			assert.Equal(t, map[NightOutcome]int{NightRawMissing: 1}, sum.Nights)
			require.Len(t, reps, 1)
			assert.Equal(t, 5, reps[0].Stages)
			assert.Positive(t, reps[0].Missing)
			assert.Equal(t, before, e.sleepVersions())
			assert.Equal(t, name == "the application's file", sum.FilesMissing == 1)
			assert.Equal(t, name == "a file that does not open", sum.FilesUnreadable == 1)
		})
	}
}

// Raw files that name no source give nothing to tell the two copies apart.
func TestRepairNightsWithoutASource(t *testing.T) {
	e := appleEnv(t)
	e.storedBefore(e.opts(), withoutSources(t, watchFile), withoutSources(t, appFile))
	before := e.sleepVersions()
	sum, _ := e.repair(e.repairer(true))
	assert.Equal(t, map[NightOutcome]int{NightNotSeparable: 1}, sum.Nights)
	assert.Equal(t, before, e.sleepVersions())
}

// A stage a file has and the store has not was deleted since: the repair does not bring it back.
func TestRepairNightsKeepsADeletedStageOut(t *testing.T) {
	e := appleEnv(t)
	e.storedBefore(e.opts(), watchFile, appFile[:1])
	e.upload(e.tenant, e.user, applehealth.Slug, "", appFile[1])
	sum, _ := e.repair(e.repairer(true))
	assert.Equal(t, map[NightOutcome]int{NightRepaired: 1}, sum.Nights)
	assert.Equal(t, 4, e.count("sleep_phases"))
	assertWatchNight(t, e)
}

// A night of one source, and one whose stages already say theirs, are no night stored twice.
func TestRepairNightsLeavesTheOthers(t *testing.T) {
	e := appleEnv(t)
	e.storedBefore(e.opts(), watchFile)
	before := e.sleepVersions()
	sum, _ := e.repair(e.repairer(true))
	assert.Empty(t, sum.Nights)
	assert.Equal(t, 1, sum.Users)
	assert.Equal(t, before, e.sleepVersions())
}

// laterNights are lines some days later.
func laterNights(t *testing.T, days int, lines []string) (out []string) {
	for _, l := range lines {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &rec))
		for _, k := range []string{"startDate", "endDate"} {
			at, err := time.Parse(time.RFC3339, rec[k].(string))
			require.NoError(t, err)
			rec[k] = at.AddDate(0, 0, days).Format(time.RFC3339)
		}
		out = append(out, line(rec))
	}
	return out
}

// A run that is cut, by its limit or by a stop, keeps the nights it did; the next one does the rest. A night
// an upload changes meanwhile is left for the next run. Another user is not touched when one is named.
func TestRepairNightsGoesOn(t *testing.T) {
	e := appleEnv(t)
	two := slices.Concat(watchFile, appFile)
	e.storedBefore(e.opts(), slices.Concat(two, laterNights(t, 3, two), laterNights(t, 6, two)))

	other := *e
	other.user = e.newUser(e.tenant)
	n := e.repairer(true)
	n.User = other.user
	sum, _ := e.repair(n)
	assert.Equal(t, NightSummary{Users: 1, Nights: map[NightOutcome]int{}}, sum)

	n = e.repairer(true)
	n.Limit = 1
	sum, _ = e.repair(n)
	assert.Equal(t, map[NightOutcome]int{NightRepaired: 1}, sum.Nights)

	ctx, stop := context.WithCancel(context.Background())
	n = e.repairer(true)
	n.OnNight = func(NightReport) { stop() }
	sum, err := n.Run(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, map[NightOutcome]int{NightRepaired: 1}, sum.Nights)

	e.storedBefore(e.opts(), laterNights(t, 9, two))
	n = e.repairer(true)
	changed := false
	n.OnNight = func(NightReport) {
		if !changed {
			changed = true
			e.exec(`DELETE FROM ohs_data.sleep_phases WHERE id = (SELECT max(id) FROM ohs_data.sleep_phases
				WHERE user_id = $1 AND start_date > '2026-02-12')`, e.user)
		}
	}
	sum, _ = e.repair(n)
	assert.Equal(t, map[NightOutcome]int{NightRepaired: 1, NightChanged: 1}, sum.Nights)
	sum, _ = e.repair(e.repairer(true))
	assert.Equal(t, map[NightOutcome]int{NightRepaired: 1}, sum.Nights)
	sum, _ = e.repair(e.repairer(true))
	assert.Empty(t, sum.Nights)
}

// The first stage of the night has the milliseconds of the SDK in the store, and a copy to the second, from an
// export, in the raw files: the copy that is written starts before the night did.
func TestRepairNightsFindsACopyToTheSecond(t *testing.T) {
	e := appleEnv(t)
	sdk := sourcedSleep(hkREM, "2026-02-03T22:40:00.500Z", "2026-02-04T07:05:00.500Z", appName, appBundle)
	e.storedBefore(e.opts(), watchFile, []string{sdk})
	e.upload(e.tenant, e.user, applehealth.Slug, "", sourcedSleep(hkREM, "2026-02-03T22:40:00Z", "2026-02-04T07:05:00Z", appName, ""))
	sum, _ := e.repair(e.repairer(true))
	assert.Equal(t, map[NightOutcome]int{NightRepaired: 1}, sum.Nights)
	assertWatchNight(t, e)
}

// Two times in bed that share half an hour, each with the stages of one application: no session counts a
// minute twice, the two together do.
func TestRepairNightsAcrossTwoTimesInBed(t *testing.T) {
	e := appleEnv(t)
	e.storedBefore(e.opts(), []string{
		sourcedSleep(hkInBed, "2026-02-03T22:30:00Z", "2026-02-04T02:00:00Z", "iPhone", "com.apple.health.P"),
		sourcedSleep(hkInBed, "2026-02-04T01:30:00Z", "2026-02-04T07:10:00Z", "iPhone", "com.apple.health.P"),
		sourcedSleep(hkCore, "2026-02-03T22:45:00Z", "2026-02-04T01:50:00Z", watchName, watchBundle),
		sourcedSleep(hkREM, "2026-02-04T01:40:00Z", "2026-02-04T07:05:00Z", appName, appBundle),
	})
	sum, _ := e.repair(e.repairer(true))
	assert.Equal(t, map[NightOutcome]int{NightRepaired: 1}, sum.Nights)
	sum, _ = e.repair(e.repairer(true))
	assert.Empty(t, sum.Nights)
}

// A night that cannot be written does not keep the later ones of the user from their repair.
func TestRepairNightsGoesPastAFailure(t *testing.T) {
	e := appleEnv(t)
	two := slices.Concat(watchFile, appFile)
	e.storedBefore(e.opts(), slices.Concat(two, laterNights(t, 3, two)))
	e.exec(`CREATE FUNCTION pg_temp_refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.bedtime_start < '2026-02-05' THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$`)
	e.exec(`CREATE TRIGGER refuse BEFORE INSERT ON ohs_data.sleep_sessions FOR EACH ROW EXECUTE FUNCTION pg_temp_refuse()`)
	sum, err := e.repairer(true).Run(context.Background())
	require.ErrorContains(t, err, "refused")
	assert.Equal(t, map[NightOutcome]int{NightRepaired: 1}, sum.Nights)
}
