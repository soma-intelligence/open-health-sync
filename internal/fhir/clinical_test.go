// SPDX-License-Identifier: AGPL-3.0-only

package fhir

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
)

const loincCondition = `{
  "resourceType": "Condition", "id": "c-1",
  "meta": {"versionId": "7", "lastUpdated": "2026-10-02T08:00:00Z", "source": "urn:ehr",
    "profile": ["http://hl7.org/fhir/StructureDefinition/Condition"]},
  "text": {"status": "generated", "div": "<div xmlns=\"http://www.w3.org/1999/xhtml\"><b>Asthma</b></div>"},
  "clinicalStatus": {"coding": [{"system": "http://terminology.hl7.org/CodeSystem/condition-clinical", "code": "active"}]},
  "verificationStatus": {"coding": [{"system": "http://terminology.hl7.org/CodeSystem/condition-ver-status", "code": "confirmed"}]},
  "category": [{"coding": [{"system": "http://terminology.hl7.org/CodeSystem/condition-category", "code": "problem-list-item", "display": "Problem List Item"}]}],
  "code": {"coding": [{"system": "http://snomed.info/sct", "code": "195967001", "display": "Asthma"}], "text": "Asthma"},
  "subject": {"reference": "Patient/p-1", "display": "Invented Person", "identifier": {"value": "MRN-1"}},
  "encounter": {"reference": "Encounter/e-1", "display": "Office Visit"},
  "recorder": {"reference": "https://ehr.example.org/fhir/Patient/p-1", "display": "Invented Person"},
  "asserter": {"reference": "Practitioner/dr-1", "display": "Invented Doctor", "type": "Practitioner"},
  "onsetDateTime": "2019-05",
  "evidence": [{"detail": [{"reference": "Observation/sp-1"}, {"reference": "DiagnosticReport/r-1"}, {"reference": "Observation/gone"}]}]
}`

const imagingReport = `{
  "resourceType": "DiagnosticReport", "id": "r-1", "status": "final",
  "contained": [{"resourceType": "Practitioner", "id": "rad", "text": {"status": "generated", "div": "<div xmlns=\"http://www.w3.org/1999/xhtml\">x</div>"}, "name": [{"family": "Invented"}]}],
  "identifier": [{"system": "urn:oid:1.2.3.4", "value": "ACC-1"}],
  "category": [{"coding": [{"system": "http://terminology.hl7.org/CodeSystem/v2-0074", "code": "RAD", "display": "Radiology"}]}],
  "code": {"coding": [{"system": "http://loinc.org", "code": "30745-4"}], "text": "Chest X-ray"},
  "subject": {"reference": "Patient/p-1"},
  "effectivePeriod": {"start": "2026-10-01T10:00:00-07:00"},
  "performer": [{"reference": "#rad"}],
  "result": [{"reference": "Observation/glu-1"}],
  "conclusion": "No finding",
  "presentedForm": [{"contentType": "text/html", "url": "Binary/b-1", "title": "Report"}]
}`

func clinical(id int64, resource string) read.ClinicalRecord {
	var h struct{ ResourceType, ID string }
	if err := json.Unmarshal([]byte(resource), &h); err != nil {
		panic(err)
	}
	return read.ClinicalRecord{ID: id, Provider: "smart_fhir", ResourceType: h.ResourceType, ExternalID: h.ResourceType + "/" + h.ID,
		Category: "clinical", Resource: json.RawMessage(resource),
		IngestedAt: time.Date(2026, 10, 3, 4, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 10, 5, 4, 0, 0, 0, time.UTC)}
}

func clinicalPage(t *testing.T) []ClinicalResource {
	t.Helper()
	recs := []read.ClinicalRecord{clinical(12, loincCondition), clinical(15, imagingReport)}
	refs, err := ClinicalRefs(recs)
	require.NoError(t, err)
	src := func(ref string) read.SourceRef { return read.SourceRef{Provider: "smart_fhir", Ref: ref} }
	assert.ElementsMatch(t, []read.SourceRef{src("Observation/sp-1"), src("DiagnosticReport/r-1"), src("Observation/gone"), src("Observation/glu-1")}, refs,
		"only what this server can hold is looked up")
	out, err := FromClinicalRecords(testUser, recs, map[read.SourceRef]read.StoredRef{
		src("Observation/sp-1"):     {ID: 71, EHR: true},
		src("Observation/glu-1"):    {ID: 72, Lab: true},
		src("DiagnosticReport/r-1"): {ID: 15},
	})
	require.NoError(t, err)
	return out
}

func TestGoldenClinical(t *testing.T) {
	page := clinicalPage(t)
	golden(t, "condition", page[0])
	golden(t, "diagnosticreport-imaging", page[1])
	golden(t, "bundle-clinical-searchset", ClinicalSet(testBase, testBase+"/Condition", "", page[:1]))
}

func TestClinicalResource(t *testing.T) {
	page := clinicalPage(t)
	raw, err := json.Marshal(page[0])
	require.NoError(t, err)
	s := string(raw)
	for _, gone := range []string{"Invented Person", "MRN-1", "<b>", "Patient/p-1", `"versionId"`, "urn:ehr"} {
		assert.NotContains(t, s, gone)
	}
	assert.Equal(t, "Condition/ehr-12", page[0].Path())
	assert.Equal(t, map[string]any{"reference": "Patient/" + testUser.String()}, page[0].body["subject"])
	assert.Equal(t, page[0].body["subject"], page[0].body["recorder"], "the same person, named by an absolute reference")
	assert.Equal(t, map[string]any{"display": "Office Visit", "type": "Encounter",
		"identifier": map[string]any{"system": ReferenceSystem("smart_fhir"), "value": "Encounter/e-1"}}, page[0].body["encounter"],
		"a resource not held is named, not linked")
	assert.Contains(t, s, `"Observation/ehrobs-71"`)
	assert.Contains(t, s, `"DiagnosticReport/ehr-15"`)
	assert.Contains(t, s, `"value":"Observation/gone"`)

	raw, err = json.Marshal(page[1])
	require.NoError(t, err)
	s = string(raw)
	assert.Contains(t, s, `"Observation/lab-72"`)
	assert.Contains(t, s, `"#rad"`, "a contained resource stays where it is")
	assert.NotContains(t, s, "Binary/b-1", "a link only the source can answer")
	assert.NotContains(t, s, `"div"`)
	assert.Contains(t, s, `"ACC-1"`)
}

func TestClinicalResource_ContainedPatient(t *testing.T) {
	out, err := FromClinicalRecords(testUser, []read.ClinicalRecord{clinical(3, `{"resourceType":"Immunization","id":"i-1","status":"completed",
"contained":[{"resourceType":"Patient","id":"me","name":[{"family":"Invented"}]}],"patient":{"reference":"#me"},
"vaccineCode":{"text":"Influenza"},"occurrenceDateTime":"2025-10-01","doseQuantity":{"value":0.50}}`)}, nil)
	require.NoError(t, err)
	raw, err := json.Marshal(out[0])
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "Invented")
	assert.NotContains(t, string(raw), "contained")
	assert.Contains(t, string(raw), `"value":0.50`, "a decimal keeps its precision")
}

func TestClinicalTime(t *testing.T) {
	at, ok := ClinicalTime(clinical(1, imagingReport))
	require.True(t, ok)
	assert.Equal(t, time.Date(2026, 10, 1, 17, 0, 0, 0, time.UTC), at)
	at, ok = ClinicalTime(clinical(1, `{"resourceType":"Procedure","id":"p","performedDateTime":"2024-06"}`))
	require.True(t, ok)
	assert.Equal(t, time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC), at)
	_, ok = ClinicalTime(clinical(1, `{"resourceType":"Immunization","id":"p","occurrenceString":"as a child"}`))
	assert.False(t, ok)
	_, ok = ClinicalTime(clinical(1, loincCondition))
	assert.False(t, ok, "a condition is a state")
}

func TestParseClinicalID(t *testing.T) {
	id, ok := ParseClinicalID(ClinicalID(42))
	assert.True(t, ok)
	assert.Equal(t, int64(42), id)
	for _, s := range []string{"", "42", "ehr-", "ehr-0", "ehr--1", "ehrobs-4", "lab-4"} {
		_, ok := ParseClinicalID(s)
		assert.False(t, ok, s)
	}
}

func ehrObservation() read.EHRObservation {
	code, text := "8517006", "Former smoker"
	return read.EHRObservation{ID: 71, Code: "ehr:loinc:72166-2", Display: "Tobacco smoking status", Categories: []string{"social-history", "local"},
		ValueCode: &code, ValueSystem: "http://snomed.info/sct", ValueString: &text, Status: "final",
		EffectiveAt: time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC), ExternalID: "sp-1",
		Provenance: read.Provenance{Provider: "smart_fhir", IngestedAt: time.Date(2026, 10, 3, 4, 0, 0, 0, time.UTC)}}
}

func TestEHRObservation(t *testing.T) {
	x := ehrObservation()
	o := FromRecord(testUser, read.ObservationRecord{Kind: read.KindEHR, EHR: &x})
	golden(t, "observation-ehr-smoking-status", o)
	kind, _, id, ok := ParseID(o.ID)
	assert.True(t, ok)
	assert.Equal(t, read.KindEHR, kind)
	assert.Equal(t, int64(71), id)
	require.Len(t, o.Category, 1, "a category of another system is not passed as HL7's")

	v, unit := 1.1, "Hz"
	x.Code, x.Value, x.Unit, x.Comparator, x.ValueCode, x.ValueString = "ehr:urn:oid:1.2.840|HR", &v, &unit, "<", nil, nil
	o = FromEHRObservation(testUser, x)
	assert.Equal(t, []Coding{{System: "urn:oid:1.2.840", Code: "HR"}}, o.Code.Coding)
	assert.Equal(t, "<", o.ValueQuantity.Comparator)
	assert.False(t, strings.HasPrefix(o.Code.Coding[0].System, "ehr:"))
}
