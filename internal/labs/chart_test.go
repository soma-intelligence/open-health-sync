// SPDX-License-Identifier: AGPL-3.0-only

package labs

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// chartObs is one invented laboratory Observation with the given fields.
func chartObs(extra string) json.RawMessage {
	return json.RawMessage(`{"resourceType":"Observation","id":"o-1","status":"final",
"category":[{"coding":[{"code":"laboratory"}]}],
"code":{"coding":[{"system":"http://loinc.org","code":"2345-7","display":"Glucose"}]},
"effectiveDateTime":"2026-10-22T07:00:00Z"` + extra + `}`)
}

func one(t *testing.T, raw json.RawMessage) model.Observation {
	t.Helper()
	obs, left, err := ChartResult("u-1", "ehr", raw)
	require.NoError(t, err)
	assert.Zero(t, left)
	require.Len(t, obs, 1)
	return obs[0]
}

func TestChartResult_Values(t *testing.T) {
	num := one(t, chartObs(`,"valueQuantity":{"value":104,"unit":"mg/dL","system":"http://unitsofmeasure.org","code":"mg/dL"},"referenceRange":[{"low":{"value":70},"high":{"value":99}}]`))
	assert.Equal(t, "lab:loinc:2345-7", num.CanonicalCode)
	assert.InDelta(t, 104, *num.ValueNum, 0)
	assert.Equal(t, "mg/dL", num.UnitUCUM)
	assert.Equal(t, "ehr", num.Provider)
	assert.Equal(t, "o-1", num.ExternalID)

	for name, tc := range map[string]struct{ extra, text string }{
		"ratio":  {`,"valueRatio":{"numerator":{"value":1},"denominator":{"value":160}}`, "1:160"},
		"range":  {`,"valueRange":{"low":{"value":5},"high":{"value":10,"unit":"{cells}/[HPF]","code":"{cells}/[HPF]"}}`, "5-10 {cells}/[HPF]"},
		"coded":  {`,"valueCodeableConcept":{"coding":[{"system":"http://snomed.info/sct","code":"260385009","display":"Negative"}]}`, "Negative"},
		"string": {`,"valueString":"See note"`, "See note"},
		"bool":   {`,"valueBoolean":true`, "true"},
		"time":   {`,"valueDateTime":"2026-10-01"`, "2026-10-01"},
	} {
		t.Run(name, func(t *testing.T) {
			o := one(t, chartObs(tc.extra))
			assert.Nil(t, o.ValueNum)
			assert.Equal(t, tc.text, o.ValueText)
		})
	}

	none := one(t, chartObs(``))
	assert.Nil(t, none.ValueNum)
	assert.Empty(t, none.ValueText, "a result without a value says why")
}

func TestChartResult_Panel(t *testing.T) {
	obs, left, err := ChartResult("u-1", "ehr", json.RawMessage(`{"resourceType":"Observation","id":"p-1","status":"final",
"code":{"text":"Urinalysis"},"effectiveDateTime":"2026-10-22","component":[
{"code":{"coding":[{"system":"http://loinc.org","code":"5811-5"}]},"valueQuantity":{"value":1.02}},
{"valueString":"no code"},
{"code":{"text":"Colour"},"valueString":"Yellow"}]}`))
	require.NoError(t, err)
	assert.Equal(t, 1, left, "a component without any code")
	require.Len(t, obs, 2)
	assert.Equal(t, "p-1_1", obs[0].ExternalID)
	assert.Equal(t, "p-1_3", obs[1].ExternalID)

	obs, left, err = ChartResult("u-1", "ehr", json.RawMessage(`{"resourceType":"Observation","id":"g-1","status":"final",
"code":{"text":"Lipids"},"effectiveDateTime":"2026-10-22","hasMember":[{"reference":"Observation/x"}]}`))
	require.NoError(t, err)
	assert.Empty(t, obs, "a panel is its members")
	assert.Zero(t, left)
}

func TestChartResult_Times(t *testing.T) {
	bare := `{"resourceType":"Observation","id":"o-1","status":"final","code":{"text":"X"},"valueString":"a"`
	obs, left, err := ChartResult("u-1", "ehr", json.RawMessage(bare+`}`))
	require.NoError(t, err)
	assert.Empty(t, obs)
	assert.Equal(t, 1, left, "no time at all")

	issued := one(t, json.RawMessage(bare+`,"issued":"2026-10-23T10:00:00Z"}`))
	assert.Equal(t, time.Date(2026, 10, 23, 10, 0, 0, 0, time.UTC), issued.TS)

	zoneless := one(t, json.RawMessage(bare+`,"effectiveDateTime":"2026-10-23T10:00:00"}`))
	assert.Equal(t, time.Date(2026, 10, 23, 10, 0, 0, 0, time.UTC), zoneless.TS)

	modified := one(t, json.RawMessage(bare+`,"effectiveDateTime":"2026-10-23","meta":{"lastUpdated":"2026-10-25T10:00:00Z"}}`))
	assert.Contains(t, modified.Metadata, model.MetadataSourceModified, "a corrected result comes back after a deletion")
}

func TestChartReport(t *testing.T) {
	report := json.RawMessage(`{"resourceType":"DiagnosticReport","id":"r-1","status":"final","code":{"text":"Glucose panel"},
"effectiveDateTime":"2026-10-22T07:00:00Z","issued":"2026-10-23T10:00:00Z","performer":[{"display":"Example Lab"}]}`)
	noTime := json.RawMessage(`{"resourceType":"Observation","id":"o-2","status":"final","code":{"text":"X"},"valueString":"a"}`)
	obs, left, err := ChartReport("u-1", "ehr", report, []json.RawMessage{chartObs(`,"valueInteger":5`), noTime})
	require.NoError(t, err)
	assert.Zero(t, left)
	require.Len(t, obs, 2)
	for _, o := range obs {
		assert.Equal(t, "ehr:r-1", o.ReportID)
	}
	assert.Equal(t, time.Date(2026, 10, 22, 7, 0, 0, 0, time.UTC), obs[1].TS, "the report's time")

	_, _, err = ChartReport("u-1", "ehr", json.RawMessage(`{"resourceType":"Patient","id":"x"}`), nil)
	assert.Error(t, err)
}

func TestIsLabReport(t *testing.T) {
	for line, want := range map[string]bool{
		`{"resourceType":"DiagnosticReport","id":"r","category":[{"coding":[{"system":"http://terminology.hl7.org/CodeSystem/v2-0074","code":"LAB"}]}]}`:                   true,
		`{"resourceType":"DiagnosticReport","id":"r","category":[{"coding":[{"system":"http://terminology.hl7.org/CodeSystem/v2-0074","code":"HM"}]}]}`:                    true,
		`{"resourceType":"DiagnosticReport","id":"r","category":[{"coding":[{"system":"http://loinc.org","code":"LP29684-5"}]}],"result":[{"reference":"Observation/x"}]}`: false,
		`{"resourceType":"DiagnosticReport","id":"r","result":[{"reference":"Observation/x"}]}`:                                                                            true,
		`{"resourceType":"DiagnosticReport","id":"r"}`: false,
	} {
		assert.Equal(t, want, IsLabReport(json.RawMessage(line)), line)
	}
}
