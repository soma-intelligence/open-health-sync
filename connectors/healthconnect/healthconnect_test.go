// SPDX-License-Identifier: AGPL-3.0-only

package healthconnect

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

const testUser = "00000000-0000-0000-0000-000000000001"

// lines reads testdata/upload.ndjson, keyed by metadata.id (recordId for the
// deletion, recordType for a line without either).
func lines(t *testing.T) map[string]map[string]any {
	t.Helper()
	f, err := os.Open("testdata/upload.ndjson")
	require.NoError(t, err)
	defer f.Close()
	out := map[string]map[string]any{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &m))
		key, _ := m["recordId"].(string)
		if md, ok := m["metadata"].(map[string]any); ok {
			key, _ = md["id"].(string)
		}
		out[key] = m
	}
	require.NoError(t, sc.Err())
	return out
}

func mapOne(t *testing.T, fields map[string]any) model.MapResult {
	t.Helper()
	res, err := New().Map(connector.RawRecord{UserID: testUser, Provider: Slug, Fields: fields})
	require.NoError(t, err)
	return res
}

func TestParseUpload(t *testing.T) {
	c := New()
	f, err := os.Open("testdata/upload.ndjson")
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, c.ParseUpload(connector.UploadMeta{}, f, nil))

	for name, body := range map[string]string{
		"not json":       "{\"recordType\":\"Steps\"}\nnope\n",
		"array":          "[1,2]\n",
		"no record type": "{\"metadata\":{\"id\":\"x\"}}\n",
		"empty type":     "{\"recordType\":\"\"}\n",
	} {
		err := c.ParseUpload(connector.UploadMeta{}, strings.NewReader(body), nil)
		require.ErrorIs(t, err, ErrInvalidLine, name)
	}
	require.ErrorIs(t, c.ParseUpload(connector.UploadMeta{}, strings.NewReader("\n  \n"), nil), ErrNoLines)
}

func TestMapSteps(t *testing.T) {
	res := mapOne(t, lines(t)["st-1"])
	require.Len(t, res.QuantitySamples, 1)
	s := res.QuantitySamples[0]
	require.Equal(t, model.QTStepCount, s.QuantityType)
	require.Equal(t, 1234.0, s.Value)
	require.Equal(t, time.Date(2026, 3, 2, 8, 0, 0, 0, time.UTC), s.StartDate)
	require.Equal(t, time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), s.EndDate)
	require.Equal(t, Slug, s.Provider)
	require.Equal(t, "google_fit", s.SourceSlug)
	require.Equal(t, "com.google.android.apps.fitness", s.SourceBundleID)
	require.Equal(t, "Google Pixel 9", s.DeviceID)
	require.Equal(t, "Etc/GMT-1", s.Metadata["timezone"])
	require.True(t, s.Replaceable)
	require.True(t, s.SupersedeMoved)
	require.Equal(t, "st-1", s.ExternalID)

	edited := lines(t)["st-1"]
	edited["count"] = 2000.0
	again := mapOne(t, edited)
	require.Equal(t, s.ContentHash, again.QuantitySamples[0].ContentHash, "an edit keeps the identity so it replaces the value")
}

func TestMapHeartRateSeries(t *testing.T) {
	res := mapOne(t, lines(t)["hr-1"])
	require.Len(t, res.QuantitySamples, 2)
	require.Equal(t, "hr-1_0", res.QuantitySamples[0].ExternalID)
	require.Equal(t, "hr-1_1", res.QuantitySamples[1].ExternalID)
	require.Equal(t, 63.0, res.QuantitySamples[1].Value)
	require.Equal(t, "com_samsung_android_wear", res.QuantitySamples[0].SourceSlug, "an unlisted app keeps its own slug")
	require.False(t, res.QuantitySamples[0].Replaceable)
	require.NotEqual(t, res.QuantitySamples[0].ContentHash, res.QuantitySamples[1].ContentHash)
}

func TestMapBloodGlucose(t *testing.T) {
	res := mapOne(t, lines(t)["bg-1"])
	require.Len(t, res.QuantitySamples, 1)
	s := res.QuantitySamples[0]
	require.Equal(t, "blood_glucose", s.QuantityType)
	require.Equal(t, 5.6, s.Value)
	require.Equal(t, "mmol/L", s.Unit, "the pipeline converts to mg/dL")
	require.Equal(t, "freestyle_libre", s.SourceSlug)
	require.Equal(t, "interstitial_fluid", s.Metadata[MetadataSpecimen])
	require.Equal(t, "fasting", s.Metadata["relation_to_meal"])
	require.NotContains(t, s.Metadata, "meal_type", "unknown is not stored")

	v, unit, err := model.ToStorageUnit(s.QuantityType, s.Value, s.Unit)
	require.NoError(t, err)
	require.Equal(t, "mg/dL", unit)
	require.InDelta(t, 100.9, v, 0.1)
}

func TestMapBloodPressurePairs(t *testing.T) {
	res := mapOne(t, lines(t)["bp-1"])
	require.Len(t, res.QuantitySamples, 2)
	sys, dia := res.QuantitySamples[0], res.QuantitySamples[1]
	require.Equal(t, "blood_pressure_systolic", sys.QuantityType)
	require.Equal(t, 121.0, sys.Value)
	require.Equal(t, "blood_pressure_diastolic", dia.QuantityType)
	require.Equal(t, 79.0, dia.Value)
	// The read API pairs the two halves on start, end, source and device.
	require.Equal(t, sys.StartDate, dia.StartDate)
	require.Equal(t, sys.EndDate, dia.EndDate)
	require.Equal(t, sys.SourceSlug, dia.SourceSlug)
	require.Equal(t, sys.DeviceID, dia.DeviceID)
	require.Equal(t, "omron", sys.SourceSlug)
	require.Equal(t, "sitting_down", sys.Metadata["body_position"])
	require.Equal(t, "bp-1_systolic", sys.ExternalID)

	bad := lines(t)["bp-1"]
	delete(bad, "diastolicMillimetersOfMercury")
	_, err := New().Map(connector.RawRecord{UserID: testUser, Fields: bad})
	require.Error(t, err)
}

func TestMapBodyAndManualEntry(t *testing.T) {
	w := mapOne(t, lines(t)["w-1"]).QuantitySamples[0]
	require.Equal(t, "body_mass", w.QuantityType)
	require.Equal(t, "kg", w.Unit)
	require.NotNil(t, w.WasUserEntered)
	require.True(t, *w.WasUserEntered)
	require.Equal(t, "withings", w.SourceSlug)

	// The constant-name spelling of RECORDING_METHOD_MANUAL_ENTRY counts too.
	alt := lines(t)["w-1"]
	alt["metadata"].(map[string]any)["recordingMethod"] = "manual_entry"
	w = mapOne(t, alt).QuantitySamples[0]
	require.NotNil(t, w.WasUserEntered)
	require.True(t, *w.WasUserEntered)

	h := mapOne(t, lines(t)["h-1"]).QuantitySamples[0]
	v, unit, err := model.ToStorageUnit(h.QuantityType, h.Value, h.Unit)
	require.NoError(t, err)
	require.Equal(t, "cm", unit)
	require.InDelta(t, 181, v, 0.001)
}

func TestMapSleep(t *testing.T) {
	res := mapOne(t, lines(t)["sl-1"])
	require.Len(t, res.SleepSessions, 1)
	s := res.SleepSessions[0]
	require.Equal(t, "sl-1", s.ExternalID)
	require.True(t, s.Replaceable)
	require.Equal(t, 3*3600, *s.LightSleepSeconds)
	require.Equal(t, 90*60, *s.DeepSleepSeconds)
	require.Equal(t, 90*60, *s.REMSleepSeconds)
	require.Equal(t, 30*60, *s.AwakeSeconds)
	require.Equal(t, 6*3600, *s.TotalSleepSeconds)
	require.Len(t, res.SleepPhases, 4, "out_of_bed is not a phase")
	for _, p := range res.SleepPhases {
		require.Equal(t, s.ContentHash, p.ParentContentHash)
	}
}

func TestMapExercise(t *testing.T) {
	res := mapOne(t, lines(t)["ex-1"])
	require.Len(t, res.Workouts, 1)
	w := res.Workouts[0]
	require.Equal(t, "cycling", w.ActivityType)
	require.Equal(t, 45*60, *w.DurationS)
	require.Equal(t, "Evening ride", w.Metadata["title"])

	yoga := lines(t)["ex-1"]
	yoga["exerciseType"] = "yoga"
	require.Equal(t, "yoga", mapOne(t, yoga).Workouts[0].ActivityType)

	// One sport has one name.
	for kind, want := range map[string]string{
		"rowing_machine": "rowing", "stair_climbing_machine": "stair_climbing", "exercise_class": "mixed_cardio",
	} {
		yoga["exerciseType"] = kind
		require.Equal(t, want, mapOne(t, yoga).Workouts[0].ActivityType, kind)
	}
}

// A sleep and a workout name the application that wrote them.
func TestMapSleepAndExerciseSource(t *testing.T) {
	sleep, ride := lines(t)["sl-1"], lines(t)["ex-1"]
	for _, rec := range []map[string]any{sleep, ride} {
		rec["metadata"].(map[string]any)["dataOrigin"] = "com.sec.android.app.shealth"
	}
	s, w := mapOne(t, sleep).SleepSessions[0], mapOne(t, ride).Workouts[0]
	require.Equal(t, "samsung_health", s.SourceSlug)
	require.Equal(t, "samsung_health", w.SourceSlug)
	for _, md := range []map[string]any{s.Metadata, w.Metadata} {
		require.Equal(t, "com.sec.android.app.shealth", md["sourceBundleId"])
		require.Equal(t, "com.sec.android.app.shealth", md["sourceName"])
	}

	delete(sleep["metadata"].(map[string]any), "dataOrigin")
	s = mapOne(t, sleep).SleepSessions[0]
	require.Equal(t, "health_connect", s.SourceSlug)
	require.NotContains(t, s.Metadata, "sourceBundleId")
}

// A session without stages is still a sleep: Health Connect says so by its type.
func TestMapSleepWithoutStages(t *testing.T) {
	rec := lines(t)["sl-1"]
	delete(rec, "stages")
	res := mapOne(t, rec)
	s := res.SleepSessions[0]
	want := int(s.BedtimeEnd.Sub(s.BedtimeStart) / time.Second)
	require.Equal(t, want, *s.TotalSleepSeconds)
	require.Nil(t, s.LightSleepSeconds)
	require.Nil(t, s.DeepSleepSeconds)
	require.Nil(t, s.REMSleepSeconds)
	require.Nil(t, s.AwakeSeconds)
	require.Len(t, res.SleepPhases, 1)
	require.Equal(t, model.SleepStageAsleep, res.SleepPhases[0].Phase)
}

// A stage that only says "asleep" counts in the total and in no stage; a night all out of bed has no total.
func TestMapSleepUnstagedAndOutOfBed(t *testing.T) {
	stage := func(from, to, kind string) map[string]any {
		return map[string]any{"startTime": from, "endTime": to, "stage": kind}
	}
	rec := lines(t)["sl-1"]
	rec["stages"] = []any{
		stage("2026-03-01T22:30:00Z", "2026-03-02T01:30:00Z", "sleeping"),
		stage("2026-03-02T01:30:00Z", "2026-03-02T02:00:00Z", "awake"),
	}
	s := mapOne(t, rec).SleepSessions[0]
	require.Equal(t, 3*3600, *s.TotalSleepSeconds)
	require.Equal(t, 0, *s.LightSleepSeconds)
	require.Equal(t, 0, *s.DeepSleepSeconds)
	require.Equal(t, 1800, *s.AwakeSeconds)

	rec["stages"] = []any{stage("2026-03-01T22:30:00Z", "2026-03-02T06:30:00Z", "out_of_bed")}
	res := mapOne(t, rec)
	require.Nil(t, res.SleepSessions[0].TotalSleepSeconds)
	require.Empty(t, res.SleepPhases)
}

// Menstrual flow and intermenstrual bleeding land in the canonical category
// types Apple Health uses, with the same labels and value numbers.
func TestMapMenstruation(t *testing.T) {
	res := mapOne(t, lines(t)["mf-1"])
	require.Len(t, res.CategorySamples, 1)
	require.Empty(t, res.QuantitySamples)
	s := res.CategorySamples[0]
	require.Equal(t, "menstrual_flow", s.CategoryType)
	require.Equal(t, "light", s.ValueLabel)
	require.Equal(t, 2, s.ValueInt)
	require.Equal(t, Slug, s.Provider)
	require.Equal(t, "mf-1", s.ExternalID)
	require.Equal(t, "com.example.cycles", s.SourceName)
	require.Equal(t, time.Date(2026, 3, 1, 23, 30, 0, 0, time.UTC), s.StartDate)
	require.Equal(t, s.StartDate, s.EndDate)
	require.Equal(t, "Etc/GMT-1", s.Metadata["timezone"], "the local day is 2 March")
	require.Equal(t, "manual", s.Metadata["recording_method"])

	edited := lines(t)["mf-1"]
	edited["flow"] = "heavy"
	require.Equal(t, s.ContentHash, mapOne(t, edited).CategorySamples[0].ContentHash, "hashed on the record id and time")

	u := mapOne(t, lines(t)["mf-2"]).CategorySamples[0]
	require.Equal(t, "unspecified", u.ValueLabel, "flow of unknown amount")
	require.Equal(t, 1, u.ValueInt)
	require.NotContains(t, u.Metadata, "timezone")
	for flow, want := range map[string]string{"": "unspecified", "medium": "medium", "heavy": "heavy", "odd": "unspecified"} {
		l := lines(t)["mf-2"]
		l["flow"] = flow
		require.Equal(t, want, mapOne(t, l).CategorySamples[0].ValueLabel, flow)
	}

	b := mapOne(t, lines(t)["ib-1"]).CategorySamples
	require.Len(t, b, 1)
	require.Equal(t, "intermenstrual_bleeding", b[0].CategoryType)
	require.Empty(t, b[0].ValueLabel)
	require.NotEqual(t, s.ContentHash, b[0].ContentHash)

	bad := lines(t)["mf-1"]
	bad["time"] = "soon"
	_, err := New().Map(connector.RawRecord{UserID: testUser, Fields: bad})
	require.Error(t, err)
}

// TestMapBodyComposition: the mass records of a body composition scale. The
// Withings app writes muscle mass as LeanBodyMass (bone is not in it), so its
// line is stored as muscle_mass; another app's LeanBodyMass stays lean_body_mass.
func TestMapBodyComposition(t *testing.T) {
	at := time.Date(2026, 3, 2, 6, 50, 0, 0, time.UTC)
	for id, want := range map[string]struct {
		qt     string
		v      float64
		source string
	}{
		"lb-1": {"muscle_mass", 55.1, "withings"},
		"bo-1": {"bone_mass", 2.9, "withings"},
		"bw-1": {"water_mass", 40.2, "withings"},
		"lb-2": {"lean_body_mass", 58.3, "com_example_scale"},
	} {
		t.Run(id, func(t *testing.T) {
			res := mapOne(t, lines(t)[id])
			require.Len(t, res.QuantitySamples, 1)
			s := res.QuantitySamples[0]
			require.Equal(t, want.qt, s.QuantityType)
			require.Equal(t, want.v, s.Value)
			require.Equal(t, want.source, s.SourceSlug)
			require.Equal(t, id, s.ExternalID)
			if id != "lb-2" {
				require.Equal(t, at, s.StartDate)
				require.Equal(t, "Withings Body Comp", s.DeviceID)
				require.Equal(t, "scale", s.Metadata["device_type"])
			}
			// The record type stays in metadata, so a muscle_mass row shows it came
			// from a LeanBodyMass record.
			require.Equal(t, lines(t)[id]["recordType"], s.Metadata["record_type"])
			require.Equal(t, 60, s.Metadata["utc_offset_minutes"])

			v, unit, err := model.ToStorageUnit(s.QuantityType, s.Value, s.Unit)
			require.NoError(t, err)
			require.Equal(t, "kg", unit)
			require.Equal(t, want.v, v)
			require.Empty(t, etl.ValidateMapResultAt(&res, at.Add(time.Hour)), "inside the type's bands")
		})
	}

	// The same weigh-in from the Withings API is stored under the same names, so
	// the merged view can rank one against the other.
	lean := lines(t)["lb-1"]
	lean["metadata"].(map[string]any)["dataOrigin"] = "com.withings.wiscale2.beta"
	require.Equal(t, "muscle_mass", mapOne(t, lean).QuantitySamples[0].QuantityType, "any Withings package")

	// An edited weigh-in keeps its id: a new value replaces the stored one.
	edited := lines(t)["bo-1"]
	edited["massKilograms"] = 3.0
	a, b := mapOne(t, lines(t)["bo-1"]).QuantitySamples[0], mapOne(t, edited).QuantitySamples[0]
	require.Equal(t, a.ContentHash, b.ContentHash)
	require.True(t, b.Replaceable)
}

func TestMapBodyCompositionErrors(t *testing.T) {
	// A mass record carries massKilograms; another field is no value.
	noValue := instantLine("BoneMass", "weightKilograms", 3, "")
	_, err := New().Map(connector.RawRecord{UserID: testUser, Fields: noValue})
	require.EqualError(t, err, "health_connect: BoneMass id-BoneMass: no value")

	// Zero is mapped, and refused by validation (a mass is above zero).
	zero := mapOne(t, instantLine("BodyWaterMass", "massKilograms", 0, ""))
	require.NotEmpty(t, etl.Rejections(etl.ValidateMapResultAt(&zero, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))))
}

func TestMapDeletionAndUnknown(t *testing.T) {
	res := mapOne(t, lines(t)["st-0"])
	require.Equal(t, []model.Deletion{{ExternalID: "st-0"}}, res.Deletions)

	res = mapOne(t, lines(t)["pl-1"])
	require.Equal(t, model.MapResult{}, res)

	_, err := New().Map(connector.RawRecord{Fields: map[string]any{"recordType": "Deletion"}})
	require.Error(t, err)
	_, err = New().Map(connector.RawRecord{Fields: map[string]any{"recordType": "Steps", "count": 1}})
	require.ErrorContains(t, err, "metadata.id")
	_, err = New().Map(connector.RawRecord{Fields: map[string]any{"recordType": "Steps", "metadata": map[string]any{"id": "x"},
		"startTime": "2026-03-02T09:00:00Z", "endTime": "2026-03-02T08:00:00Z", "count": 1}})
	require.ErrorContains(t, err, "before")
}

func TestMapNutrition(t *testing.T) {
	res := mapOne(t, lines(t)["nu-1"])
	require.Empty(t, res.QuantitySamples)
	require.Len(t, res.NutritionLogs, 1)
	nl := res.NutritionLogs[0]
	require.Equal(t, Slug, nl.Provider)
	require.Equal(t, "nu-1", nl.ExternalID)
	require.Equal(t, time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC), nl.StartDate)
	require.Equal(t, time.Date(2026, 3, 2, 12, 30, 0, 0, time.UTC), *nl.EndDate)
	require.Equal(t, "lunch", nl.MealType)
	require.Equal(t, "Lentil soup", nl.Metadata["food_name"])
	require.Equal(t, "com.example.food", nl.Metadata["data_origin"])
	require.Equal(t, "Etc/GMT-1", nl.Metadata["timezone"])
	require.True(t, nl.Replaceable)
	require.True(t, nl.SupersedeMoved)

	// The seven columns, in their units: grams, sodium in milligrams.
	for name, got := range map[string]*float64{"energy": nl.EnergyKcal, "protein": nl.ProteinG, "carbs": nl.CarbsG,
		"fat": nl.FatG, "fiber": nl.FiberG, "sugar": nl.SugarG, "sodium": nl.SodiumMg} {
		require.NotNil(t, got, name)
	}
	require.Equal(t, 420.0, *nl.EnergyKcal)
	require.Equal(t, 24.0, *nl.ProteinG)
	require.Equal(t, 55.0, *nl.CarbsG)
	require.Equal(t, 10.0, *nl.FatG)
	require.Equal(t, 16.0, *nl.FiberG)
	require.Equal(t, 6.0, *nl.SugarG)
	require.InDelta(t, 800, *nl.SodiumMg, 1e-9)
	// The others, each in its unit (model.Nutrients).
	require.InDelta(t, 90, nl.NutrientsJSON["energy_from_fat"], 1e-9)
	require.InDelta(t, 1.5, nl.NutrientsJSON["fat_saturated"], 1e-9)
	require.InDelta(t, 6.6, nl.NutrientsJSON["iron"], 1e-9, "mg")
	require.InDelta(t, 12, nl.NutrientsJSON["vitamin_c"], 1e-9, "mg")
	require.InDelta(t, 2, nl.NutrientsJSON["vitamin_d"], 1e-9, "mcg")
	require.Equal(t, 0.0, nl.NutrientsJSON["caffeine"], "a zero is kept")
	require.NotContains(t, nl.NutrientsJSON, "zinc", "a figure left out gives nothing")

	edited := lines(t)["nu-1"]
	edited["proteinGrams"] = 30.0
	again := mapOne(t, edited).NutritionLogs[0]
	require.Equal(t, nl.ContentHash, again.ContentHash, "an edit keeps the identity so it replaces the figures")
	require.Equal(t, 30.0, *again.ProteinG)

	for meal, want := range map[string]string{"breakfast": "breakfast", "snack": "snack", "unknown": "", "": "", "brunch": ""} {
		l := lines(t)["nu-1"]
		l["mealType"] = meal
		require.Equal(t, want, mapOne(t, l).NutritionLogs[0].MealType, meal)
	}

	bare := map[string]any{"recordType": "Nutrition", "metadata": map[string]any{"id": "nu-2"},
		"startTime": "2026-03-02T19:00:00Z", "endTime": "2026-03-02T19:10:00Z", "name": "Dinner"}
	logs := mapOne(t, bare).NutritionLogs
	require.Len(t, logs, 1, "a meal logged with no figure is kept")
	require.Nil(t, logs[0].EnergyKcal)
	require.Empty(t, logs[0].NutrientsJSON)

	bad := lines(t)["nu-1"]
	bad["endTime"] = "2026-03-02T11:00:00Z"
	_, err := New().Map(connector.RawRecord{UserID: testUser, Fields: bad})
	require.ErrorContains(t, err, "before")
}

func TestMapHydration(t *testing.T) {
	res := mapOne(t, lines(t)["hy-1"])
	require.Len(t, res.NutritionLogs, 1)
	nl := res.NutritionLogs[0]
	require.Equal(t, map[string]any{"water": 250.0}, nl.NutrientsJSON, "litres to millilitres")
	require.Nil(t, nl.EnergyKcal)
	require.Empty(t, nl.MealType)
	require.Equal(t, "hy-1", nl.ExternalID)
	require.NotEqual(t, mapOne(t, lines(t)["nu-1"]).NutritionLogs[0].ContentHash, nl.ContentHash)

	bad := lines(t)["hy-1"]
	delete(bad, "volumeLiters")
	_, err := New().Map(connector.RawRecord{UserID: testUser, Fields: bad})
	require.ErrorContains(t, err, "no value")
}

func TestMapEnergy(t *testing.T) {
	tc := mapOne(t, lines(t)["tc-1"]).QuantitySamples
	require.Len(t, tc, 1)
	require.Equal(t, model.QTTotalEnergyBurned, tc[0].QuantityType)
	require.Equal(t, 85.5, tc[0].Value)
	require.Equal(t, "kcal", tc[0].Unit)
	require.Equal(t, "samsung_health", tc[0].SourceSlug)
	require.Equal(t, time.Date(2026, 3, 2, 1, 0, 0, 0, time.UTC), tc[0].EndDate)

	bm := mapOne(t, lines(t)["bm-1"]).QuantitySamples
	require.Len(t, bm, 1)
	require.Equal(t, model.QTBasalMetabolicRate, bm[0].QuantityType)
	require.Equal(t, 1650.0, bm[0].Value)
	require.Equal(t, bm[0].StartDate, bm[0].EndDate, "an instant")
	v, unit, err := model.ToStorageUnit(bm[0].QuantityType, bm[0].Value, bm[0].Unit)
	require.NoError(t, err)
	require.Equal(t, "kcal/d", unit)
	require.Equal(t, 1650.0, v)
}

func TestSourceSlug(t *testing.T) {
	require.Equal(t, "dexcom", SourceSlug("com.dexcom.g7"))
	require.Equal(t, "xiaomi", SourceSlug("com.xiaomi.wearable"), "Mi Fitness")
	require.Equal(t, "xiaomi", SourceSlug("com.mi.health"), "Mi Health")
	require.Equal(t, "xiaomi", SourceSlug("com.xiaomi.hm.health"), "Zepp Life")
	require.Equal(t, "zepp", SourceSlug("com.huami.watch.hmwatchmanager"), "Zepp, for Amazfit")
	require.Equal(t, "ringconn", SourceSlug("com.gdjztech.ringconn"))
	require.Equal(t, "health_connect", SourceSlug(""))
	require.Equal(t, "com_example_app", SourceSlug("com.example.app"))
}

func TestParseOffset(t *testing.T) {
	for in, want := range map[string]int{"Z": 0, "+02:00": 120, "-05:30": -330} {
		got, ok := parseOffset(in)
		require.True(t, ok, in)
		require.Equal(t, want, got)
	}
	_, ok := parseOffset("Europe/Paris")
	require.False(t, ok)
}

// TestMapBiomarkerRecords pins the simple records of the biomarkers work: the
// name, the unit, the value, and the metadata each one keeps.
func TestMapBiomarkerRecords(t *testing.T) {
	at := time.Date(2026, 5, 4, 6, 30, 0, 0, time.UTC)
	start := time.Date(2026, 5, 4, 8, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 4, 9, 0, 0, 0, time.UTC)
	instantCases := []struct {
		recordType string
		fields     map[string]any
		qt, unit   string
		value      float64
		md         map[string]any
	}{
		{"Vo2Max", map[string]any{"vo2MillilitersPerMinuteKilogram": 45.0, "measurementMethod": "cooper_test"},
			"vo2_max", "mL/kg/min", 45, map[string]any{"measurement_method": "cooper_test"}},
		{"Vo2Max", map[string]any{"vo2MillilitersPerMinuteKilogram": 45.0, "measurementMethod": "other"},
			"vo2_max", "mL/kg/min", 45, nil},
		{"BasalBodyTemperature", map[string]any{"temperatureCelsius": 36.4, "measurementLocation": "mouth"},
			"basal_body_temperature", "celsius", 36.4, map[string]any{"measurement_location": "mouth"}},
	}
	for _, tc := range instantCases {
		t.Run(tc.recordType, func(t *testing.T) {
			line := map[string]any{
				"recordType": tc.recordType, "metadata": map[string]any{"id": "b-1"}, "time": "2026-05-04T06:30:00Z",
			}
			for k, v := range tc.fields {
				line[k] = v
			}
			res := mapOne(t, line)
			require.Len(t, res.QuantitySamples, 1)
			s := res.QuantitySamples[0]
			require.Equal(t, tc.qt, s.QuantityType)
			require.Equal(t, tc.unit, s.Unit)
			require.Equal(t, tc.value, s.Value)
			require.Equal(t, at, s.StartDate)
			for k, v := range tc.md {
				require.Equal(t, v, s.Metadata[k])
			}
			if tc.md == nil {
				require.NotContains(t, s.Metadata, "measurement_method")
			}
		})
	}
	for _, tc := range []struct {
		recordType, field string
		v                 float64
		qt, unit          string
	}{
		{"FloorsClimbed", "floors", 3.5, "flights_climbed", "count"},
		{"WheelchairPushes", "count", 120, "push_count", "count"},
		{"ElevationGained", "elevationMeters", 42, "elevation_gain", "m"},
	} {
		t.Run(tc.recordType, func(t *testing.T) {
			res := mapOne(t, map[string]any{
				"recordType": tc.recordType, "metadata": map[string]any{"id": "b-2"},
				"startTime": "2026-05-04T08:00:00Z", "endTime": "2026-05-04T09:00:00Z", tc.field: tc.v,
			})
			require.Len(t, res.QuantitySamples, 1)
			s := res.QuantitySamples[0]
			require.Equal(t, tc.qt, s.QuantityType)
			require.Equal(t, tc.unit, s.Unit)
			require.Equal(t, tc.v, s.Value)
			require.Equal(t, start, s.StartDate)
			require.Equal(t, end, s.EndDate)
		})
	}
}

// seriesLine is a series record with the given points.
func seriesLine(recordType, id string, points ...map[string]any) map[string]any {
	samples := make([]any, len(points))
	for i, p := range points {
		samples[i] = p
	}
	return map[string]any{
		"recordType": recordType, "metadata": map[string]any{"id": id, "dataOrigin": "com.example.app"},
		"startTime": "2026-05-04T10:00:00Z", "endTime": "2026-05-04T10:10:00Z", "samples": samples,
	}
}

// TestMapSeriesRecords: each point of a series record is a sample of its own
// name and unit, and a zero cadence is no reading.
func TestMapSeriesRecords(t *testing.T) {
	p := func(field string, v float64) map[string]any {
		return map[string]any{"time": "2026-05-04T10:00:00Z", field: v}
	}
	p2 := func(field string, v float64) map[string]any {
		return map[string]any{"time": "2026-05-04T10:01:00Z", field: v}
	}
	for _, tc := range []struct {
		recordType, field string
		in                []float64
		qt, unit          string
		want              []float64
		indexes           []string
	}{
		{"StepsCadence", "rate", []float64{168, 0}, "step_cadence", "count/min", []float64{168}, []string{"s-1_0"}},
		{"CyclingPedalingCadence", "revolutionsPerMinute", []float64{85}, "cycling_cadence", "count/min", []float64{85}, []string{"s-1_0"}},
		{"CyclingPedalingCadence", "revolutionsPerMinute", []float64{0, 85}, "cycling_cadence", "count/min", []float64{85}, []string{"s-1_1"}},
		{"Power", "powerWatts", []float64{210, 0}, "exercise_power", "W", []float64{210, 0}, []string{"s-1_0", "s-1_1"}},
		{"Speed", "speedMetersPerSecond", []float64{3.1}, "exercise_speed", "m/s", []float64{3.1}, []string{"s-1_0"}},
		{"HeartRate", "beatsPerMinute", []float64{61, 0}, "heart_rate", "bpm", []float64{61, 0}, []string{"s-1_0", "s-1_1"}},
	} {
		t.Run(tc.recordType, func(t *testing.T) {
			points := []map[string]any{p(tc.field, tc.in[0])}
			if len(tc.in) > 1 {
				points = append(points, p2(tc.field, tc.in[1]))
			}
			res := mapOne(t, seriesLine(tc.recordType, "s-1", points...))
			require.Len(t, res.QuantitySamples, len(tc.want))
			for i, s := range res.QuantitySamples {
				require.Equal(t, tc.qt, s.QuantityType)
				require.Equal(t, tc.unit, s.Unit)
				require.Equal(t, tc.want[i], s.Value)
				require.Equal(t, tc.indexes[i], s.ExternalID)
				require.False(t, s.Replaceable)
				require.Equal(t, tc.recordType, s.Metadata["record_type"])
			}
		})
	}

	t.Run("a series of zero cadences stores nothing", func(t *testing.T) {
		res := mapOne(t, seriesLine("StepsCadence", "s-2", p("rate", 0)))
		require.Equal(t, model.MapResult{}, res)
	})
	t.Run("an unreadable time names the record type", func(t *testing.T) {
		_, err := New().Map(connector.RawRecord{UserID: testUser, Provider: Slug,
			Fields: seriesLine("Power", "s-3", map[string]any{"time": "later", "powerWatts": 100})})
		require.ErrorContains(t, err, "Power s-3 sample 0")
	})
}

// TestSeriesSentTwice: the same cadence record mapped twice gives the same
// content hashes in the same order.
func TestSeriesSentTwice(t *testing.T) {
	line := func() map[string]any {
		return seriesLine("StepsCadence", "s-4",
			map[string]any{"time": "2026-05-04T10:00:00Z", "rate": 168.0},
			map[string]any{"time": "2026-05-04T10:00:30Z", "rate": 171.0})
	}
	first, second := mapOne(t, line()), mapOne(t, line())
	require.Len(t, first.QuantitySamples, 2)
	require.Len(t, second.QuantitySamples, 2)
	for i := range first.QuantitySamples {
		require.Equal(t, first.QuantitySamples[i].ContentHash, second.QuantitySamples[i].ContentHash)
	}
	require.NotEqual(t, first.QuantitySamples[0].ContentHash, first.QuantitySamples[1].ContentHash)
}

// skinLine is a SkinTemperature record whose deltas are 0.2 and 0.4 over a
// baseline of 33.0, measured at the wrist.
func skinLine(id string) map[string]any {
	return map[string]any{
		"recordType": "SkinTemperature", "metadata": map[string]any{"id": id, "dataOrigin": "com.example.app"},
		"startTime": "2026-05-04T01:00:00Z", "endTime": "2026-05-04T07:00:00Z",
		"baselineCelsius": 33.0, "measurementLocation": "wrist",
		"deltas": []any{
			map[string]any{"time": "2026-05-04T02:00:00Z", "deltaCelsius": 0.2},
			map[string]any{"time": "2026-05-04T03:00:00Z", "deltaCelsius": 0.4},
		},
	}
}

// TestMapSkinTemperature: the mean of the deltas is one deviation over the
// span, and with a baseline each delta is also one absolute point.
func TestMapSkinTemperature(t *testing.T) {
	start := time.Date(2026, 5, 4, 1, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 4, 7, 0, 0, 0, time.UTC)

	res := mapOne(t, skinLine("sk-1"))
	require.Len(t, res.QuantitySamples, 3)
	dev := res.QuantitySamples[0]
	require.Equal(t, "body_temperature_deviation", dev.QuantityType)
	require.Equal(t, "celsius", dev.Unit)
	require.InDelta(t, 0.3, dev.Value, 1e-9)
	require.Equal(t, "sk-1", dev.ExternalID)
	require.Equal(t, start, dev.StartDate)
	require.Equal(t, end, dev.EndDate)
	require.True(t, dev.Replaceable)
	require.Equal(t, "wrist", dev.Metadata["measurement_location"])
	require.Equal(t, 33.0, dev.Metadata["baseline_celsius"])
	require.Equal(t, "SkinTemperature", dev.Metadata["record_type"])

	for i, want := range []float64{33.2, 33.4} {
		p := res.QuantitySamples[1+i]
		require.Equal(t, "skin_temperature", p.QuantityType)
		require.Equal(t, "celsius", p.Unit)
		require.InDelta(t, want, p.Value, 1e-9)
		require.Equal(t, "sk-1_"+string(rune('0'+i)), p.ExternalID)
		require.Equal(t, time.Date(2026, 5, 4, 2+i, 0, 0, 0, time.UTC), p.StartDate)
		require.Equal(t, p.StartDate, p.EndDate)
		require.False(t, p.Replaceable)
		require.False(t, p.SupersedeMoved)
		require.Equal(t, "wrist", p.Metadata["measurement_location"])
		require.NotContains(t, p.Metadata, "baseline_celsius")
	}
	require.NotEqual(t, res.QuantitySamples[1].ContentHash, res.QuantitySamples[2].ContentHash)

	t.Run("no baseline gives the deviation only", func(t *testing.T) {
		l := skinLine("sk-2")
		delete(l, "baselineCelsius")
		res := mapOne(t, l)
		require.Len(t, res.QuantitySamples, 1)
		require.Equal(t, "body_temperature_deviation", res.QuantitySamples[0].QuantityType)
		require.NotContains(t, res.QuantitySamples[0].Metadata, "baseline_celsius")
	})
	t.Run("no deltas gives no record and no error", func(t *testing.T) {
		l := skinLine("sk-3")
		l["deltas"] = []any{}
		require.Equal(t, model.MapResult{}, mapOne(t, l))
		delete(l, "deltas")
		require.Equal(t, model.MapResult{}, mapOne(t, l))
	})
	t.Run("a delta without a value is ignored", func(t *testing.T) {
		l := skinLine("sk-4")
		l["deltas"] = []any{
			map[string]any{"time": "2026-05-04T02:00:00Z"},
			map[string]any{"time": "2026-05-04T03:00:00Z", "deltaCelsius": 0.4},
		}
		res := mapOne(t, l)
		require.Len(t, res.QuantitySamples, 2)
		require.InDelta(t, 0.4, res.QuantitySamples[0].Value, 1e-9)
		require.Equal(t, "sk-4_1", res.QuantitySamples[1].ExternalID, "the index is the one of the line")
		l["deltas"] = []any{map[string]any{"time": "2026-05-04T02:00:00Z"}}
		require.Equal(t, model.MapResult{}, mapOne(t, l))
	})
	t.Run("an unknown location is not kept", func(t *testing.T) {
		l := skinLine("sk-5")
		l["measurementLocation"] = "unknown"
		for _, s := range mapOne(t, l).QuantitySamples {
			require.NotContains(t, s.Metadata, "measurement_location")
		}
	})
	t.Run("an unreadable time names the record type and the index", func(t *testing.T) {
		l := skinLine("sk-6")
		l["deltas"] = []any{
			map[string]any{"time": "2026-05-04T02:00:00Z", "deltaCelsius": 0.2},
			map[string]any{"time": "later", "deltaCelsius": 0.4},
		}
		_, err := New().Map(connector.RawRecord{UserID: testUser, Provider: Slug, Fields: l})
		require.ErrorContains(t, err, "SkinTemperature sk-6 delta 1")
	})
	t.Run("an unreadable span is an error", func(t *testing.T) {
		l := skinLine("sk-7")
		l["endTime"] = "never"
		_, err := New().Map(connector.RawRecord{UserID: testUser, Provider: Slug, Fields: l})
		require.ErrorContains(t, err, "startTime and endTime are required")
	})
}

// TestSkinTemperatureEdited: the same record with other deltas replaces the
// stored deviation (same hash, replaceable) and the points keep their own
// identity.
func TestSkinTemperatureEdited(t *testing.T) {
	edited := skinLine("sk-8")
	edited["deltas"] = []any{
		map[string]any{"time": "2026-05-04T02:00:00Z", "deltaCelsius": 0.6},
		map[string]any{"time": "2026-05-04T03:00:00Z", "deltaCelsius": 0.8},
	}
	a, b := mapOne(t, skinLine("sk-8")), mapOne(t, edited)
	require.Equal(t, a.QuantitySamples[0].ContentHash, b.QuantitySamples[0].ContentHash)
	require.True(t, b.QuantitySamples[0].Replaceable)
	require.InDelta(t, 0.7, b.QuantitySamples[0].Value, 1e-9)
	require.NotEqual(t, a.QuantitySamples[1].ContentHash, b.QuantitySamples[1].ContentHash)
}

func TestMapActivityIntensity(t *testing.T) {
	line := func(kind string, end string) map[string]any {
		return map[string]any{
			"recordType": "ActivityIntensity", "metadata": map[string]any{"id": "ai-1"},
			"startTime": "2026-05-04T10:00:00Z", "endTime": end, "activityIntensityType": kind,
		}
	}
	for kind, qt := range map[string]string{"moderate": "moderate_activity_time", "vigorous": "vigorous_activity_time"} {
		res := mapOne(t, line(kind, "2026-05-04T10:25:00Z"))
		require.Len(t, res.QuantitySamples, 1, kind)
		s := res.QuantitySamples[0]
		require.Equal(t, qt, s.QuantityType)
		require.Equal(t, "min", s.Unit)
		require.Equal(t, 25.0, s.Value)
		require.Equal(t, "ai-1", s.ExternalID)
		require.True(t, s.Replaceable)
		require.Equal(t, time.Date(2026, 5, 4, 10, 25, 0, 0, time.UTC), s.EndDate)
	}
	require.Equal(t, 1.5, mapOne(t, line("moderate", "2026-05-04T10:01:30Z")).QuantitySamples[0].Value, "not rounded")
	for _, kind := range []string{"", "unknown", "light"} {
		require.Equal(t, model.MapResult{}, mapOne(t, line(kind, "2026-05-04T10:25:00Z")), kind)
	}
	require.Equal(t, model.MapResult{}, mapOne(t, line("moderate", "2026-05-04T10:00:00Z")), "a span of 0")
	_, err := New().Map(connector.RawRecord{UserID: testUser, Provider: Slug, Fields: line("moderate", "2026-05-04T09:00:00Z")})
	require.ErrorContains(t, err, "endTime is before startTime")
}

func TestMapMindfulnessSession(t *testing.T) {
	line := func(kind string) map[string]any {
		return map[string]any{
			"recordType": "MindfulnessSession", "metadata": map[string]any{"id": "ms-1", "dataOrigin": "com.example.calm"},
			"startTime": "2026-05-04T06:00:00Z", "endTime": "2026-05-04T06:10:00Z", "startZoneOffset": "+02:00",
			"mindfulnessSessionType": kind, "title": "Morning secret title", "notes": "private note text",
		}
	}
	res := mapOne(t, line("breathing"))
	require.Len(t, res.CategorySamples, 1)
	s := res.CategorySamples[0]
	require.Equal(t, "mindful_session", s.CategoryType)
	require.Equal(t, 0, s.ValueInt)
	require.Equal(t, "breathing", s.ValueLabel)
	require.Equal(t, "ms-1", s.ExternalID)
	require.Equal(t, time.Date(2026, 5, 4, 6, 0, 0, 0, time.UTC), s.StartDate)
	require.Equal(t, time.Date(2026, 5, 4, 6, 10, 0, 0, time.UTC), s.EndDate)
	require.Equal(t, "Etc/GMT-2", s.Metadata["timezone"])
	for k, v := range s.Metadata {
		require.NotContains(t, k, "title")
		require.NotContains(t, k, "notes")
		require.NotContains(t, fmt.Sprint(v), "secret")
		require.NotContains(t, fmt.Sprint(v), "private")
	}
	require.True(t, s.Replaceable, "an edited session replaces the stored one")
	require.Empty(t, mapOne(t, line("unknown")).CategorySamples[0].ValueLabel)
	require.Empty(t, mapOne(t, line("")).CategorySamples[0].ValueLabel)
	require.Equal(t, "meditation", mapOne(t, line("meditation")).CategorySamples[0].ValueLabel)
}

// TestMapCycleRecords pins the category records of the cycle: the name, the
// value, the label and the metadata each one keeps.
func TestMapCycleRecords(t *testing.T) {
	instantLine := func(recordType string, fields map[string]any) map[string]any {
		l := map[string]any{"recordType": recordType, "metadata": map[string]any{"id": "c-1"}, "time": "2026-05-04T06:30:00Z"}
		for k, v := range fields {
			l[k] = v
		}
		return l
	}
	at := time.Date(2026, 5, 4, 6, 30, 0, 0, time.UTC)

	t.Run("MenstruationPeriod", func(t *testing.T) {
		res := mapOne(t, map[string]any{
			"recordType": "MenstruationPeriod", "metadata": map[string]any{"id": "c-1"},
			"startTime": "2026-05-01T00:00:00Z", "endTime": "2026-05-05T00:00:00Z",
		})
		require.Len(t, res.CategorySamples, 1)
		s := res.CategorySamples[0]
		require.Equal(t, "menstrual_period", s.CategoryType)
		require.Equal(t, 0, s.ValueInt)
		require.Empty(t, s.ValueLabel)
		require.Equal(t, time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC), s.StartDate)
		require.Equal(t, time.Date(2026, 5, 5, 0, 0, 0, 0, time.UTC), s.EndDate)
		require.True(t, s.Replaceable, "a period an app extends day by day keeps its latest end")
	})

	t.Run("SexualActivity", func(t *testing.T) {
		s := mapOne(t, instantLine("SexualActivity", map[string]any{"protectionUsed": "protected"})).CategorySamples[0]
		require.Equal(t, "sexual_activity", s.CategoryType)
		require.Equal(t, 0, s.ValueInt)
		require.Equal(t, at, s.StartDate)
		require.Equal(t, "protected", s.Metadata["protection_used"])
		for _, v := range []string{"unknown", ""} {
			s = mapOne(t, instantLine("SexualActivity", map[string]any{"protectionUsed": v})).CategorySamples[0]
			require.NotContains(t, s.Metadata, "protection_used", v)
		}
	})

	t.Run("OvulationTest", func(t *testing.T) {
		for word, want := range map[string]struct {
			value int
			label string
		}{
			"negative": {1, "negative"}, "positive": {2, "luteinizing_hormone_surge"},
			"inconclusive": {3, "indeterminate"}, "high": {4, "estrogen_surge"}, "other": {0, ""},
		} {
			s := mapOne(t, instantLine("OvulationTest", map[string]any{"result": word})).CategorySamples[0]
			require.Equal(t, "ovulation_test_result", s.CategoryType, word)
			require.Equal(t, want.value, s.ValueInt, word)
			require.Equal(t, want.label, s.ValueLabel, word)
			require.Equal(t, word, s.Metadata["result"], word)
		}
	})

	t.Run("CervicalMucus", func(t *testing.T) {
		for word, want := range map[string]struct {
			value int
			label string
		}{
			"dry": {1, "dry"}, "sticky": {2, "sticky"}, "creamy": {3, "creamy"}, "watery": {4, "watery"},
			"egg_white": {5, "egg_white"}, "unusual": {0, "unusual"}, "unknown": {0, ""}, "": {0, ""},
		} {
			s := mapOne(t, instantLine("CervicalMucus", map[string]any{"appearance": word, "sensation": "light"})).CategorySamples[0]
			require.Equal(t, "cervical_mucus_quality", s.CategoryType, word)
			require.Equal(t, want.value, s.ValueInt, word)
			require.Equal(t, want.label, s.ValueLabel, word)
			require.Equal(t, "light", s.Metadata["sensation"], word)
		}
		s := mapOne(t, instantLine("CervicalMucus", map[string]any{"appearance": "dry", "sensation": "unknown"})).CategorySamples[0]
		require.NotContains(t, s.Metadata, "sensation")
	})

	t.Run("instant records are never replaceable", func(t *testing.T) {
		for recordType, fields := range map[string]map[string]any{
			"SexualActivity": {}, "OvulationTest": {"result": "negative"}, "CervicalMucus": {"appearance": "dry"},
			"MenstruationFlow": {"flow": "heavy"}, "IntermenstrualBleeding": {},
		} {
			s := mapOne(t, instantLine(recordType, fields)).CategorySamples[0]
			require.False(t, s.Replaceable, recordType)
		}
	})

	t.Run("first write wins, like the flow", func(t *testing.T) {
		a := mapOne(t, instantLine("OvulationTest", map[string]any{"result": "negative"})).CategorySamples[0]
		b := mapOne(t, instantLine("OvulationTest", map[string]any{"result": "positive"})).CategorySamples[0]
		require.Equal(t, a.ContentHash, b.ContentHash)
	})
}

// TestMenstruationHashKeys pins what the category hash is made of, so that
// the builder the category records share keeps the stored rows of the flow and
// the bleeding as they were.
func TestMenstruationHashKeys(t *testing.T) {
	for recordType, ct := range map[string]string{"MenstruationFlow": "menstrual_flow", "IntermenstrualBleeding": "intermenstrual_bleeding"} {
		s := mapOne(t, map[string]any{
			"recordType": recordType, "metadata": map[string]any{"id": "m-1", "dataOrigin": "com.example.cycles"},
			"time": "2026-05-04T06:30:00Z", "flow": "heavy",
		}).CategorySamples[0]
		require.Equal(t, model.ComputeContentHash(map[string]string{
			"user_id": testUser, "provider": Slug, "category_type": ct, "external_id": "m-1",
			"start_date": "2026-05-04T06:30:00Z",
		}), s.ContentHash, recordType)
		require.Equal(t, "com.example.cycles", s.SourceName)
		require.Equal(t, s.StartDate, s.EndDate)
	}
}
