// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// A date without a zone keeps its clock times in the user's zone, on short
// and long days, and on a day that has no midnight. The mapper's sample is
// left as it was, so a second attempt starts from it.
func TestAnchorDates(t *testing.T) {
	for _, c := range []struct{ name, zone, date, start, end string }{
		{"no zone", "", "2026-05-10", "2026-05-10T00:00:00Z", "2026-05-10T23:59:59Z"},
		{"west", "America/Los_Angeles", "2026-05-10", "2026-05-10T00:00:00-07:00", "2026-05-10T23:59:59-07:00"},
		{"east", "Pacific/Kiritimati", "2026-05-10", "2026-05-10T00:00:00+14:00", "2026-05-10T23:59:59+14:00"},
		{"23 hours", "America/Los_Angeles", "2026-03-08", "2026-03-08T00:00:00-08:00", "2026-03-08T23:59:59-07:00"},
		{"25 hours", "America/Los_Angeles", "2026-11-01", "2026-11-01T00:00:00-07:00", "2026-11-01T23:59:59-08:00"},
		{"no midnight, west", "America/Santiago", "2026-09-06", "2026-09-06T01:00:00-03:00", "2026-09-06T23:59:59-03:00"},
		{"last hour twice", "America/Santiago", "2026-04-04", "2026-04-04T00:00:00-03:00", "2026-04-04T23:59:59-04:00"},
		{"next day has no midnight", "America/Santiago", "2026-09-05", "2026-09-05T00:00:00-04:00", "2026-09-05T23:59:59-04:00"},
		{"no midnight, east", "Asia/Beirut", "2026-03-29", "2026-03-29T01:00:00+03:00", "2026-03-29T23:59:59+03:00"},
	} {
		t.Run(c.name, func(t *testing.T) {
			day, err := time.Parse(time.DateOnly, c.date)
			require.NoError(t, err)
			sc := scope{provider: "polar"}
			if c.zone != "" {
				sc.zone, err = time.LoadLocation(c.zone)
				require.NoError(t, err)
			}
			in := []model.QuantitySample{{StartDate: day, EndDate: day.Add(24*time.Hour - time.Second), DateOnly: true, QuantityType: model.QTStepCount}}
			acc := &model.MapResult{QuantitySamples: in}
			anchorDates(sc, acc)
			got := acc.QuantitySamples[0]
			assert.Equal(t, c.start, got.StartDate.In(sc.location(nil)).Format(time.RFC3339))
			assert.Equal(t, c.end, got.EndDate.In(sc.location(nil)).Format(time.RFC3339))
			assert.True(t, day.Equal(in[0].StartDate), "the mapper's sample does not move")
			for k := range touchedDays(sc, acc) {
				assert.Equal(t, day, k.day)
			}
			cov := newCoverageBuilder(day)
			cov.zone = sc.zone
			cov.add(&model.MapResult{QuantitySamples: in})
			assert.Equal(t, map[time.Time]int{day: 1}, cov.counts[model.QTStepCount])
		})
	}
}

// A sample whose instant is known, or that names its own zone, does not move.
func TestAnchorDatesLeavesOtherSamples(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	day := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	acc := &model.MapResult{QuantitySamples: []model.QuantitySample{
		{StartDate: day},
		{StartDate: day, DateOnly: true, Metadata: map[string]any{MetadataTimezone: "Europe/Paris"}},
		{StartDate: day, DateOnly: true},
	}}
	anchorDates(scope{zone: la}, acc)
	assert.True(t, day.Equal(acc.QuantitySamples[0].StartDate))
	assert.True(t, day.Equal(acc.QuantitySamples[1].StartDate))
	assert.True(t, day.Add(7*time.Hour).Equal(acc.QuantitySamples[2].StartDate))
	assert.True(t, acc.QuantitySamples[2].EndDate.IsZero(), "a missing end stays missing")
}
