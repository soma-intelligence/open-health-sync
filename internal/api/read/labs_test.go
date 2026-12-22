// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fptr(f float64) *float64 { return &f }
func sptr(s string) *string   { return &s }

func TestLabRowFinishNamesAndNormalizes(t *testing.T) {
	for _, tc := range []struct {
		name           string
		code           string
		value          *float64
		unit           string
		meta           string
		storedNorm     *float64
		analyte, aname *string
		norm           *float64
		normUnit       *string
		comparator     *string
	}{
		{name: "stored before the catalog: normalized on read", code: "lab:loinc:1884-6", value: fptr(0.9), unit: "g/L", meta: `{}`,
			analyte: sptr("apob"), aname: sptr("Apolipoprotein B"), norm: fptr(90), normUnit: sptr("mg/dL")},
		{name: "a stored normalized value is not computed again", code: "lab:loinc:1884-6", value: fptr(0.9), unit: "g/L",
			meta: `{"normalized_unit":"mg/dL"}`, storedNorm: fptr(91),
			analyte: sptr("apob"), aname: sptr("Apolipoprotein B"), norm: fptr(91), normUnit: sptr("mg/dL")},
		{name: "a LOINC code outside the catalog", code: "lab:loinc:99999-9", value: fptr(1), unit: "g/L", meta: `{}`},
		{name: "a local code", code: "lab:local:APOB", value: fptr(0.9), unit: "g/L", meta: `{}`},
		{name: "a comparator is kept", code: "lab:loinc:3016-3", value: fptr(0.01), unit: "u[IU]/mL", meta: `{"comparator":"<"}`,
			analyte: sptr("tsh"), aname: sptr("TSH"), norm: fptr(0.01), normUnit: sptr("m[IU]/L"), comparator: sptr("<")},
		{name: "a unit with no conversion is left as sent", code: "lab:loinc:2345-7", value: fptr(5.5), unit: "mmol/l", meta: `{}`,
			analyte: sptr("glucose"), aname: sptr("Glucose")},
		{name: "no value, nothing to convert", code: "lab:loinc:2345-7", unit: "mg/dL", meta: `{}`,
			analyte: sptr("glucose"), aname: sptr("Glucose")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := labRow{code: tc.code, meta: []byte(tc.meta)}
			r.x.Value = tc.value
			r.x.NormalizedValue = tc.storedNorm
			if tc.unit != "" {
				r.x.Unit = sptr(tc.unit)
			}
			x, err := r.finish()
			require.NoError(t, err)
			assert.Equal(t, tc.analyte, x.Analyte)
			assert.Equal(t, tc.aname, x.AnalyteName)
			assert.Equal(t, tc.comparator, x.Comparator)
			assert.Equal(t, tc.value, x.Value)
			assert.Equal(t, sptrOrNil(tc.unit), x.Unit)
			if tc.norm == nil {
				assert.Nil(t, x.NormalizedValue)
			} else {
				require.NotNil(t, x.NormalizedValue)
				assert.InDelta(t, *tc.norm, *x.NormalizedValue, 1e-9)
			}
			assert.Equal(t, tc.normUnit, x.NormalizedUnit)
		})
	}
}

func sptrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// An unknown analyte key is refused before the user is looked up: the answer
// does not depend on the user existing.
func TestLabsRefusesAnUnknownAnalyte(t *testing.T) {
	_, err := Labs(context.Background(), nil, uuid.New(), uuid.New(), Query{}, LabFilter{Analyte: "nope"})
	var qe *QueryError
	require.ErrorAs(t, err, &qe)
	assert.Contains(t, qe.Msg, "nope")
	assert.Contains(t, qe.Msg, "docs/labs.md")
}
