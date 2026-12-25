// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// stepsAt is a Replaceable record of steps of src in UTC, known by its source and start.
func stepsAt(src, from, to string, v float64) model.QuantitySample {
	at := func(s string) time.Time {
		t, err := time.ParseInLocation("2006-01-02 15:04", s, time.UTC)
		if err != nil {
			panic(err)
		}
		return t
	}
	return model.QuantitySample{Provider: "dev", QuantityType: model.QTStepCount, Value: v, Unit: "count", StartDate: at(from), EndDate: at(to),
		SourceName: src, Metadata: map[string]any{MetadataTimezone: "UTC"}, ContentHash: src + from, Replaceable: true}
}

// A record edited at its source ends where the new copy says: the days are those of a fresh import.
func TestDerivedDayFollowsAnEditedEnd(t *testing.T) {
	watch := func(from, to string, v float64) model.QuantitySample { return stepsAt("Apple Watch", from, to, v) }
	for name, c := range map[string]struct {
		before, after, phone model.QuantitySample
		want                 []daySteps
	}{
		"longer": {watch("2026-05-10 10:00", "2026-05-10 10:30", 500), watch("2026-05-10 10:00", "2026-05-10 11:00", 900),
			stepsAt("iPhone", "2026-05-10 10:40", "2026-05-10 10:50", 100), []daySteps{{"2026-05-10", 900}}},
		"shorter": {watch("2026-05-10 10:00", "2026-05-10 11:00", 900), watch("2026-05-10 10:00", "2026-05-10 10:30", 500),
			stepsAt("iPhone", "2026-05-10 10:40", "2026-05-10 10:50", 100), []daySteps{{"2026-05-10", 600}}},
		"only the end, later": {watch("2026-05-10 10:00", "2026-05-10 10:30", 500), watch("2026-05-10 10:00", "2026-05-10 11:00", 500),
			stepsAt("iPhone", "2026-05-10 10:40", "2026-05-10 10:50", 100), []daySteps{{"2026-05-10", 500}}},
		"only the end, earlier": {watch("2026-05-10 10:00", "2026-05-10 11:00", 500), watch("2026-05-10 10:00", "2026-05-10 10:30", 500),
			stepsAt("iPhone", "2026-05-10 10:40", "2026-05-10 10:50", 100), []daySteps{{"2026-05-10", 600}}},
		"past midnight": {watch("2026-05-10 23:30", "2026-05-10 23:45", 500), watch("2026-05-10 23:30", "2026-05-11 00:30", 500),
			stepsAt("iPhone", "2026-05-11 00:10", "2026-05-11 00:20", 100), []daySteps{{"2026-05-10", 500}}},
		"back before midnight": {watch("2026-05-10 23:30", "2026-05-11 00:30", 500), watch("2026-05-10 23:30", "2026-05-10 23:45", 500),
			stepsAt("iPhone", "2026-05-11 00:10", "2026-05-11 00:20", 100), []daySteps{{"2026-05-10", 500}, {"2026-05-11", 100}}},
	} {
		t.Run(name, func(t *testing.T) {
			eachMode(t, func(t *testing.T, e *env) {
				fresh := e.newUser(e.tenant)
				write := func(recs ...model.QuantitySample) *model.MapResult {
					return &model.MapResult{QuantitySamples: recs}
				}
				for _, acc := range []*model.MapResult{write(c.before, c.phone), write(c.after)} {
					e.writeMode(e.user, acc)
					e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
				}
				assert.Equal(t, c.want, e.dailySteps("dev"))
				acc := write(c.after, c.phone)
				e.writeMode(fresh, acc)
				e.deriveWith(fresh, deriveDailySummaries, touchedDays(e.modeScope(fresh), acc))
				assert.Equal(t, e.summaries(fresh), e.summaries(e.user))
				n := e.writeMode(e.user, write(c.after))
				assert.Zero(t, n[tQuantity].Written, "the same copy again changes nothing")
			})
		})
	}
}

// waitForLock waits until a session is held up by an advisory lock.
func (e *env) waitForLock() {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		return e.stored(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`) > 0
	}, 20*time.Second, 10*time.Millisecond)
}

// An upload read the order of sources before the user changed it, and commits the first records of a month
// after the pass started: the pass waits for it before it looks for what there is to do.
func TestRestateDaysWaitsForAnUpload(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	acc := &model.MapResult{QuantitySamples: []model.QuantitySample{
		stepsAt("garmin", "2026-05-10 10:00", "2026-05-10 11:00", 400), stepsAt("xiaomi", "2026-05-10 10:00", "2026-05-10 11:00", 460)}}
	for i := range acc.QuantitySamples {
		acc.QuantitySamples[i].SourceSlug = acc.QuantitySamples[i].SourceName
	}
	upload, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = upload.Rollback(ctx) }()
	sc := e.modeScope(e.user)
	_, err = NewWriter(WriterConfig{}).WriteAccumulated(ctx, upload, sc, acc)
	require.NoError(t, err)
	_, _, err = deriveDailySummaries(ctx, upload, sc, touchedDays(sc, acc))
	require.NoError(t, err)

	require.NoError(t, fusion.SavePriorities(ctx, e.pool, e.tenant, e.user, fusion.Priorities{fusion.GroupActivity: {"xiaomi", "garmin"}}))
	done := make(chan error, 1)
	go func() {
		_, err := e.restater().pass(context.Background(), []restateStep{{"days", restateDays}})
		done <- err
	}()
	time.Sleep(300 * time.Millisecond) // long enough for a pass that waits for nothing
	require.NoError(t, upload.Commit(ctx))
	require.NoError(t, <-done)
	assert.Equal(t, []daySteps{{"2026-05-10", 460}}, e.dailySteps("dev"))
}

// An upload that comes during a part of the days waits for it, and both count.
func TestRestateDaysBesideAnUpload(t *testing.T) {
	e := newEnv(t)
	e.register("apple_health", quantityMap)
	e.process(e.upload(e.tenant, e.user, "apple_health", "step_count",
		stepsBetween("2026-05-10T10:00:00Z", "2026-05-10T11:00:00Z", 400, "iPhone", "UTC")))
	job := e.upload(e.tenant, e.user, "apple_health", "step_count",
		stepsBetween("2026-05-10T10:30:00Z", "2026-05-10T10:40:00Z", 50, "Apple Watch", "UTC"),
		stepsBetween("2026-05-10T15:00:00Z", "2026-05-10T15:10:00Z", 7, "iPhone", "UTC"))
	done := make(chan error, 1)
	steps := []restateStep{{"days", func(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
		next, err := restateDays(ctx, tx, sc, after)
		if after == "" {
			go func() {
				_, err := ProcessWith(context.Background(), e.pool, e.rs, job, e.opts())
				done <- err
			}()
			e.waitForLock()
		}
		return next, err
	}}}
	n, err := e.restater().pass(context.Background(), steps)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.NoError(t, <-done)
	assert.Equal(t, []daySteps{{"2026-05-10", 57}}, e.dailySteps("apple_health"))
}

// Retention cuts the samples at an hour and the summaries at a day. The pass leaves the days alone whose
// samples can be cut, also when a day it derives has a record that overlaps theirs.
func TestRestateDaysLeavesWhatRetentionCuts(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		acc := &model.MapResult{QuantitySamples: []model.QuantitySample{
			stepsAt("iPhone", "2026-06-01 09:00", "2026-06-01 09:10", 300), stepsAt("iPhone", "2026-06-01 15:00", "2026-06-01 15:10", 20),
			stepsAt("iPhone", "2026-06-03 08:00", "2026-06-03 08:10", 30), stepsAt("iPhone", "2026-06-03 23:50", "2026-06-04 00:10", 60),
			stepsAt("iPhone", "2026-06-04 09:00", "2026-06-04 09:10", 40)}}
		e.writeMode(e.user, acc)
		e.deriveWith(e.user, deriveDailySummaries, touchedDays(e.modeScope(e.user), acc))
		// Written without a derivation, so the 3rd and the 4th are both stale.
		e.writeMode(e.user, &model.MapResult{QuantitySamples: []model.QuantitySample{stepsAt("Apple Watch", "2026-06-04 00:05", "2026-06-04 00:15", 5)}})
		e.exec(`DELETE FROM ohs_data.quantity_samples WHERE user_id = $1 AND start_date < '2026-06-01 12:00Z'`, e.user)

		r := e.restater()
		r.now = func() time.Time { return time.Date(2026, 6, 11, 12, 30, 0, 0, time.UTC) }
		days := 10
		r.RetentionDays = func() int { return days }
		steps := []restateStep{{"days", restateDays}}
		_, err := r.pass(context.Background(), steps)
		require.NoError(t, err)
		assert.Equal(t, []daySteps{{"2026-06-01", 320}, {"2026-06-03", 90}, {"2026-06-04", 45}}, e.dailySteps("dev"))

		days = 0 // everything is kept
		e.exec(`DELETE FROM ohs_sync.restates`)
		_, err = r.pass(context.Background(), steps)
		require.NoError(t, err)
		assert.Equal(t, []daySteps{{"2026-06-01", 20}, {"2026-06-03", 30}, {"2026-06-04", 45}}, e.dailySteps("dev"))
	})
}

// The event names every day whose figures changed, also one the upload has no record of.
func TestWebhooks_NameTheDayBesideTheUpload(t *testing.T) {
	e := newEnv(t)
	e.register("apple_health", quantityMap)
	e.process(e.upload(e.tenant, e.user, "apple_health", "step_count",
		stepsBetween("2026-05-10T00:05:00Z", "2026-05-10T00:15:00Z", 90, "iPhone", "UTC"),
		stepsBetween("2026-05-10T09:00:00Z", "2026-05-10T09:10:00Z", 40, "iPhone", "UTC")))
	e.webhookEndpoint(e.tenant)
	job := e.upload(e.tenant, e.user, "apple_health", "step_count",
		stepsBetween("2026-05-09T23:50:00Z", "2026-05-10T00:10:00Z", 100, "Apple Watch", "UTC"))
	e.process(job)
	require.Equal(t, []daySteps{{"2026-05-09", 100}, {"2026-05-10", 40}}, e.dailySteps("apple_health"))
	evs := e.webhookEvents(e.tenant)
	require.Len(t, evs, 1)
	data := evs[0]["data"].(map[string]any)
	assert.Equal(t, "2026-05-09", data["first_day"])
	assert.Equal(t, "2026-05-10", data["last_day"])
	assert.Equal(t, []any{model.QTStepCount}, data["types"])

	// A day that keeps its figures is not named: the watch already had these minutes.
	e.process(e.upload(e.tenant, e.user, "apple_health", "step_count",
		stepsBetween("2026-05-09T23:55:00Z", "2026-05-10T00:05:00Z", 70, "iPhone", "UTC")))
	evs = e.webhookEvents(e.tenant)
	require.Len(t, evs, 2)
	assert.ElementsMatch(t, []any{"2026-05-09", "2026-05-10"},
		[]any{evs[0]["data"].(map[string]any)["last_day"], evs[1]["data"].(map[string]any)["last_day"]})
}
