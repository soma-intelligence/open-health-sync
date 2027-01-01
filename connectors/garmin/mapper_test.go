// SPDX-License-Identifier: AGPL-3.0-only

package garmin

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/garmin/garminfake"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

func byType(res model.MapResult) map[string][]model.QuantitySample {
	out := map[string][]model.QuantitySample{}
	for _, s := range res.QuantitySamples {
		out[s.QuantityType] = append(out[s.QuantityType], s)
	}
	return out
}

func TestMapDaily(t *testing.T) {
	res := mapFixture(t, DataTypeDailies)
	require.Len(t, res.DailySummaries, 1)
	d := res.DailySummaries[0]
	assert.Equal(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), d.SummaryDate)
	assert.Equal(t, 8000, *d.StepCount)
	assert.Equal(t, 6400.5, *d.DistanceM)
	assert.Equal(t, 400.0, *d.ActiveKcal)
	assert.Equal(t, 2000.0, *d.TotalKcal, "active + BMR")
	assert.Equal(t, 10, *d.FloorsClimbed)
	assert.Equal(t, 55.0, *d.RestingHR)
	assert.True(t, d.Replaceable)
	assert.Equal(t, "Etc/GMT-1", d.Metadata["timezone"])
	assert.Equal(t, int64(3600), d.Metadata["utc_offset_seconds"])

	// The day's stress figures are not stored in activity metadata: the readings are
	// samples of their own (garmin_stress_level), under the mental consent category.
	records := []map[string]any{d.Metadata}
	for _, s := range res.QuantitySamples {
		records = append(records, s.Metadata)
	}
	require.Len(t, records, 9, "the summary, six day figures and two heart rate readings")
	for _, md := range records {
		assert.NotContains(t, md, "average_stress_level")
		assert.NotContains(t, md, "max_stress_level")
	}

	q := byType(res)
	start := time.Unix(1772319600, 0).UTC()
	for qt, want := range map[string]struct {
		v    float64
		unit string
	}{
		model.QTStepCount:              {8000, "count"},
		model.QTDistanceWalkingRunning: {6400.5, "m"},
		model.QTActiveEnergyBurned:     {400, "kcal"},
		model.QTBasalEnergyBurned:      {1600, "kcal"},
		model.QTFlightsClimbed:         {10, "count"},
		model.QTRestingHeartRate:       {55, "bpm"},
	} {
		require.Len(t, q[qt], 1, qt)
		s := q[qt][0]
		assert.Equal(t, want.v, s.Value, qt)
		assert.Equal(t, want.unit, s.Unit, qt)
		assert.Equal(t, start, s.StartDate)
		assert.Equal(t, start.Add(24*time.Hour), s.EndDate)
		assert.True(t, s.Replaceable)
		assert.Equal(t, "2026-03-01", s.Metadata[model.MetadataSummaryDate])
		assert.Equal(t, "garmin", s.Provider)
		assert.Equal(t, "Garmin", s.SourceName)
	}
	hr := q[model.QTHeartRate]
	require.Len(t, hr, 2, "the zero reading is dropped")
	assert.Equal(t, start.Add(15*time.Minute), hr[1].StartDate)
	assert.Equal(t, 60.0, hr[1].Value)
	assert.False(t, hr[0].Replaceable)
}

func TestMapDaily_HashIgnoresValueAndDependsOnDate(t *testing.T) {
	line := garminfake.Summaries(DataTypeDailies)[0]
	a := mapLine(t, DataTypeDailies, line)
	var obj map[string]any
	require.NoError(t, json.Unmarshal(line, &obj))
	obj["steps"] = 9000
	more, _ := json.Marshal(obj)
	b := mapLine(t, DataTypeDailies, more)
	assert.Equal(t, a.DailySummaries[0].ContentHash, b.DailySummaries[0].ContentHash, "a growing day replaces the stored one")
	assert.Equal(t, byType(a)[model.QTStepCount][0].ContentHash, byType(b)[model.QTStepCount][0].ContentHash)
	obj["calendarDate"] = "2026-03-02"
	other, _ := json.Marshal(obj)
	c := mapLine(t, DataTypeDailies, other)
	assert.NotEqual(t, a.DailySummaries[0].ContentHash, c.DailySummaries[0].ContentHash)
}

func TestMapEpochs_DistanceFollowsTheActivity(t *testing.T) {
	for activity, want := range map[string]string{
		"WALKING":                 model.QTDistanceWalkRunIntday,
		"RUNNING":                 model.QTDistanceWalkRunIntday,
		"SEDENTARY":               model.QTDistanceWalkRunIntday,
		"GENERIC":                 model.QTDistanceWalkRunIntday,
		"":                        model.QTDistanceWalkRunIntday,
		"CYCLING":                 "distance_cycling",
		"road_biking":             "distance_cycling",
		"HAND_CYCLING":            "distance_cycling",
		"LAP_SWIMMING":            "distance_swimming",
		"OPEN_WATER_SWIMMING":     "distance_swimming",
		"WHEELCHAIR_PUSH_RUN":     "distance_wheelchair",
		"RESORT_SKIING":           "distance_downhill_snow_sports",
		"RESORT_SNOWBOARDING":     "distance_downhill_snow_sports",
		"CROSS_COUNTRY_SKIING_WS": "distance_cross_country_skiing",
		"ROWING":                  "distance_rowing",
		"KAYAKING":                "distance_paddle_sports",
		"INLINE_SKATING":          "distance_skating_sports",
	} {
		line := `{"userId":"u","summaryId":"s","activityType":"` + activity + `","startTimeInSeconds":1772359200,` +
			`"durationInSeconds":900,"steps":3,"distanceInMeters":5200,"activeKilocalories":90}`
		q := byType(mapLine(t, DataTypeEpochs, []byte(line)))
		require.Len(t, q[want], 1, activity)
		assert.Equal(t, 5200.0, q[want][0].Value, activity)
		assert.Equal(t, "m", q[want][0].Unit, activity)
		assert.Len(t, q[model.QTStepCountIntraday], 1, activity)
		assert.Len(t, q, 3, "one distance, steps and energy: "+activity)
	}
}

// The clean-up recipe of the guide deletes the rows this mapper no longer
// writes, and no other: its pattern takes the same names as epochDistanceType.
func TestEpochRecipeMatchesTheMapper(t *testing.T) {
	doc, err := os.ReadFile("../../docs/connectors/garmin.md")
	require.NoError(t, err)
	_, after, ok := strings.Cut(string(doc), "**Distance of rides in older epochs.**")
	require.True(t, ok)
	_, after, ok = strings.Cut(after, "external_id ~* '")
	require.True(t, ok, "the recipe selects on external_id, which is clear")
	pattern, _, ok := strings.Cut(after, "'\n  RETURNING")
	require.True(t, ok)
	// Adjacent SQL literals on separate lines are one string.
	pattern = regexp.MustCompile(`'\s*\n\s*'`).ReplaceAllString(pattern, "")
	re, err := regexp.Compile("(?i)" + pattern)
	require.NoError(t, err)

	names := []string{"", "GENERIC", "SEDENTARY", "WHEELCHAIR_PUSH_RUN", "wheelchair_push_walk", "SKATEBOARDING", "WATER_SKIING", "road_biking"}
	for name := range activityTypes {
		names = append(names, name)
	}
	for _, name := range names {
		old := "epoch_1772359200_" + name + "_" + model.QTDistanceWalkRunIntday
		assert.Equal(t, epochDistanceType(name) != model.QTDistanceWalkRunIntday, re.MatchString(old), name)
	}
	assert.False(t, re.MatchString("epoch_1772359200_CYCLING_"+model.QTStepCountIntraday))
}

func TestMapEpochs_ActivityTypeIsPartOfIdentity(t *testing.T) {
	items := garminfake.Summaries(DataTypeEpochs)
	a := byType(mapLine(t, DataTypeEpochs, items[0]))
	b := byType(mapLine(t, DataTypeEpochs, items[1]))
	require.Len(t, a[model.QTStepCountIntraday], 1)
	assert.Equal(t, 500.0, a[model.QTStepCountIntraday][0].Value)
	assert.Equal(t, 400.0, a[model.QTDistanceWalkRunIntday][0].Value)
	assert.Equal(t, "m", a[model.QTDistanceWalkRunIntday][0].Unit)
	assert.Equal(t, 25.0, a[model.QTActiveEnergyIntraday][0].Value)
	assert.Equal(t, 15*time.Minute, a[model.QTStepCountIntraday][0].EndDate.Sub(a[model.QTStepCountIntraday][0].StartDate))
	assert.NotEqual(t, a[model.QTStepCountIntraday][0].ContentHash, b[model.QTStepCountIntraday][0].ContentHash,
		"walking and sedentary epochs of one slice are two samples")
	assert.Equal(t, "WALKING", a[model.QTStepCountIntraday][0].Metadata["activity_type"])
}

func TestMapSleep(t *testing.T) {
	res := mapFixture(t, DataTypeSleeps)
	require.Len(t, res.SleepSessions, 1)
	s := res.SleepSessions[0]
	assert.Equal(t, time.Unix(1772404200, 0).UTC(), s.BedtimeStart)
	assert.Equal(t, time.Unix(1772433000, 0).UTC(), s.BedtimeEnd)
	assert.Equal(t, 27000, *s.TotalSleepSeconds, "deep + light + REM")
	assert.Equal(t, 5400, *s.DeepSleepSeconds)
	assert.Equal(t, 14400, *s.LightSleepSeconds)
	assert.Equal(t, 7200, *s.REMSleepSeconds)
	assert.Equal(t, 1800, *s.AwakeSeconds)
	assert.Equal(t, 82.0, *s.SleepScore)
	assert.Equal(t, 96.0, *s.SpO2Avg)
	assert.Equal(t, 14.5, *s.RespiratoryRate)
	assert.Equal(t, "sleep_2026-03-02", s.ExternalID)
	assert.True(t, s.Replaceable)
	assert.Equal(t, "GOOD", s.Metadata["sleep_score_qualifier"])

	require.Len(t, res.SleepPhases, 4)
	want := []string{model.SleepStageDeep, model.SleepStageLight, model.SleepStageREM, model.SleepStageAwake}
	for i, p := range res.SleepPhases {
		assert.Equal(t, want[i], p.Phase)
		assert.Equal(t, s.ContentHash, p.ParentContentHash)
		assert.Equal(t, int(p.EndDate.Sub(p.StartDate)/time.Second), p.DurationS)
	}
	assert.Empty(t, res.QuantitySamples)
}

func TestMapSleep_WithoutLevelsUsesDuration(t *testing.T) {
	res := mapLine(t, DataTypeSleeps, []byte(`{"summaryId":"s","calendarDate":"2026-03-02","startTimeInSeconds":1772404200,"durationInSeconds":3600}`))
	require.Len(t, res.SleepSessions, 1)
	assert.Equal(t, time.Hour, res.SleepSessions[0].BedtimeEnd.Sub(res.SleepSessions[0].BedtimeStart))
	assert.Equal(t, 3600, *res.SleepSessions[0].TotalSleepSeconds)
	assert.Empty(t, res.SleepPhases)
}

func TestMapActivity(t *testing.T) {
	res := mapFixture(t, DataTypeActivities)
	require.Len(t, res.Workouts, 1)
	w := res.Workouts[0]
	assert.Equal(t, "running", w.ActivityType)
	assert.Equal(t, "12345678901", w.ExternalID)
	assert.Equal(t, time.Unix(1772467200, 0).UTC(), w.StartDate)
	assert.Equal(t, 30*time.Minute, w.EndDate.Sub(w.StartDate))
	assert.Equal(t, 1800, *w.DurationS)
	assert.Equal(t, 5000.0, *w.DistanceM)
	assert.Equal(t, 350.0, *w.ActiveEnergyKcal)
	assert.Equal(t, 150.0, *w.AvgHeartRate)
	assert.Equal(t, 172.0, *w.MaxHeartRate)
	assert.Equal(t, 2.78, *w.AvgSpeedMps)
	assert.Equal(t, 40.0, *w.ElevationGainM)
	assert.True(t, w.Replaceable)
	assert.Equal(t, "RUNNING", w.Metadata["garmin_activity_type"])
	assert.Equal(t, "Etc/GMT-1", w.Metadata["timezone"])
	assert.Equal(t, "Garmin invented watch", w.DeviceID)
}

func TestMapActivity_DeviceID(t *testing.T) {
	for name, want := range map[string]string{
		"":                "",
		"  ":              "",
		"unknown":         "",
		"forerunner955":   "Garmin forerunner955",
		"Garmin Edge 840": "Garmin Edge 840",
		"garmin fenix 7":  "garmin fenix 7",
		" Venu 3 ":        "Garmin Venu 3",
	} {
		assert.Equal(t, want, deviceID(name), name)
	}
}

func TestActivityTypeTable(t *testing.T) {
	for in, want := range map[string]workoutType{
		"RUNNING":             {activity: "running"},
		"treadmill_running":   {activity: "running", indoor: true},
		"LAP_SWIMMING":        {activity: "swimming", indoor: true},
		"OPEN_WATER_SWIMMING": {activity: "swimming_open_water"},
		"STRENGTH_TRAINING":   {activity: "traditional_strength_training"},
		"INDOOR_ROWING":       {activity: "rowing", indoor: true},
		"RESORT_SNOWBOARDING": {activity: "snowboarding"},
		"SOMETHING_NEW":       {activity: "other"},
		"":                    {activity: "other"},
	} {
		assert.Equal(t, want, activityType(in), in)
	}
}

func TestMapBodyComp_GramsToKilograms(t *testing.T) {
	q := byType(mapFixture(t, DataTypeBodyComps))
	at := time.Unix(1772434800, 0).UTC()
	for qt, want := range map[string]struct {
		v    float64
		unit string
	}{
		"body_mass":           {72.5, "kg"},
		"muscle_mass":         {33, "kg"},
		"bone_mass":           {3.1, "kg"},
		"body_fat_percentage": {18.5, "percent"},
		"body_mass_index":     {22.4, "kg/m2"},
	} {
		require.Len(t, q[qt], 1, qt)
		assert.InDelta(t, want.v, q[qt][0].Value, 1e-9, qt)
		assert.Equal(t, want.unit, q[qt][0].Unit, qt)
		assert.Equal(t, at, q[qt][0].StartDate)
		assert.Equal(t, 55.2, q[qt][0].Metadata["body_water_percent"])
	}
	assert.Len(t, q, 5, "body water stays in metadata")
}

func TestMapBloodPressure(t *testing.T) {
	q := byType(mapFixture(t, DataTypeBloodPressures))
	assert.Equal(t, 118.0, q["blood_pressure_systolic"][0].Value)
	assert.Equal(t, "mmHg", q["blood_pressure_systolic"][0].Unit)
	assert.Equal(t, 76.0, q["blood_pressure_diastolic"][0].Value)
	assert.Equal(t, 62.0, q[model.QTHeartRate][0].Value)
	assert.Equal(t, "bpm", q[model.QTHeartRate][0].Unit)
}

func TestMapHRV_IsRMSSD(t *testing.T) {
	q := byType(mapFixture(t, DataTypeHRV))
	require.Len(t, q[model.QTHRVRMSSD], 1)
	assert.Empty(t, q[model.QTHRVSDNN], "Garmin's value is RMSSD, never SDNN")
	s := q[model.QTHRVRMSSD][0]
	assert.Equal(t, 42.0, s.Value)
	assert.Equal(t, "ms", s.Unit)
	assert.True(t, s.Replaceable)
	assert.Equal(t, 8*time.Hour, s.EndDate.Sub(s.StartDate))
}

func TestMapPulseOxAndRespiration(t *testing.T) {
	ox := byType(mapFixture(t, DataTypePulseOx))[model.QTOxygenSaturation]
	require.Len(t, ox, 2, "the implausible 12 percent is dropped")
	assert.Equal(t, 96.0, ox[0].Value)
	assert.Equal(t, "percent", ox[0].Unit)
	assert.Equal(t, time.Unix(1772404260, 0).UTC(), ox[1].StartDate)

	rr := byType(mapFixture(t, DataTypeRespiration))[model.QTRespiratoryRate]
	require.Len(t, rr, 2)
	assert.Equal(t, 14.5, rr[0].Value)
	assert.Equal(t, "bpm", rr[0].Unit)
}

func TestMapUserMetricsAndSkinTemp(t *testing.T) {
	v := byType(mapFixture(t, DataTypeUserMetrics))["vo2_max"]
	require.Len(t, v, 1)
	assert.Equal(t, 48.0, v[0].Value)
	assert.Equal(t, "mL/kg/min", v[0].Unit)
	assert.Equal(t, time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC), v[0].StartDate)
	assert.Equal(t, 35.0, v[0].Metadata["fitness_age"])

	st := byType(mapFixture(t, DataTypeSkinTemp))[model.QTBodyTemperatureDeviation]
	require.Len(t, st, 1)
	assert.Equal(t, -0.3, st[0].Value)
	assert.Equal(t, "celsius", st[0].Unit)
}

func TestMapStressDetails(t *testing.T) {
	got := byType(mapFixture(t, DataTypeStressDetails))
	at := []time.Time{time.Unix(1772319600, 0).UTC(), time.Unix(1772319780, 0).UTC()}
	for qt, want := range map[string][]float64{"garmin_stress_level": {25, 30}, "garmin_body_battery": {70, 69}} {
		s := got[qt]
		require.Len(t, s, 2, qt)
		for i := range s {
			assert.Equal(t, want[i], s[i].Value, qt)
			assert.Equal(t, "score", s[i].Unit, qt)
			assert.Equal(t, at[i], s[i].StartDate, qt)
			assert.Equal(t, at[i], s[i].EndDate, qt)
			assert.Equal(t, int64(3600), s[i].Metadata["utc_offset_seconds"], qt)
		}
		assert.NotEqual(t, s[0].ContentHash, s[1].ContentHash, qt)
	}
	assert.NotEqual(t, got["garmin_stress_level"][0].ContentHash, got["garmin_body_battery"][0].ContentHash)
	assert.Equal(t, "x1a2b3c-sd-69a3bfb0_garmin_stress_level", got["garmin_stress_level"][0].ExternalID)
	assert.Equal(t, "x1a2b3c-sd-69a3bfb0_garmin_body_battery", got["garmin_body_battery"][0].ExternalID)

	// The negative values are status codes (off wrist, too much motion), not
	// measurements: they are skipped, and a real 0 is kept.
	res, err := mapStressDetails([]byte(`{"startTimeInSeconds":1772319600,"startTimeOffsetInSeconds":3600,"timeOffsetStressLevelValues":{"0":-1,"180":-2,"360":0}}`), testUserID)
	require.NoError(t, err)
	require.Len(t, res.QuantitySamples, 1)
	assert.Equal(t, "garmin_stress_level", res.QuantitySamples[0].QuantityType)
	assert.Equal(t, 0.0, res.QuantitySamples[0].Value)

	// Without a summary id the id is built on the local date, one per series.
	assert.Equal(t, "stress_2026-03-01_garmin_stress_level", res.QuantitySamples[0].ExternalID)
}

func TestMap_RawOnlyUnknownAndMalformed(t *testing.T) {
	c := New(Options{})
	res, err := c.Map(connector.RawRecord{DataType: "activityDetails", Fields: map[string]any{"x": 1.0}})
	require.NoError(t, err)
	assert.True(t, res.IsEmpty())

	for dt, fields := range map[string]map[string]any{
		DataTypeDailies:    {"steps": 5.0},
		DataTypeSleeps:     {"startTimeInSeconds": "x"},
		DataTypeActivities: {"activityId": 1.0},
		DataTypeBodyComps:  {"weightInGrams": 1.0},
		DataTypeUserMetrics: {
			"calendarDate": "03/02/2026", "vo2Max": 40.0,
		},
	} {
		_, err := c.Map(connector.RawRecord{DataType: dt, Fields: fields})
		assert.Error(t, err, dt)
	}

	// A missing value is skipped, not an error.
	res, err = c.Map(connector.RawRecord{DataType: DataTypeHRV, Fields: map[string]any{"calendarDate": "2026-03-02"}})
	require.NoError(t, err)
	assert.True(t, res.IsEmpty())
}

func TestMap_IsDeterministic(t *testing.T) {
	for _, dt := range AllDataTypes {
		for _, it := range garminfake.Summaries(dt) {
			a, _ := json.Marshal(mapLine(t, dt, it))
			b, _ := json.Marshal(mapLine(t, dt, it))
			assert.JSONEq(t, string(a), string(b), dt)
		}
	}
}

// Every sample the fixtures map to has a declared storage unit and a unit
// that converts to it, so the ETL stores all of them.
func TestMap_UnitsConvertToStorage(t *testing.T) {
	for _, dt := range AllDataTypes {
		for _, it := range garminfake.Summaries(dt) {
			res := mapLine(t, dt, it)
			assert.Empty(t, model.CanonicalizeUnits(&res), dt)
		}
	}
}

func TestOffsetZone(t *testing.T) {
	assert.Equal(t, "Etc/UTC", offsetZone(0))
	assert.Equal(t, "Etc/GMT-2", offsetZone(7200))
	assert.Equal(t, "Etc/GMT+5", offsetZone(-18000))
	assert.Equal(t, "", offsetZone(19800), "a half hour offset has no Etc zone")
	md := withOffset(map[string]any{}, ptr(int64(19800)))
	assert.Equal(t, int64(19800), md["utc_offset_seconds"])
	assert.NotContains(t, md, "timezone")
	assert.Empty(t, withOffset(map[string]any{}, ptr(int64(99999))))
}

func ptr[T any](v T) *T { return &v }

func TestMapDaily_IntensityMinutes(t *testing.T) {
	line := func(fields map[string]any) []byte {
		var obj map[string]any
		require.NoError(t, json.Unmarshal(garminfake.Summaries(DataTypeDailies)[0], &obj))
		for k, v := range fields {
			obj[k] = v
		}
		b, err := json.Marshal(obj)
		require.NoError(t, err)
		return b
	}
	res := mapLine(t, DataTypeDailies, line(map[string]any{
		"moderateIntensityDurationInSeconds": 1800, "vigorousIntensityDurationInSeconds": 600}))
	require.Empty(t, model.CanonicalizeUnits(&res))
	q := byType(res)
	require.Len(t, q[model.QTModerateActivityTime], 1)
	require.Len(t, q[model.QTVigorousActivityTime], 1)
	assert.InDelta(t, 30, q[model.QTModerateActivityTime][0].Value, 1e-9)
	assert.InDelta(t, 10, q[model.QTVigorousActivityTime][0].Value, 1e-9)
	assert.Equal(t, "min", q[model.QTModerateActivityTime][0].Unit)
	assert.Equal(t, "2026-03-01", q[model.QTModerateActivityTime][0].Metadata[model.MetadataSummaryDate])

	res = mapLine(t, DataTypeDailies, line(map[string]any{
		"moderateIntensityDurationInSeconds": -5, "vigorousIntensityDurationInSeconds": 90000}))
	q = byType(res)
	assert.NotContains(t, q, model.QTModerateActivityTime, "a negative duration gives no sample")
	assert.NotContains(t, q, model.QTVigorousActivityTime, "more than a day gives no sample")
}
