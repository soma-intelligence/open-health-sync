// SPDX-License-Identifier: AGPL-3.0-only

package consent

import (
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

func TestOf(t *testing.T) {
	cases := map[string]string{
		"step_count":                   Activity,
		"active_energy_burned":         Activity,
		"running_power":                Activity,
		"apple_exercise_time":          Activity,
		"heart_rate":                   Heart,
		"hrv_rmssd":                    Heart,
		"readiness_hrv_balance":        Heart,
		"resting_heart_rate":           Heart,
		"ecg_classification":           ECG,
		"blood_pressure_systolic":      BloodPressure,
		"blood_glucose":                Glucose,
		"insulin_delivery":             Glucose,
		"oxygen_saturation":            Respiratory,
		"vo2_max":                      Respiratory,
		"body_mass":                    Body,
		"height":                       Body,
		"body_temperature":             Body,
		"sleep_analysis":               Sleep,
		"dietary_energy_consumed":      Nutrition,
		"menstrual_flow":               Reproductive,
		"basal_body_temperature":       Reproductive,
		"mindful_session":              Mental,
		"menstrual_period":             Reproductive,
		"ovulation_test_result":        Reproductive,
		"cervical_mucus_quality":       Reproductive,
		"sexual_activity":              Reproductive,
		"body_temperature_deviation":   Body,
		"skin_temperature":             Body,
		"moderate_activity_time":       Activity,
		"vigorous_activity_time":       Activity,
		"light_activity_time":          Activity,
		"sedentary_time":               Activity,
		"mood":                         Mental,
		"environmental_audio_exposure": Other,
		"HEART_RATE":                   Heart,
		"reported_feeling":             Mental,
		"reported_mood":                Mental,
		"reported_stress":              Mental,
		"reported_energy":              Mental,
		"reported_sleep_quality":       Sleep,
		"reported_muscle_soreness":     Activity,
		"reported_exertion":            Activity,
		"reported_pain":                Other,
		"lab:loinc:2345-7":             Labs,
		"lab:local:glucose":            Labs,
		"lab:loinc:8867-4":             Labs,
	}
	// The Apple Health biomarkers, each with the category of the spec.
	for name, want := range map[string]string{
		"atrial_fibrillation_burden":            Heart,
		"heart_rate_recovery_one_minute":        Heart,
		"peripheral_perfusion_index":            Respiratory,
		"apple_sleeping_breathing_disturbances": Respiratory,
		"apple_walking_steadiness":              Activity,
		"walking_asymmetry_percentage":          Activity,
		"walking_double_support_percentage":     Activity,
		"walking_step_length":                   Activity,
		"six_minute_walk_test_distance":         Activity,
		"stair_ascent_speed":                    Activity,
		"stair_descent_speed":                   Activity,
		"time_in_daylight":                      Activity,
		"cycling_cadence":                       Activity,
		"cycling_speed":                         Activity,
		"cycling_functional_threshold_power":    Activity,
		"cross_country_skiing_speed":            Activity,
		"paddle_sports_speed":                   Activity,
		"rowing_speed":                          Activity,
		"distance_cross_country_skiing":         Activity,
		"distance_paddle_sports":                Activity,
		"distance_rowing":                       Activity,
		"distance_skating_sports":               Activity,
		"swimming_stroke_count":                 Activity,
		"workout_effort_score":                  Activity,
		"estimated_workout_effort_score":        Activity,
		"step_cadence":                          Activity,
		"exercise_power":                        Activity,
		"exercise_speed":                        Activity,
		"elevation_gain":                        Activity,
	} {
		cases[name] = want
	}
	// The device scores: a stress level is Mental, the breathing index Respiratory.
	// The other scores stay under Other, listed in filedUnderOther.
	for name, want := range map[string]string{
		"garmin_stress_level":         Mental,
		"xiaomi_stress_level":         Mental,
		"breathing_disturbance_index": Respiratory,
	} {
		cases[name] = want
	}
	// The Apple Health categories of the iOS 27 SDK.
	for name, want := range map[string]string{
		"apple_walking_steadiness_event": Activity,
		"sleep_apnea_event":              Sleep,
		"hypertension_event":             BloodPressure,
		"headphone_audio_exposure_event": Other,
		"pregnancy":                      Reproductive,
		"lactation":                      Reproductive,
		"contraceptive":                  Reproductive,
		"bleeding_during_pregnancy":      Reproductive,
		"bleeding_after_pregnancy":       Reproductive,
		"bleeding_after_menopause":       Reproductive,
		"menopausal_state":               Reproductive,
	} {
		cases[name] = want
	}
	for name, want := range cases {
		assert.Equal(t, want, Of(name), name)
	}
	for _, c := range Categories {
		assert.True(t, Known(c), c)
	}
	assert.False(t, Known("genome"))
}

func TestFilter(t *testing.T) {
	mr := func() *model.MapResult {
		return &model.MapResult{
			QuantitySamples:  []model.QuantitySample{{QuantityType: "heart_rate"}, {QuantityType: "step_count"}},
			CategorySamples:  []model.CategorySample{{CategoryType: "menstrual_flow"}},
			Observations:     []model.Observation{{CanonicalCode: "blood_glucose"}, {CanonicalCode: "mood"}},
			SleepSessions:    []model.SleepSession{{}},
			SleepPhases:      []model.SleepPhase{{}, {}},
			Workouts:         []model.Workout{{}},
			RoutePoints:      []model.RoutePoint{{}, {}, {}},
			DailySummaries:   []model.DailySummary{{}},
			ECGRecordings:    []model.ECGRecording{{}},
			ECGSamples:       []model.ECGVoltageSample{{}, {}},
			HeartbeatSamples: []model.HeartbeatSample{{}},
			NutritionLogs:    []model.NutritionLog{{}},
		}
	}

	all := mr()
	assert.Zero(t, Filter(all, func(string) bool { return true }))
	assert.Len(t, all.QuantitySamples, 2)
	assert.Len(t, all.RoutePoints, 3)

	none := mr()
	assert.Equal(t, 18, Filter(none, func(string) bool { return false }), "route points count once")
	assert.Empty(t, none.QuantitySamples)
	assert.Empty(t, none.RoutePoints)
	assert.Empty(t, none.ECGSamples)

	activityNoLocation := mr()
	n := Filter(activityNoLocation, func(c string) bool { return c != Location })
	assert.Equal(t, 3, n)
	assert.Len(t, activityNoLocation.Workouts, 1, "the workout stays without its route")
	assert.Empty(t, activityNoLocation.RoutePoints)

	onlyHeart := mr()
	Filter(onlyHeart, func(c string) bool { return c == Heart })
	assert.Equal(t, []model.QuantitySample{{QuantityType: "heart_rate"}}, onlyHeart.QuantitySamples)
	assert.Len(t, onlyHeart.HeartbeatSamples, 1)
	assert.Empty(t, onlyHeart.Observations)
	assert.Empty(t, onlyHeart.CategorySamples)
	assert.Empty(t, onlyHeart.SleepSessions)
	assert.Empty(t, onlyHeart.SleepPhases)
	assert.Empty(t, onlyHeart.NutritionLogs)
}

// TestFilterFigures: a sleep session, a workout or a daily summary keeps its
// place under its own category, but a figure it carries of a category that
// is not allowed is dropped (the figures of docs/share-links.md).
func TestFilterFigures(t *testing.T) {
	v := func(x float64) *float64 { return &x }
	mr := &model.MapResult{
		SleepSessions: []model.SleepSession{{SleepScore: v(80), HRVAvgMs: v(50), RestingHR: v(52),
			RespiratoryRate: v(14), SpO2Avg: v(96)}},
		Workouts:       []model.Workout{{AvgHeartRate: v(140), MaxHeartRate: v(170), VO2Max: v(48)}},
		DailySummaries: []model.DailySummary{{SleepScore: v(80), RestingHR: v(52), HRVAvgMs: v(50)}},
	}
	assert.Zero(t, Filter(mr, func(c string) bool { return c == Activity || c == Sleep }), "no record goes")
	s, w, d := mr.SleepSessions[0], mr.Workouts[0], mr.DailySummaries[0]
	assert.Equal(t, v(80), s.SleepScore)
	assert.Nil(t, s.HRVAvgMs)
	assert.Nil(t, s.RestingHR)
	assert.Nil(t, s.RespiratoryRate)
	assert.Nil(t, s.SpO2Avg)
	assert.Nil(t, w.AvgHeartRate)
	assert.Nil(t, w.MaxHeartRate)
	assert.Nil(t, w.VO2Max)
	assert.Equal(t, v(80), d.SleepScore)
	assert.Nil(t, d.RestingHR)
	assert.Nil(t, d.HRVAvgMs)

	mr = &model.MapResult{DailySummaries: []model.DailySummary{{SleepScore: v(80), RestingHR: v(52)}}}
	Filter(mr, func(c string) bool { return c != Sleep })
	assert.Nil(t, mr.DailySummaries[0].SleepScore)
	assert.Equal(t, v(52), mr.DailySummaries[0].RestingHR)
}

func TestPolicyAllows(t *testing.T) {
	assert.True(t, Policy{}.Allows(Heart), "no consent recorded, not required: everything")
	assert.False(t, Policy{Required: true}.Allows(Heart), "no consent recorded, required: nothing")
	p := Policy{Recorded: true, Required: true, granted: map[string]bool{Heart: true, Sleep: false}}
	assert.True(t, p.Allows(Heart))
	assert.False(t, p.Allows(Sleep))
	assert.False(t, p.Allows(Glucose), "a category without a row is refused once consent is recorded")
}

// filedUnderOther lists the declared quantities no consent category describes
// today. A quantity leaves it when a rule files it elsewhere.
var filedUnderOther = map[string]bool{
	"blood_alcohol_content":         true,
	"electrodermal_activity":        true,
	"environmental_audio_exposure":  true,
	"environmental_sound_reduction": true,
	"garmin_body_battery":           true,
	"headphone_audio_exposure":      true,
	"nike_fuel":                     true,
	"number_of_alcoholic_beverages": true,
	"number_of_times_fallen":        true,
	"readiness_score":               true,
	"recovery_high_time":            true,
	"reported_pain":                 true,
	"ultrahuman_metabolic_score":    true,
	"ultrahuman_movement_index":     true,
	"ultrahuman_recovery_index":     true,
	"underwater_depth":              true,
	"uv_exposure":                   true,
}

// TestDeclaredQuantitiesUnderOther makes filing a declared quantity under
// Other a decision: every such name is listed in filedUnderOther, and every
// listed name is still filed there.
func TestDeclaredQuantitiesUnderOther(t *testing.T) {
	declared := model.StorageUnits()
	var unlisted, stale []string
	for name := range declared {
		if Of(name) == Other && !filedUnderOther[name] {
			unlisted = append(unlisted, name)
		}
	}
	for name := range filedUnderOther {
		if _, ok := declared[name]; !ok || Of(name) != Other {
			stale = append(stale, name)
		}
	}
	sort.Strings(unlisted)
	sort.Strings(stale)
	assert.Empty(t, unlisted, "declared quantities filed under Other, not in filedUnderOther: %s", strings.Join(unlisted, ", "))
	assert.Empty(t, stale, "rows of filedUnderOther no longer filed under Other (or not declared): %s", strings.Join(stale, ", "))
}
