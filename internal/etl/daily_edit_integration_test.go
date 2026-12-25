// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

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
