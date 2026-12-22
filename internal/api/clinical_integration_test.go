// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/smartfhir"
	"github.com/soma-intelligence/open-health-sync/internal/fhir"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
)

// pull stores the resources of one type a sync read from the EHR, as the
// worker leaves them, and maps them.
func (e *labEnv) pull(u uuid.UUID, dataType string, lines ...string) {
	e.t.Helper()
	ctx := context.Background()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	for _, l := range lines {
		_, _ = gz.Write([]byte(strings.ReplaceAll(l, "\n", " ") + "\n"))
	}
	require.NoError(e.t, gz.Close())
	batch := uuid.NewString()
	key := rawstore.Key(e.tenantA, u, smartfhir.Slug, time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC), batch, 0)
	require.NoError(e.t, e.raw.Put(ctx, key, bytes.NewReader(buf.Bytes())))
	sum := sha256.Sum256(append([]byte(batch), buf.Bytes()...))
	e.exec(`INSERT INTO ohs_sync.raw_objects (tenant_id, user_id, provider, key, content_hash, size_bytes, batch, part, data_type)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8)`, e.tenantA, u, smartfhir.Slug, key, hex.EncodeToString(sum[:]), buf.Len(), batch, dataType)
	e.exec(`INSERT INTO ohs_sync.etl_jobs (tenant_id, user_id, provider, key) VALUES ($1, $2, $3, $4)`, e.tenantA, u, smartfhir.Slug, key)
	require.Equal(e.t, 1, e.process(nil))
}

func (e *labEnv) fhir(u uuid.UUID, path string) fhirSet {
	e.t.Helper()
	r := e.do("GET", "/v1/users/"+u.String()+"/fhir/"+path, e.keyA, nil)
	require.Equal(e.t, http.StatusOK, r.code, path+": "+string(r.body))
	var b fhirSet
	r.json(e.t, &b)
	return b
}

type fhirSet struct {
	fhirBundleJSON
	Link []struct {
		Relation string `json:"relation"`
		URL      string `json:"url"`
	} `json:"link"`
}

// next is the path of the next page below the user's FHIR base, "" on the last.
func (b fhirSet) next() string {
	for _, l := range b.Link {
		if l.Relation == "next" {
			_, path, _ := strings.Cut(l.URL, "/fhir/")
			return path
		}
	}
	return ""
}

func (b fhirSet) ids() []string {
	out := []string{}
	for _, en := range b.Entry {
		out = append(out, en.Resource["resourceType"].(string)+"/"+en.Resource["id"].(string))
	}
	return out
}

// The invented chart of one patient, as an EHR returns it.
const (
	chartCondition = `{"resourceType":"Condition","id":"cond-1","clinicalStatus":{"coding":[{"code":"active"}]},
"code":{"coding":[{"system":"http://snomed.info/sct","code":"195967001"}],"text":"Asthma"},
"subject":{"reference":"Patient/pat-1","display":"Invented Name"},"text":{"status":"generated","div":"<div>Invented Name</div>"}}`
	chartMedication = `{"resourceType":"MedicationRequest","id":"med-1","status":"active","intent":"order",
"medicationCodeableConcept":{"text":"Albuterol inhaler"},"subject":{"reference":"Patient/pat-1"},
"reasonReference":[{"reference":"Condition/cond-1"}],"requester":{"reference":"Practitioner/doc-1","display":"Dr Invented"}}`
	chartFlu = `{"resourceType":"Immunization","id":"imm-1","status":"completed","vaccineCode":{"text":"Influenza"},
"patient":{"reference":"Patient/pat-1"},"occurrenceDateTime":"2025-10-02"}`
	chartTetanus = `{"resourceType":"Immunization","id":"imm-2","status":"completed","vaccineCode":{"text":"Tetanus"},
"patient":{"reference":"Patient/pat-1"},"occurrenceDateTime":"2019-04-11"}`
	chartGlucose = `{"resourceType":"Observation","id":"glu-1","status":"final","category":[{"coding":[{"code":"laboratory"}]}],
"code":{"coding":[{"system":"http://loinc.org","code":"2345-7","display":"Glucose"}]},"subject":{"reference":"Patient/pat-1"},
"effectiveDateTime":"2026-09-22T07:00:00Z","valueQuantity":{"value":104,"unit":"mg/dL","system":"http://unitsofmeasure.org","code":"mg/dL"}}`
	chartLabReport = `{"resourceType":"DiagnosticReport","id":"rep-1","status":"final",
"category":[{"coding":[{"system":"http://terminology.hl7.org/CodeSystem/v2-0074","code":"LAB"}]}],
"code":{"coding":[{"system":"http://loinc.org","code":"24323-8"}],"text":"Metabolic panel"},"subject":{"reference":"Patient/pat-1"},
"effectiveDateTime":"2026-09-22T07:00:00Z","result":[{"reference":"Observation/glu-1"}],"conclusion":"No finding"}`
	chartImaging = `{"resourceType":"DiagnosticReport","id":"rep-2","status":"final",
"category":[{"coding":[{"system":"http://terminology.hl7.org/CodeSystem/v2-0074","code":"RAD"}]}],
"code":{"text":"Chest X-ray"},"subject":{"reference":"Patient/pat-1"},"effectiveDateTime":"2026-08-10T10:00:00Z"}`
	chartSmoking = `{"resourceType":"Observation","id":"smo-1","status":"final","category":[{"coding":[{"code":"social-history"}]}],
"code":{"coding":[{"system":"http://loinc.org","code":"72166-2"}],"text":"Tobacco smoking status"},"subject":{"reference":"Patient/pat-1"},
"effectiveDateTime":"2026-09-01T09:00:00Z","valueCodeableConcept":{"coding":[{"system":"http://snomed.info/sct","code":"266919005"}],"text":"Never smoker"}}`
	chartHeartRate = `{"resourceType":"Observation","id":"hr-1","status":"final","category":[{"coding":[{"code":"vital-signs"}]}],
"code":{"coding":[{"system":"http://loinc.org","code":"8867-4"}]},"subject":{"reference":"Patient/pat-1"},
"effectiveDateTime":"2026-09-01T09:00:00Z","valueQuantity":{"value":61,"unit":"/min","system":"http://unitsofmeasure.org","code":"/min"}}`
)

func (e *labEnv) pullChart(u uuid.UUID) {
	e.t.Helper()
	e.pull(u, smartfhir.DataTypeCondition, chartCondition)
	e.pull(u, smartfhir.DataTypeMedicationRequest, chartMedication)
	e.pull(u, smartfhir.DataTypeImmunization, chartFlu, chartTetanus)
	e.pull(u, smartfhir.DataTypeDiagnosticReport, chartImaging,
		`{"resourceType":"Bundle","type":"collection","entry":[{"resource":`+chartLabReport+`},{"resource":`+chartGlucose+`}]}`)
	e.pull(u, smartfhir.DataTypeObservation, chartSmoking, chartHeartRate, chartGlucose)
}

func TestClinicalRecordsFHIR(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		name := map[bool]string{false: "clear", true: "sealed"}[sealed]
		t.Run(name, func(t *testing.T) { testClinicalRecordsFHIR(t, sealed) })
	}
}

func testClinicalRecordsFHIR(t *testing.T, sealed bool) {
	e := newLabEnv(t, sealed)
	u, other := e.newUser("patient"), e.newUser("other")
	e.pullChart(u)
	base := "/v1/users/" + u.String() + "/fhir/"

	// A state is a resource of its own, about the user and nobody named.
	conds := e.fhir(u, "Condition")
	require.Len(t, conds.Entry, 1)
	cond := conds.Entry[0].Resource
	condID := cond["id"].(string)
	assert.True(t, strings.HasPrefix(condID, "ehr-"), condID)
	assert.Equal(t, map[string]any{"reference": "Patient/" + u.String()}, cond["subject"])
	assert.NotContains(t, mustJSON(t, cond), "Invented Name")
	assert.Equal(t, "Asthma", cond["code"].(map[string]any)["text"])
	assert.Equal(t, publicURL+"/v1/users/"+u.String()+"/fhir/Condition/"+condID, conds.Entry[0].FullURL)
	r := e.do("GET", base+"Condition/"+condID, e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	assert.Equal(t, "application/fhir+json", strings.Split(r.header.Get("Content-Type"), ";")[0])
	assert.JSONEq(t, mustJSON(t, cond), string(r.body))

	// A reference to a resource held is that resource; any other keeps its name
	// and the source's own reference.
	med := e.fhir(u, "MedicationRequest").Entry[0].Resource
	assert.Equal(t, "Condition/"+condID, med["reasonReference"].([]any)[0].(map[string]any)["reference"])
	assert.Equal(t, "Dr Invented", med["requester"].(map[string]any)["display"])
	assert.NotContains(t, med["requester"], "reference")

	// Events are searched by their time, states are not.
	assert.Len(t, e.fhir(u, "Immunization").Entry, 2)
	recent := e.fhir(u, "Immunization?start=2025-01-01")
	require.Len(t, recent.Entry, 1)
	assert.Contains(t, mustJSON(t, recent.Entry[0].Resource), "Influenza")
	assert.Equal(t, http.StatusBadRequest, e.do("GET", base+"Condition?start=2025-01-01", e.keyA, nil).code)
	assert.Empty(t, e.fhir(u, "Procedure").Entry)
	assert.Empty(t, e.fhir(u, "AllergyIntolerance").Entry)

	// Reports: the laboratory one points at the result an app reads as a lab.
	labsOnly := e.fhir(u, "DiagnosticReport?category=LAB")
	require.Len(t, labsOnly.Entry, 1)
	results := labsOnly.Entry[0].Resource["result"].([]any)
	require.Len(t, results, 1)
	glucose := results[0].(map[string]any)["reference"].(string)
	assert.True(t, strings.HasPrefix(glucose, "Observation/lab-"), glucose)
	r = e.do("GET", base+glucose, e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	assert.Contains(t, string(r.body), `"2345-7"`)
	assert.Len(t, e.fhir(u, "DiagnosticReport?category="+url.QueryEscape("http://terminology.hl7.org/CodeSystem/v2-0074|RAD")).Entry, 1)
	assert.Empty(t, e.fhir(u, "DiagnosticReport?category=CT").Entry)
	assert.Len(t, e.fhir(u, "DiagnosticReport").Entry, 2)
	assert.Len(t, e.fhir(u, "DiagnosticReport?start=2026-09-01").Entry, 1)
	reportID := labsOnly.Entry[0].Resource["id"].(string)
	r = e.do("GET", base+"DiagnosticReport/"+reportID, e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	assert.Contains(t, string(r.body), `"conclusion":"No finding"`)

	// The labs API lists the same result once, with its report.
	ls := e.labs(u, "")
	require.Len(t, ls, 1, "read with its report and alone: one result")
	assert.Equal(t, "Observation/lab-"+fmt.Sprint(ls[0].ID), glucose)
	assert.Equal(t, 104.0, *ls[0].Value)
	assert.Equal(t, smartfhir.Slug, ls[0].Provider)
	require.NotNil(t, ls[0].ReportID)
	assert.Equal(t, "smart_fhir:rep-1", *ls[0].ReportID)

	// The other observations of a chart, by category and code.
	social := e.fhir(u, "Observation?category=social-history")
	require.Len(t, social.Entry, 1)
	assert.True(t, strings.HasPrefix(social.Entry[0].Resource["id"].(string), "ehrobs-"))
	assert.Contains(t, mustJSON(t, social.Entry[0].Resource), "Never smoker")
	assert.Equal(t, social.ids(), e.fhir(u, "Observation?code="+url.QueryEscape("http://loinc.org|72166-2")).ids())
	r = e.do("GET", base+"Observation/"+social.Entry[0].Resource["id"].(string), e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	assert.Len(t, e.fhir(u, "Observation?category=vital-signs").Entry, 1)
	assert.Len(t, e.fhir(u, "Observation").Entry, 3)

	// Another user, another tenant, a wrong type and an unknown id.
	assert.Empty(t, e.fhir(other, "Condition").Entry)
	for _, path := range []string{"/v1/users/" + other.String() + "/fhir/Condition/" + condID, base + "Procedure/" + condID,
		base + "Condition/ehr-999999", base + "Condition/cond-1", base + "DiagnosticReport/" + condID} {
		assert.Equal(t, http.StatusNotFound, e.do("GET", path, e.keyA, nil).code, path)
	}
	assert.Equal(t, http.StatusNotFound, e.do("GET", base+"Condition", e.keyB, nil).code)
	assert.Equal(t, http.StatusNotFound, e.do("GET", base+"Condition/"+condID, e.keyB, nil).code)
	for _, bad := range []string{"Condition?code=x", "Condition?_count=3", "Condition?limit=0", "Condition?cursor=nope", "Condition?cursor=chart.-1",
		"DiagnosticReport?cursor=chart.x", "Observation?cursor=chart.1"} {
		assert.Equal(t, http.StatusBadRequest, e.do("GET", base+bad, e.keyA, nil).code, bad)
	}
}

// Every page size walks $everything and the report search to the end, each
// resource once and in one order, with an app's own lab report among them.
func TestClinicalRecordsPaging(t *testing.T) {
	e := newLabEnv(t, false)
	u := e.newUser("patient")
	e.pullChart(u)
	r := e.do("POST", "/v1/users/"+u.String()+"/labs", e.keyA, lipidFixture(t))
	require.Equal(t, http.StatusAccepted, r.code, string(r.body))
	require.Equal(t, 1, e.process(nil))

	walk := func(path string) []string {
		var ids []string
		for n := 0; path != ""; n++ {
			require.Less(t, n, 40, "the walk ends")
			b := e.fhir(u, path)
			for i, en := range b.Entry {
				if en.Search.Mode == "match" {
					ids = append(ids, b.ids()[i])
				}
			}
			path = b.next()
		}
		return ids
	}
	// An uploaded report comes with each page that holds one of its results.
	once := func(path string) []string {
		return slices.DeleteFunc(walk(path), func(id string) bool {
			return strings.Contains(path, "$everything") && strings.HasPrefix(id, "DiagnosticReport/"+fhir.LabReportIDPrefix)
		})
	}
	for _, path := range []string{"Patient/" + u.String() + "/$everything", "DiagnosticReport", "Immunization", "DiagnosticReport?start=2026-01-01"} {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		whole := once(path + sep + "limit=1000")
		seen := map[string]bool{}
		for _, id := range whole {
			assert.False(t, seen[id], "%s twice in %s", id, path)
			seen[id] = true
		}
		for _, limit := range []int{1, 2, 3, 5} {
			assert.Equal(t, whole, once(fmt.Sprintf("%s%slimit=%d", path, sep, limit)), "%s limit %d", path, limit)
		}
	}
	every := map[string]int{}
	for _, id := range walk("Patient/" + u.String() + "/$everything?limit=1000") {
		kind, _, _ := strings.Cut(id, "/")
		every[kind]++
	}
	assert.Equal(t, 1, every["Condition"])
	assert.Equal(t, 1, every["MedicationRequest"])
	assert.Equal(t, 2, every["Immunization"])
	assert.Equal(t, 7, every["Observation"], "four lipids, glucose, smoking status, heart rate")
	assert.Equal(t, 3, every["DiagnosticReport"], "the uploaded one and two of the chart")
}

// The archive holds the chart as stored and as served.
func TestArchiveHoldsTheChart(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		e := newLabEnv(t, sealed)
		u := e.newUser("patient")
		e.pullChart(u)
		r := e.do("GET", "/v1/users/"+u.String()+"/archive", e.keyA, nil)
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		files := openArchive(t, r.body)

		recs := ndjsonLines(t, files["canonical/clinical-records.ndjson"])
		require.Len(t, recs, 6)
		assert.Equal(t, "Condition", recs[0]["resource_type"])
		assert.Equal(t, "Condition/cond-1", recs[0]["external_id"])
		assert.Equal(t, "Asthma", recs[0]["resource"].(map[string]any)["code"].(map[string]any)["text"])
		obs := ndjsonLines(t, files["canonical/ehr-observations.ndjson"])
		require.Len(t, obs, 1)
		assert.Equal(t, "ehr:loinc:72166-2", obs[0]["code"])

		var b fhirBundleJSON
		require.NoError(t, json.Unmarshal(files["fhir/bundle.json"], &b))
		kinds := map[string]int{}
		urls := map[string]bool{}
		for _, en := range b.Entry {
			kinds[en.Resource["resourceType"].(string)]++
			assert.False(t, urls[en.FullURL], en.FullURL)
			urls[en.FullURL] = true
		}
		assert.Equal(t, map[string]int{"Observation": 3, "Condition": 1, "MedicationRequest": 1, "Immunization": 2, "DiagnosticReport": 2}, kinds)
	}
}
