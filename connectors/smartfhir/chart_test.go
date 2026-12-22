// SPDX-License-Identifier: AGPL-3.0-only

package smartfhir

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

func mapRaw(t *testing.T, dataType, line string) model.MapResult {
	t.Helper()
	var fields map[string]any
	require.NoError(t, json.Unmarshal([]byte(line), &fields))
	r, err := New(Options{}).Map(connector.RawRecord{UserID: "u-1", Provider: Slug, DataType: dataType, Fields: fields})
	require.NoError(t, err)
	return r
}

func TestMap_ChartResource(t *testing.T) {
	r := mapRaw(t, DataTypeCondition, `{"resourceType":"Condition","id":"c-1","meta":{"lastUpdated":"2026-10-02T08:00:00Z"},
"code":{"text":"Asth\u0000ma"},"clinicalStatus":{"coding":[{"code":"active"}]}}`)
	require.Len(t, r.ClinicalRecords, 1)
	c := r.ClinicalRecords[0]
	assert.Equal(t, "Condition", c.ResourceType)
	assert.Equal(t, "Condition/c-1", c.ExternalID)
	assert.Equal(t, model.CategoryClinical, c.Category)
	assert.Equal(t, time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC), c.SourceModified)
	assert.Contains(t, string(c.Resource), `"Asthma"`, "a NUL cannot be stored in jsonb")
	assert.Contains(t, string(c.Resource), `"clinicalStatus"`, "the resource is kept whole")
	assert.Empty(t, r.Observations)
	assert.Empty(t, r.Deletions)
}

func TestMap_ChartResourceTakenBack(t *testing.T) {
	for name, line := range map[string]string{
		"status":       `{"resourceType":"Immunization","id":"i-1","status":"entered-in-error"}`,
		"verification": `{"resourceType":"AllergyIntolerance","id":"i-1","verificationStatus":{"coding":[{"code":"entered-in-error"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var head struct {
				ResourceType string `json:"resourceType"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &head))
			r := mapRaw(t, head.ResourceType, line)
			assert.Empty(t, r.ClinicalRecords)
			require.Len(t, r.Deletions, 1)
			assert.Equal(t, head.ResourceType+"/i-1", r.Deletions[0].ExternalID)
		})
	}
}

func TestMap_ChartResourceWithoutIDRefused(t *testing.T) {
	for _, fields := range []map[string]any{
		{"resourceType": "Condition"},
		{"resourceType": "Procedure", "id": "x"},
		{"resourceType": "Condition", "id": "a/b"},
	} {
		_, err := New(Options{}).Map(connector.RawRecord{DataType: DataTypeCondition, Fields: fields})
		assert.Error(t, err)
	}
}

const labReport = `{"resourceType":"DiagnosticReport","id":"dr-1","status":"final",
"category":[{"coding":[{"system":"http://terminology.hl7.org/CodeSystem/v2-0074","code":"LAB"}]}],
"code":{"coding":[{"system":"http://loinc.org","code":"24323-8","display":"Comprehensive metabolic panel"}]},
"effectiveDateTime":"2026-10-22T07:00:00Z","issued":"2026-10-23T10:00:00Z",
"result":[{"reference":"Observation/glu-1"},{"reference":"Observation/a1c-1"}]}`

func bundled(resources ...string) string {
	return `{"resourceType":"Bundle","type":"collection","entry":[{"resource":` + strings.Join(resources, `},{"resource":`) + `}]}`
}

func TestMap_LabReportWithResults(t *testing.T) {
	r := mapRaw(t, DataTypeDiagnosticReport, bundled(labReport,
		obsQty("glu-1", "laboratory", "2345-7", "Glucose", "2026-10-22T07:00:00Z", 104, "mg/dL"),
		obsQty("a1c-1", "laboratory", "4548-4", "Hemoglobin A1c", "2026-10-22T07:00:00Z", 5.9, "%"),
		`{"resourceType":"Observation","id":"bad-1","status":"entered-in-error","code":{"text":"x"}}`))
	require.Len(t, r.ClinicalRecords, 1)
	assert.Equal(t, "DiagnosticReport/dr-1", r.ClinicalRecords[0].ExternalID)
	assert.Equal(t, model.CategoryLabs, r.ClinicalRecords[0].Category)
	assert.NotContains(t, string(r.ClinicalRecords[0].Resource), "Bundle", "the report alone, as the server gave it")
	require.Len(t, r.Observations, 2)
	for _, o := range r.Observations {
		assert.Equal(t, "smart_fhir:dr-1", o.ReportID)
		assert.False(t, o.KeepReport)
	}
	require.Len(t, r.Deletions, 1)
	assert.Equal(t, "bad-1", r.Deletions[0].ExternalID)
}

// A result has one identity whether it is read with its report or alone.
func TestMap_LabResultAloneIsTheSameRecord(t *testing.T) {
	glu := obsQty("glu-1", "laboratory", "2345-7", "Glucose", "2026-10-22T07:00:00Z", 104, "mg/dL")
	with := mapRaw(t, DataTypeDiagnosticReport, bundled(labReport, glu)).Observations
	alone := mapRaw(t, DataTypeObservation, glu).Observations
	require.Len(t, with, 1)
	require.Len(t, alone, 1)
	assert.Equal(t, with[0].ExternalID, alone[0].ExternalID)
	assert.Equal(t, with[0].ContentHash, alone[0].ContentHash)
	assert.True(t, alone[0].KeepReport, "a copy without its report does not forget it")
}

func TestMap_ReportTakenBackKeepsItsResults(t *testing.T) {
	r := mapRaw(t, DataTypeDiagnosticReport, bundled(strings.Replace(labReport, `"status":"final"`, `"status":"entered-in-error"`, 1),
		obsQty("glu-1", "laboratory", "2345-7", "Glucose", "2026-10-22T07:00:00Z", 104, "mg/dL")))
	assert.Empty(t, r.ClinicalRecords)
	require.Len(t, r.Deletions, 1)
	assert.Equal(t, "DiagnosticReport/dr-1", r.Deletions[0].ExternalID)
	require.Len(t, r.Observations, 1)
	assert.Empty(t, r.Observations[0].ReportID)
}

func TestMap_ImagingReportIsClinical(t *testing.T) {
	r := mapRaw(t, DataTypeDiagnosticReport, `{"resourceType":"DiagnosticReport","id":"dr-9","status":"final",
"category":[{"coding":[{"system":"http://loinc.org","code":"LP29684-5","display":"Radiology"}]}],"code":{"text":"Chest X-ray"}}`)
	require.Len(t, r.ClinicalRecords, 1)
	assert.Equal(t, model.CategoryClinical, r.ClinicalRecords[0].Category)
	assert.Empty(t, r.Observations)
}

// The systolic and diastolic values of one Observation are two records, found
// again when the server amends or deletes it.
func TestMap_ComponentsHaveIDsOfTheirOwn(t *testing.T) {
	r := mapRaw(t, DataTypeObservation, `{"resourceType":"Observation","id":"ph-1","status":"final","code":{"text":"PHQ-2"},
"category":[{"coding":[{"code":"survey"}]}],"effectiveDateTime":"2026-10-20T09:30:00Z","component":[
{"code":{"coding":[{"system":"http://loinc.org","code":"44250-9"}]},"valueInteger":1},
{"code":{"coding":[{"system":"http://loinc.org","code":"44255-8"}]},"valueInteger":2}]}`)
	require.Len(t, r.Observations, 2)
	assert.Equal(t, "ph-1_1", r.Observations[0].ExternalID)
	assert.Equal(t, "ph-1_2", r.Observations[1].ExternalID)

	bp := mapRaw(t, DataTypeObservation, obsBP("bp-1", "2026-10-20T09:30:00Z", 128, 82))
	amended := mapRaw(t, DataTypeObservation, obsBP("bp-1", "2026-10-20T09:30:00Z", 118, 82))
	require.Len(t, bp.QuantitySamples, 2)
	assert.NotEqual(t, bp.QuantitySamples[0].ContentHash, bp.QuantitySamples[1].ContentHash)
	assert.Equal(t, bp.QuantitySamples[0].ContentHash, amended.QuantitySamples[0].ContentHash, "an amended value is the same reading")
}

func TestMap_CancelledObservation(t *testing.T) {
	vital := mapRaw(t, DataTypeObservation, strings.Replace(obsQty("hr-1", "vital-signs", "8867-4", "Heart rate", "2026-10-20T09:31:00Z", 64, "/min"),
		`"status":"final"`, `"status":"cancelled"`, 1))
	assert.Empty(t, vital.QuantitySamples)
	assert.Len(t, vital.Deletions, 1, "a measure that was not taken")

	lab := mapRaw(t, DataTypeObservation, `{"resourceType":"Observation","id":"glu-2","status":"cancelled","category":[{"coding":[{"code":"laboratory"}]}],
"code":{"coding":[{"system":"http://loinc.org","code":"2345-7"}]},"effectiveDateTime":"2026-10-20T09:31:00Z"}`)
	assert.Len(t, lab.Observations, 1, "a lab result says it was cancelled")
	assert.Empty(t, lab.Deletions)
}

// chartServer answers searches and reads from resources, "Type" or "Type/id".
func chartServer(t *testing.T, resources map[string]string) (*Connector, *[]string) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/fhir/")
		asked = append(asked, path+"?"+r.URL.RawQuery)
		body, ok := resources[path]
		switch {
		case ok:
			fmt.Fprint(w, body)
		case strings.HasSuffix(path, "/deleted"):
			w.WriteHeader(http.StatusGone)
		case strings.Contains(path, "/"):
			w.WriteHeader(http.StatusNotFound)
		default:
			fmt.Fprint(w, searchset(""))
		}
	}))
	t.Cleanup(srv.Close)
	c := New(Options{HTTPClient: srv.Client(), PageDelay: -1, Now: func() time.Time { return now }})
	require.NoError(t, c.Configure(connector.Config{KeyClientID: "x", KeyFHIRBase: srv.URL + "/fhir",
		KeyAuthorizeURL: srv.URL + "/a", KeyTokenURL: srv.URL + "/t"}))
	return c, &asked
}

func ids(objects []emitted) map[string][]string {
	out := map[string][]string{}
	for _, o := range objects {
		for _, l := range o.lines {
			day := o.day.Format(time.DateOnly)
			out[day] = append(out[day], idOf(l))
		}
	}
	return out
}

func TestFetch_ReportTakesItsResults(t *testing.T) {
	// A panel within the report, whose member the search did not return, and a
	// vital sign the report also names.
	report := strings.Replace(labReport, `"result":[`, `"result":[{"reference":"Observation/panel-1"},{"reference":"Observation/hr-1"},{"reference":"Observation/absent"},{"reference":"Observation/deleted"},`, 1)
	c, asked := chartServer(t, map[string]string{
		"Observation": searchset("",
			obsQty("glu-1", "laboratory", "2345-7", "Glucose", "2026-10-22T07:00:00Z", 104, "mg/dL"),
			obsQty("tsh-1", "laboratory", "3016-3", "TSH", "2026-10-22T07:00:00Z", 2.1, "m[IU]/L"),
			obsQty("hr-1", "vital-signs", "8867-4", "Heart rate", "2026-10-22T07:00:00Z", 64, "/min")),
		"Observation/panel-1": `{"resourceType":"Observation","id":"panel-1","status":"final","category":[{"coding":[{"code":"laboratory"}]}],
"code":{"text":"Lipids"},"hasMember":[{"reference":"Observation/ldl-1"}]}`,
		"Observation/ldl-1": obsQty("ldl-1", "laboratory", "13457-7", "LDL", "2026-10-22T07:00:00Z", 90, "mg/dL"),
		"DiagnosticReport":  searchset("", report),
	})
	var s sink
	require.NoError(t, c.Fetch(context.Background(), conn("tok"), now.Add(-14*24*time.Hour), now, &s))

	reports := s.of(DataTypeDiagnosticReport)
	assert.Equal(t, map[string][]string{"2026-10-22": {"dr-1"}}, ids(reports))
	var b reportBundle
	require.NoError(t, json.Unmarshal(reports[0].lines[0], &b))
	var got []string
	for _, e := range b.Entry {
		got = append(got, idOf(e.Resource))
	}
	assert.Equal(t, []string{"dr-1", "panel-1", "ldl-1", "glu-1"}, got, "the report first, a panel before its members")
	assert.Equal(t, map[string][]string{"2026-10-22": {"hr-1", "tsh-1"}}, ids(s.of(DataTypeObservation)),
		"a result is emitted once: with its report")
	assert.Len(t, mapRaw(t, DataTypeDiagnosticReport, string(reports[0].lines[0])).Observations, 2, "the panel has no value of its own")

	var s2 sink
	require.NoError(t, c.Fetch(context.Background(), conn("tok"), now.Add(-14*24*time.Hour), now, &s2))
	assert.Equal(t, s.objects, s2.objects, "an unchanged chart gives the same bytes")
	assert.Contains(t, *asked, "DiagnosticReport?patient="+patientID)
}

func TestFetch_OlderReports(t *testing.T) {
	old := strings.NewReplacer("dr-1", "dr-old", "2026-10-22T07", "2025-02-01T07", "2026-10-23T10", "2025-02-02T10", "glu-1", "g-old", "a1c-1", "a-old").Replace(labReport)
	late := strings.NewReplacer("dr-1", "dr-late", "2026-10-22T07", "2026-09-01T07", "2026-10-23T10", "2026-10-26T10", "glu-1", "g-late", "a1c-1", "a-late").Replace(labReport)
	c, asked := chartServer(t, map[string]string{
		"DiagnosticReport":   searchset("", old, late, `{"resourceType":"DiagnosticReport","id":"xray","status":"final","category":[{"coding":[{"code":"RAD"}]}],"code":{"text":"X-ray"}}`),
		"Observation/g-late": obsQty("g-late", "laboratory", "2345-7", "Glucose", "2026-09-01T07:00:00Z", 104, "mg/dL"),
	})
	var s sink
	require.NoError(t, c.Fetch(context.Background(), conn("tok"), now.Add(-14*24*time.Hour), now, &s))
	got := s.of(DataTypeDiagnosticReport)
	assert.Equal(t, map[string][]string{"2026-09-01": {"dr-late"}, "2026-10-27": {"dr-old", "xray"}}, ids(got),
		"the whole history, and a report issued weeks after its sample with its results")
	assert.NotContains(t, strings.Join(*asked, " "), "g-old", "the results of an old report are read by the pull of its window")
	assert.Contains(t, string(got[0].lines[0]), `"g-late"`)
}

func TestFetch_OldWindowReadsItsLabReports(t *testing.T) {
	resources := map[string]string{
		"DiagnosticReport": searchset("", labReport,
			strings.Replace(labReport, "2026-10-22T07", "2026-01-22T07", 1),
			`{"resourceType":"DiagnosticReport","id":"xray","status":"final","effectiveDateTime":"2026-10-22","category":[{"coding":[{"code":"RAD"}]}],"code":{"text":"X-ray"}}`),
		"Observation": searchset("", obsQty("glu-1", "laboratory", "2345-7", "Glucose", "2026-10-22T07:00:00Z", 104, "mg/dL")),
	}
	c, asked := chartServer(t, resources)
	var s sink
	require.NoError(t, c.Fetch(context.Background(), conn("tok"), now.Add(-20*24*time.Hour), now.Add(-3*24*time.Hour), &s))
	assert.Equal(t, map[string][]string{"2026-10-22": {"dr-1"}}, ids(s.of(DataTypeDiagnosticReport)))
	assert.Empty(t, s.of(DataTypeObservation))
	assert.Contains(t, strings.Join(*asked, " "), "DiagnosticReport?date=ge2026-10-07")
}

// A server that refuses a search by patient and date is asked for every report.
func TestFetch_OldWindowWithoutDateSearch(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/DiagnosticReport") {
			asked = append(asked, r.URL.RawQuery)
			if r.URL.Query().Has("date") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, searchset("", labReport))
			return
		}
		fmt.Fprint(w, searchset("", obsQty("glu-1", "laboratory", "2345-7", "Glucose", "2026-10-22T07:00:00Z", 104, "mg/dL")))
	}))
	defer srv.Close()
	c := New(Options{HTTPClient: srv.Client(), PageDelay: -1, Now: func() time.Time { return now }})
	require.NoError(t, c.Configure(connector.Config{KeyClientID: "x", KeyFHIRBase: srv.URL + "/fhir",
		KeyAuthorizeURL: srv.URL + "/a", KeyTokenURL: srv.URL + "/t"}))
	var s sink
	require.NoError(t, c.Fetch(context.Background(), conn("tok"), now.Add(-20*24*time.Hour), now.Add(-3*24*time.Hour), &s))
	assert.Len(t, asked, 2)
	assert.Equal(t, map[string][]string{"2026-10-22": {"dr-1"}}, ids(s.of(DataTypeDiagnosticReport)))
}

func TestRequestToken_RejectedClientIsNotTheUsersGrant(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"invalid_client"}`)
	}))
	defer srv.Close()
	c := New(Options{HTTPClient: srv.Client(), Now: func() time.Time { return now }})
	require.NoError(t, c.Configure(connector.Config{KeyClientID: "x", KeyFHIRBase: srv.URL + "/fhir",
		KeyAuthorizeURL: srv.URL + "/a", KeyTokenURL: srv.URL + "/t"}))
	_, err := c.Refresh(context.Background(), connector.Tokens{Refresh: "r"})
	assert.ErrorIs(t, err, connector.ErrClientRejected)
	assert.NotErrorIs(t, err, connector.ErrNeedsReauth)
}
