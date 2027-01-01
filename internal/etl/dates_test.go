// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/fitbit"
	"github.com/soma-intelligence/open-health-sync/connectors/intervalsicu"
	"github.com/soma-intelligence/open-health-sync/connectors/oura"
	"github.com/soma-intelligence/open-health-sync/connectors/polar"
	"github.com/soma-intelligence/open-health-sync/connectors/ultrahuman"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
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

// The background pass has no DateOnly flag to read: it knows a date by the row alone. For every
// connector that sends dates, it takes the samples the mapper flags and no other.
func TestSentByDateAgreesWithTheMappers(t *testing.T) {
	uh := func(dayStart string) string {
		return `{"date":"2026-05-10","body":{"data":{"metric_data":[
			{"type":"steps","object":{` + dayStart + `"total":9000,"values":[{"value":60,"timestamp":1778400000}]}},
			{"type":"avg_sleep_hrv","object":{"value":45}},{"type":"temperature_deviation","object":{"value":0.2,"unit":"celsius"}},
			{"type":"vo2_max","object":{"value":45}},{"type":"recovery_index","object":{"value":80}},
			{"type":"movement_index","object":{"value":70}},{"type":"metabolic_score","object":{"value":60}},
			{"type":"night_rhr","object":{"avg":57,"values":[]}}]}}}`
	}
	seen := map[string]map[string]bool{}
	fb := func(field, figures string) string {
		return `{"dataSource":{"platform":"FITBIT"},"` + field + `":{"date":{"year":2026,"month":5,"day":10},` + figures + `}}`
	}
	for name, c := range map[string]struct {
		conn     connector.Connector
		dataType string
		line     string
		dates    int
	}{
		"polar activity":            {polar.New(polar.Options{}), polar.DataTypeActivity, `{"start_time":"2026-05-10T00:00:00","steps":9000,"calories":2100,"active_calories":500,"distance_from_steps":7000}`, 4},
		"polar half hour offset":    {polar.New(polar.Options{}), polar.DataTypeActivity, `{"start_time":"2026-05-10T00:00:00+05:30","steps":9000}`, 1},
		"polar offset":              {polar.New(polar.Options{}), polar.DataTypeActivity, `{"start_time":"2026-05-10T00:00:00-07:00","steps":9000}`, 0},
		"polar recharge":            {polar.New(polar.Options{}), polar.DataTypeNightlyRecharge, `{"date":"2026-05-10","heart_rate_variability_avg":42,"breathing_rate_avg":14}`, 2},
		"fitbit resting heart rate": {fitbit.New(fitbit.Options{}), fitbit.DataTypeDailyRestingHR, `{"dailyRestingHeartRate":{"date":{"year":2026,"month":5,"day":10},"beatsPerMinute":"55"}}`, 1},
		"fitbit hrv":                {fitbit.New(fitbit.Options{}), fitbit.DataTypeDailyHRV, fb("dailyHeartRateVariability", `"averageHeartRateVariabilityMilliseconds":40`), 1},
		"fitbit hrv of HealthKit": {fitbit.New(fitbit.Options{}), fitbit.DataTypeDailyHRV,
			strings.Replace(fb("dailyHeartRateVariability", `"averageHeartRateVariabilityMilliseconds":40`), "FITBIT", "HEALTH_KIT", 1), 1},
		"fitbit spo2":        {fitbit.New(fitbit.Options{}), fitbit.DataTypeDailyOxygen, fb("dailyOxygenSaturation", `"averagePercentage":97`), 1},
		"fitbit breathing":   {fitbit.New(fitbit.Options{}), fitbit.DataTypeDailyRespiratory, fb("dailyRespiratoryRate", `"breathsPerMinute":14`), 1},
		"fitbit vo2 max":     {fitbit.New(fitbit.Options{}), fitbit.DataTypeDailyVO2Max, fb("dailyVo2Max", `"vo2Max":45`), 1},
		"fitbit temperature": {fitbit.New(fitbit.Options{}), fitbit.DataTypeSleepTemperature, fb("dailySleepTemperatureDerivations", `"nightlyTemperatureCelsius":34.5,"baselineTemperatureCelsius":34.2`), 2},
		"intervals.icu": {intervalsicu.New(intervalsicu.Options{}), intervalsicu.DataTypeWellness, `{"id":"2026-05-10","restingHR":55,"steps":9000,"weight":70,"hrv":40,"hrvSDNN":50,"sleepScore":80,
			"spO2":97,"respiration":14,"bodyFat":18,"vo2max":45,"systolic":120,"diastolic":75}`, 12},
		"oura spo2":                 {oura.New(oura.Options{}), oura.DataTypeDailySpO2, `{"id":"o1","day":"2026-05-10","spo2_percentage":{"average":97},"breathing_disturbance_index":3}`, 2},
		"oura stress":               {oura.New(oura.Options{}), oura.DataTypeDailyStress, `{"id":"o2","day":"2026-05-10","stress_high":600,"recovery_high":1200}`, 2},
		"oura activity":             {oura.New(oura.Options{}), oura.DataTypeDailyActivity, `{"id":"o3","day":"2026-05-10","timestamp":"","steps":9000,"active_calories":500,"total_calories":2100,"equivalent_walking_distance":7000,"high_activity_time":60,"medium_activity_time":600,"low_activity_time":6000,"sedentary_time":30000}`, 8},
		"oura activity, offset":     {oura.New(oura.Options{}), oura.DataTypeDailyActivity, `{"id":"o3","day":"2026-05-10","timestamp":"2026-05-10T04:00:00-07:00","steps":9000}`, 0},
		"oura activity, odd offset": {oura.New(oura.Options{}), oura.DataTypeDailyActivity, `{"id":"o3","day":"2026-05-10","timestamp":"2026-05-10T04:00:00+05:20","steps":9000}`, 0},
		"oura readiness":            {oura.New(oura.Options{}), oura.DataTypeDailyReadiness, `{"id":"o4","day":"2026-05-10","timestamp":null,"score":80,"temperature_deviation":0.1,"contributors":{"hrv_balance":70}}`, 3},
		"oura sleep score":          {oura.New(oura.Options{}), oura.DataTypeDailySleep, `{"id":"o5","day":"2026-05-10","timestamp":"","score":80}`, 1},
		"oura vo2 max":              {oura.New(oura.Options{}), oura.DataTypeVO2Max, `{"id":"o6","day":"2026-05-10","timestamp":"","vo2_max":45}`, 1},
		"ultrahuman":                {ultrahuman.New(ultrahuman.Options{}), ultrahuman.DataTypeMetrics, uh(""), 8},
		"ultrahuman offset":         {ultrahuman.New(ultrahuman.Options{}), ultrahuman.DataTypeMetrics, uh(`"day_start_timestamp":1778396400,`), 0},
	} {
		t.Run(name, func(t *testing.T) {
			var fields map[string]any
			require.NoError(t, json.Unmarshal([]byte(c.line), &fields))
			res, err := c.conn.Map(connector.RawRecord{Provider: c.conn.Slug(), DataType: c.dataType, UserID: "u", Fields: fields})
			require.NoError(t, err)
			require.NotEmpty(t, res.QuantitySamples)
			var dates int
			for _, s := range res.QuantitySamples {
				day, named := namedDate(s.ExternalID)
				whole := s.EndDate.Sub(s.StartDate) > 22*time.Hour
				assert.Equal(t, s.DateOnly, whole && named && sentByDate(s.Provider, s.QuantityType, s.Metadata), "%s %s", s.QuantityType, s.ExternalID)
				if s.DateOnly {
					dates++
					if seen[s.Provider] == nil {
						seen[s.Provider] = map[string]bool{}
					}
					seen[s.Provider][s.QuantityType] = true
					assert.Equal(t, time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC), day)
					md, err := json.Marshal(s.Metadata)
					require.NoError(t, err)
					assert.True(t, sentByDate(s.Provider, s.QuantityType, json.RawMessage(md)), "as an opened row holds it")
				}
			}
			assert.Equal(t, c.dates, dates)
		})
	}
	// Every type of dateOnlySources, which the pass reads by, is one a mapper sends so, and no other.
	for name, types := range dateOnlySources {
		assert.ElementsMatch(t, types, slices.Collect(maps.Keys(seen[name])), name)
	}
	assert.False(t, sentByDate("apple_health", model.QTStepCount, nil))
	assert.False(t, sentByDate("oura", model.QTRestingHeartRate, nil), "a figure of a night has its times")
	for _, id := range []string{"", "a1b2", "2026-13-40_step_count", "2026-05-101", "x2026-05-10"} {
		_, ok := namedDate(id)
		assert.False(t, ok, id)
	}
}
