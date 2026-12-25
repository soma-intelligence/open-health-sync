// SPDX-License-Identifier: AGPL-3.0-only

package applehealth

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

func TestCategoryMenstrualFlow(t *testing.T) {
	m := New()
	record := loadTestFixture(t, "category_menstrual.json")

	result, err := m.mapRecord(record, "user-123")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.CategorySamples, 1)

	s := result.CategorySamples[0]
	assert.Equal(t, "menstrual_flow", s.CategoryType)
	assert.Equal(t, 2, s.ValueInt)
	assert.Equal(t, "light", s.ValueLabel, "value 2 should map to 'light'")
	assert.Equal(t, "user-123", s.UserID)
	assert.Equal(t, "apple_health", s.Provider)
	assert.NotEmpty(t, s.ContentHash)
}

// HealthKit's HKCategoryValueAppleStandHour is stood = 0 and idle = 1.
func TestCategoryAppleStandHour(t *testing.T) {
	m := New()
	for value, label := range map[float64]string{0: "stood", 1: "idle"} {
		record := map[string]any{
			"startDate":    "2025-03-01T14:00:00Z",
			"endDate":      "2025-03-01T15:00:00Z",
			"categoryType": "HKCategoryTypeIdentifierAppleStandHour",
			"value":        value,
			"sourceName":   "Apple Watch",
			"metadata":     map[string]any{},
		}

		result, err := m.mapRecord(record, "user-123")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Len(t, result.CategorySamples, 1)

		s := result.CategorySamples[0]
		assert.Equal(t, "apple_stand_hour", s.CategoryType)
		assert.Equal(t, int(value), s.ValueInt)
		assert.Equal(t, label, s.ValueLabel)
	}
}

func TestCategoryHighHeartRateEvent(t *testing.T) {
	m := New()
	record := map[string]any{
		"startDate":    "2025-03-01T14:00:00Z",
		"endDate":      "2025-03-01T14:05:00Z",
		"categoryType": "HKCategoryTypeIdentifierHighHeartRateEvent",
		"value":        float64(0),
		"sourceName":   "Apple Watch",
		"metadata":     map[string]any{},
	}

	result, err := m.mapRecord(record, "user-123")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.CategorySamples, 1)

	s := result.CategorySamples[0]
	assert.Equal(t, "high_heart_rate_event", s.CategoryType)
}

func TestCategorySleepNotRoutedHere(t *testing.T) {
	m := New()
	record := loadTestFixture(t, "category_sleep.json")

	result, err := m.mapRecord(record, "user-123")
	require.NoError(t, err)
	require.NotNil(t, result)

	// Sleep should produce SleepPhases, not CategorySamples
	assert.Empty(t, result.CategorySamples, "sleep should not produce CategorySample")
	assert.NotEmpty(t, result.SleepPhases, "sleep should produce SleepPhase")
}

func TestCategoryUnknownType(t *testing.T) {
	m := New()
	record := map[string]any{
		"startDate":    "2025-03-01T14:00:00Z",
		"endDate":      "2025-03-01T14:05:00Z",
		"categoryType": "HKCategoryTypeIdentifierFutureType",
		"value":        float64(0),
		"metadata":     map[string]any{},
	}

	result, err := m.mapRecord(record, "user-123")
	assert.NoError(t, err)
	assert.Nil(t, result, "unknown category type should return nil")
}

func TestCategoryContentHash(t *testing.T) {
	m := New()
	record := loadTestFixture(t, "category_menstrual.json")

	result1, err := m.mapRecord(record, "user-123")
	require.NoError(t, err)

	result2, err := m.mapRecord(record, "user-123")
	require.NoError(t, err)

	assert.Equal(t, result1.CategorySamples[0].ContentHash,
		result2.CategorySamples[0].ContentHash,
		"same record must produce same hash")
}

// TestCategoriesOfTheIOS27SDK maps one line of each added category type, with
// the labels of HKCategoryValues.h.
func TestCategoriesOfTheIOS27SDK(t *testing.T) {
	cases := []struct {
		hkType string
		name   string
		value  float64
		label  string
	}{
		{"AppleWalkingSteadinessEvent", "apple_walking_steadiness_event", 1, "initial_low"},
		{"AppleWalkingSteadinessEvent", "apple_walking_steadiness_event", 2, "initial_very_low"},
		{"AppleWalkingSteadinessEvent", "apple_walking_steadiness_event", 3, "repeat_low"},
		{"AppleWalkingSteadinessEvent", "apple_walking_steadiness_event", 4, "repeat_very_low"},
		{"Contraceptive", "contraceptive", 1, "unspecified"},
		{"Contraceptive", "contraceptive", 2, "implant"},
		{"Contraceptive", "contraceptive", 3, "injection"},
		{"Contraceptive", "contraceptive", 4, "intrauterine_device"},
		{"Contraceptive", "contraceptive", 5, "intravaginal_ring"},
		{"Contraceptive", "contraceptive", 6, "oral"},
		{"Contraceptive", "contraceptive", 7, "patch"},
		{"HeadphoneAudioExposureEvent", "headphone_audio_exposure_event", 1, "seven_day_limit"},
		{"MenopausalState", "menopausal_state", 1, "menopause"},
		{"MenopausalState", "menopausal_state", 2, "perimenopause"},
		{"MenopausalState", "menopausal_state", 3, "none"},
		{"SleepApneaEvent", "sleep_apnea_event", 0, ""},
		{"HypertensionEvent", "hypertension_event", 0, ""},
		{"Pregnancy", "pregnancy", 0, ""},
		{"Lactation", "lactation", 0, ""},
	}
	for _, b := range []struct{ hk, name string }{
		{"BleedingDuringPregnancy", "bleeding_during_pregnancy"},
		{"BleedingAfterPregnancy", "bleeding_after_pregnancy"},
		{"BleedingAfterMenopause", "bleeding_after_menopause"},
	} {
		for v, label := range []string{"unspecified", "light", "medium", "heavy", "none"} {
			cases = append(cases, struct {
				hkType string
				name   string
				value  float64
				label  string
			}{b.hk, b.name, float64(v + 1), label})
		}
	}
	m := New()
	for _, c := range cases {
		t.Run(c.name+"/"+c.label, func(t *testing.T) {
			res, err := m.mapRecord(map[string]any{
				"categoryType": "HKCategoryTypeIdentifier" + c.hkType,
				"value":        c.value,
				"startDate":    "2026-01-10T14:30:00Z",
				"endDate":      "2026-01-10T14:31:00Z",
			}, "u")
			require.NoError(t, err)
			require.NotNil(t, res, "%s must map, not be skipped", c.hkType)
			require.Len(t, res.CategorySamples, 1)
			assert.Equal(t, c.name, res.CategorySamples[0].CategoryType)
			assert.Equal(t, int(c.value), res.CategorySamples[0].ValueInt)
			assert.Equal(t, c.label, res.CategorySamples[0].ValueLabel)
		})
	}
}

// TestCategoryEntryStillRunning: HealthKit ends an entry the person has not
// closed in the year 4001 (Date.distantFuture). It is stored without an end
// and marked ongoing. The closed copy has the same hash and is Replaceable, so
// it takes the place of the open one.
func TestCategoryEntryStillRunning(t *testing.T) {
	m := New()
	entryOf := func(hkType, end string) model.CategorySample {
		t.Helper()
		res, err := m.mapRecord(map[string]any{
			"categoryType": "HKCategoryTypeIdentifier" + hkType, "value": 6.0,
			"startDate": "2026-01-10T14:30:00Z", "endDate": end,
		}, "user-123")
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Len(t, res.CategorySamples, 1)
		return res.CategorySamples[0]
	}
	entry := func(end string) model.CategorySample { t.Helper(); return entryOf("Contraceptive", end) }
	start := time.Date(2026, 1, 10, 14, 30, 0, 0, time.UTC)

	open := entry("4001-01-01T00:00:00Z")
	assert.Equal(t, start, open.StartDate)
	assert.True(t, open.EndDate.IsZero(), "an open entry has no end")
	assert.Equal(t, true, open.Metadata["ongoing"])
	assert.Equal(t, "oral", open.ValueLabel)
	assert.True(t, entry("4001-01-01T00:00:00.000Z").EndDate.IsZero(), "as the Swift SDK writes it")

	closed := entry("2026-03-01T09:00:00Z")
	assert.Equal(t, time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC), closed.EndDate)
	assert.NotContains(t, closed.Metadata, "ongoing")
	want := model.ComputeContentHash(map[string]string{
		"user_id": "user-123", "provider": "apple_health", "category_type": "contraceptive",
		"start_date": "2026-01-10T14:30:00Z", "value_int": "6",
	})
	assert.Equal(t, want, closed.ContentHash, "the hash of a category sample does not change")
	assert.Equal(t, want, open.ContentHash)

	for _, hkType := range []string{"Pregnancy", "Lactation", "Contraceptive", "MenstrualFlow",
		"BleedingDuringPregnancy", "BleedingAfterPregnancy", "BleedingAfterMenopause"} {
		assert.Equal(t, entryOf(hkType, "4001-01-01T00:00:00Z").ContentHash, entryOf(hkType, "2026-03-01T09:00:00Z").ContentHash, hkType)
		assert.True(t, entryOf(hkType, "4001-01-01T00:00:00Z").Replaceable, hkType)
		assert.True(t, entryOf(hkType, "2026-03-01T09:00:00Z").Replaceable, hkType)
	}
	assert.False(t, entryOf("CervicalMucusQuality", "2026-01-10T15:30:00Z").Replaceable, "any other category sample keeps its first copy")

	// Any other end in the future stays one, for the validator to reject.
	assert.Equal(t, 4000, entry("4000-12-31T23:59:59Z").EndDate.Year())
}
