// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api"
	"github.com/soma-intelligence/open-health-sync/internal/twin"
)

type twinValue struct {
	Date   string    `json:"date"`
	At     time.Time `json:"at"`
	Median float64   `json:"median"`
	Low50  float64   `json:"low_50"`
	High50 float64   `json:"high_50"`
	Low90  float64   `json:"low_90"`
	High90 float64   `json:"high_90"`
}

type twinLeftOut struct{ Metric, Reason string }

type twinDailyJSON struct {
	Model   string `json:"model"`
	TZ      string `json:"tz"`
	LastDay string `json:"last_day"`
	Metrics []struct {
		Metric   string      `json:"metric"`
		Unit     string      `json:"unit"`
		DaysSeen int         `json:"days_seen"`
		SoFar    *struct{}   `json:"so_far"`
		Days     []twinValue `json:"days"`
	} `json:"metrics"`
	LeftOut []twinLeftOut `json:"left_out"`
}

type twinGlucoseJSON struct {
	LastReading *time.Time  `json:"last_reading"`
	Steps       []twinValue `json:"steps"`
	Meal        *struct {
		At     time.Time   `json:"at"`
		CarbsG float64     `json:"carbs_g"`
		Steps  []twinValue `json:"steps"`
	} `json:"meal"`
	LeftOut []twinLeftOut `json:"left_out"`
}

type twinScoreJSON struct {
	Metric         string  `json:"metric"`
	Ahead          string  `json:"ahead"`
	Forecasts      int     `json:"forecasts"`
	MeanError      float64 `json:"mean_error"`
	LastValueError float64 `json:"last_value_error"`
	Within90       float64 `json:"within_90"`
}

func twinOn(d *api.Deps) { d.Twin = true }

// twinDays gives the user n days of steps, resting heart rate and sleep that
// ended yesterday in loc, and a today with a night like the others and wild steps.
func (e *env) twinDays(tn, u uuid.UUID, n int, loc *time.Location) {
	e.t.Helper()
	now := time.Now().In(loc)
	for back := n; back >= 0; back-- {
		day := time.Date(now.Year(), now.Month(), now.Day()-back, 0, 0, 0, 0, loc)
		wave := math.Sin(float64(back))
		steps, resting := int(9000+2500*wave), 58+2*wave
		if back == 0 {
			steps = 70000
		}
		e.exec(`INSERT INTO ohs_data.daily_summaries
			(tenant_id, user_id, provider, summary_date, step_count, resting_hr, content_hash)
			VALUES ($1, $2, 'fitbit', $3, $4, $5, gen_random_uuid()::text)`, tn, u, day.Format(time.DateOnly), steps, resting)
		wake := day.Add(7 * time.Hour)
		e.exec(`INSERT INTO ohs_data.sleep_sessions
			(tenant_id, user_id, provider, source_slug, bedtime_start, bedtime_end, total_sleep_seconds, awake_seconds, content_hash)
			VALUES ($1, $2, 'fitbit', 'fitbit', $3, $4, $5, 2400, gen_random_uuid()::text)`,
			tn, u, wake.Add(-8*time.Hour), wake, int(25800+1800*wave))
	}
}

func served(t *testing.T) (names []string, refused int) {
	t.Helper()
	m, err := twin.Daily()
	require.NoError(t, err)
	for _, x := range m.Metrics() {
		if x.Served {
			names = append(names, x.Name)
		} else {
			refused++
		}
	}
	return names, refused
}

func TestTwinDaily(t *testing.T) {
	e := newEnv(t, twinOn)
	u := e.user(e.tenantA, "twin-1")
	loc, err := time.LoadLocation("Asia/Tokyo")
	require.NoError(t, err)
	e.exec(`UPDATE ohs_core.end_users SET timezone = 'Asia/Tokyo', timezone_source = 'explicit' WHERE id = $1`, u)
	e.twinDays(e.tenantA, u, 60, loc)
	path := "/v1/users/" + u.String() + "/twin/daily"

	r := e.do("GET", path, e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	var got twinDailyJSON
	r.json(t, &got)
	assert.Equal(t, "Asia/Tokyo", got.TZ, "the user's own zone")
	now := time.Now().In(loc)
	assert.Equal(t, now.AddDate(0, 0, -1).Format(time.DateOnly), got.LastDay)

	names, _ := served(t)
	require.Contains(t, names, "step_count")
	require.Contains(t, names, "sleep_minutes")
	seeded := map[string]bool{"resting_heart_rate": true, "sleep_minutes": true, "awake_minutes": true, "sleep_midpoint": true, "step_count": true}
	var want []string
	for _, n := range names {
		if seeded[n] {
			want = append(want, n)
		}
	}
	var have []string
	for _, m := range got.Metrics {
		have = append(have, m.Metric)
		assert.Equal(t, 56, m.DaysSeen, m.Metric)
		require.Len(t, m.Days, twin.DailyHorizon)
		first := now.AddDate(0, 0, 1) // last night is on record
		if m.Metric == "step_count" {
			first = now
			assert.Nil(t, m.SoFar, "the hours are not on record")
		}
		assert.Equal(t, first.Format(time.DateOnly), m.Days[0].Date, m.Metric)
		for _, d := range m.Days {
			assert.True(t, d.Low90 <= d.Low50 && d.Low50 <= d.Median && d.Median <= d.High50 && d.High50 <= d.High90, "%s %+v", m.Metric, d)
		}
		switch m.Metric { // today's wild steps are not read
		case "resting_heart_rate":
			assert.InDelta(t, 58, m.Days[0].Median, 4)
		case "sleep_minutes":
			assert.InDelta(t, 430, m.Days[0].Median, 30)
		case "step_count":
			assert.InDelta(t, 9000, m.Days[0].Median, 4000)
		case "sleep_midpoint":
			assert.InDelta(t, 3, m.Days[0].Median, 0.5, "23:00 to 07:00 in Tokyo")
		}
	}
	assert.Equal(t, want, have)
	assert.Len(t, got.LeftOut, twin.NumDaily-len(want))

	// A zone in the request wins, a wrong one is refused.
	r = e.do("GET", path+"?tz=Europe/Paris", e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code)
	r.json(t, &got)
	assert.Equal(t, "Europe/Paris", got.TZ)
	assert.Equal(t, http.StatusBadRequest, e.do("GET", path+"?tz=Mars", e.keyA, nil).code)

	// Another tenant sees no user, and a user without data gets no forecast.
	assert.Equal(t, http.StatusNotFound, e.do("GET", path, e.keyB, nil).code)
	empty := e.user(e.tenantA, "twin-empty")
	r = e.do("GET", "/v1/users/"+empty.String()+"/twin/daily", e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code)
	r.json(t, &got)
	assert.Empty(t, got.Metrics)
	assert.Len(t, got.LeftOut, twin.NumDaily)

	// Deleted data is gone from the next forecast: nothing was kept.
	e.exec(`DELETE FROM ohs_data.daily_summaries WHERE user_id = $1`, u)
	r = e.do("GET", path, e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code)
	assert.NotContains(t, string(r.body), `"metric":"step_count","unit"`)
	assert.Contains(t, string(r.body), `"metric":"sleep_minutes","unit"`)
}

func (e *env) glucose(tn, u uuid.UUID, last time.Time, n int) {
	e.t.Helper()
	e.exec(`INSERT INTO ohs_data.quantity_samples
		(tenant_id, user_id, provider, source_slug, source_name, quantity_type, value, unit, start_date, content_hash)
		SELECT $1, $2, 'dexcom', 'dexcom', 'dexcom', 'blood_glucose', 105 + 12 * sin(g / 20.0), 'mg/dL',
			$3::timestamptz - make_interval(mins => 5 * g), gen_random_uuid()::text
		FROM generate_series(0, $4::int - 1) g`, tn, u, last, n)
}

func TestTwinGlucose(t *testing.T) {
	e := newEnv(t, twinOn)
	u := e.user(e.tenantA, "twin-cgm")
	path := "/v1/users/" + u.String() + "/twin/glucose"
	get := func(query ...string) (out twinGlucoseJSON) {
		t.Helper()
		r := e.do("GET", path+strings.Join(query, ""), e.keyA, nil)
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		r.json(t, &out)
		return out
	}
	m, err := twin.Glucose()
	require.NoError(t, err)
	if !m.Metric().Served {
		assert.Equal(t, []twinLeftOut{{"blood_glucose", "not_accurate_enough"}}, get().LeftOut)
		return
	}
	assert.Equal(t, []twinLeftOut{{"blood_glucose", "not_enough_data"}}, get().LeftOut)

	last := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	e.glucose(e.tenantA, u, last, 600)
	got := get()
	require.Len(t, got.Steps, twin.GlucoseHorizon)
	require.NotNil(t, got.LastReading)
	assert.True(t, last.Equal(*got.LastReading))
	assert.True(t, last.Add(5*time.Minute).Equal(got.Steps[0].At))
	assert.InDelta(t, 105, got.Steps[0].Median, 8)
	assert.Empty(t, got.LeftOut)
	assert.Equal(t, http.StatusNotFound, e.do("GET", path, e.keyB, nil).code)

	// The same forecast with a meal in half an hour: 40 minutes after the last reading.
	assert.Nil(t, got.Meal)
	if m.MealScenario().Served {
		with := get("?meal_carbs=60&meal_in=30")
		require.NotNil(t, with.Meal)
		assert.InDelta(t, 60, with.Meal.CarbsG, 0)
		assert.WithinDuration(t, time.Now().Add(30*time.Minute), with.Meal.At, time.Minute)
		require.Len(t, with.Meal.Steps, twin.GlucoseHorizon)
		for h, s := range with.Meal.Steps {
			assert.True(t, s.At.Equal(with.Steps[h].At))
			if h < 7 {
				assert.Equal(t, with.Steps[h], s, "nothing moves before the meal")
			}
		}
		assert.Greater(t, with.Meal.Steps[17].Median, with.Steps[17].Median+5, "50 minutes after 60 g")
		late := get("?meal_carbs=60&meal_in=120")
		assert.Nil(t, late.Meal)
		assert.Equal(t, []twinLeftOut{{"meal_scenario", "too_late"}}, late.LeftOut)
		assert.Len(t, late.Steps, twin.GlucoseHorizon)
	} else {
		with := get("?meal_carbs=60&meal_in=30")
		assert.Nil(t, with.Meal)
		assert.Equal(t, []twinLeftOut{{"meal_scenario", "not_accurate_enough"}}, with.LeftOut)
		assert.Len(t, with.Steps, twin.GlucoseHorizon, "the forecast without the meal stays")
	}
	for _, bad := range []string{"meal_carbs=0", "meal_carbs=151", "meal_carbs=NaN", "meal_carbs=x", "meal_in=5", "meal_carbs=50&meal_in=121", "meal_carbs=50&meal_in=1.5"} {
		assert.Equal(t, http.StatusBadRequest, e.do("GET", path+"?"+bad, e.keyA, nil).code, bad)
	}

	// A prescription for insulin in the health record is enough to refuse.
	e.exec(`INSERT INTO ohs_data.clinical_records (tenant_id, user_id, provider, resource_type, external_id, resource)
		SELECT $1, $2, 'smart_fhir', 'MedicationRequest', 'MedicationRequest/' || n, jsonb_build_object('medicationCodeableConcept', jsonb_build_object('text', n))
		FROM unnest(ARRAY['Metformin 500 MG', 'Insulin lispro 100 UNT/ML']) n`, e.tenantA, u)
	assert.Equal(t, []twinLeftOut{{"blood_glucose", "insulin"}}, get().LeftOut)
	e.exec(`DELETE FROM ohs_data.clinical_records WHERE external_id LIKE '%Insulin%'`)
	assert.Empty(t, get().LeftOut, "metformin is no insulin")

	// Two hours after the last reading, the whole forecast would be over.
	// Written again and not moved: a row cannot leave its weekly chunk.
	e.exec(`DELETE FROM ohs_data.quantity_samples WHERE user_id = $1`, u)
	e.glucose(e.tenantA, u, last.Add(-2*time.Hour), 600)
	got = get()
	assert.Empty(t, got.Steps)
	assert.Equal(t, []twinLeftOut{{"blood_glucose", "stale"}}, got.LeftOut)

	// One insulin record, however old, and there is no forecast.
	e.exec(`INSERT INTO ohs_data.quantity_samples
		(tenant_id, user_id, provider, quantity_type, value, unit, start_date, content_hash)
		VALUES ($1, $2, 'apple_health', 'insulin_delivery', 2, 'IU', now() - interval '300 days', 'insulin')`, e.tenantA, u)
	assert.Equal(t, []twinLeftOut{{"blood_glucose", "insulin"}}, get().LeftOut)
}

func TestTwinAccuracy(t *testing.T) {
	e := newEnv(t, twinOn)
	u := e.user(e.tenantA, "twin-accuracy")
	e.twinDays(e.tenantA, u, 60, time.UTC)
	e.glucose(e.tenantA, u, time.Now().UTC(), 600)
	r := e.do("GET", "/v1/users/"+u.String()+"/twin/accuracy", e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	var got struct{ Daily, Glucose []twinScoreJSON }
	r.json(t, &got)
	names, _ := served(t)
	if len(names) > 0 {
		require.NotEmpty(t, got.Daily)
		assert.Equal(t, "P1D", got.Daily[0].Ahead)
	}
	for _, s := range append(got.Daily, got.Glucose...) {
		assert.Positive(t, s.Forecasts, s.Metric)
		assert.True(t, s.Within90 >= 0 && s.Within90 <= 1, s.Metric)
	}
	m, err := twin.Glucose()
	require.NoError(t, err)
	if m.Metric().Served {
		require.Len(t, got.Glucose, 3)
		assert.Equal(t, "PT30M", got.Glucose[0].Ahead)
	}
}

func TestTwinOff(t *testing.T) {
	e := newEnv(t)
	u := e.user(e.tenantA, "twin-off")
	for _, p := range []string{"daily", "glucose", "accuracy"} {
		r := e.do("GET", "/v1/users/"+u.String()+"/twin/"+p, e.keyA, nil)
		assert.Equal(t, http.StatusNotFound, r.code)
		assert.Contains(t, string(r.body), "OHS_TWIN")
	}
}
