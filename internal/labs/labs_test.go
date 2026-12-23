// SPDX-License-Identifier: AGPL-3.0-only

package labs

import (
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// TestDecodeLipidPanel reads the HL7 R4 example "diagnosticreport-example-lipids"
// (Bundle "lipids"): one report, four results that take the report's
// collection time and performer, and the cholesterols normalized to mg/dL.
func TestDecodeLipidPanel(t *testing.T) {
	reports, err := Decode(load(t, "hl7-r4-diagnosticreport-example-lipids.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(reports))
	}
	rep := reports[0]
	if rep.ID != "lipids" || rep.LOINC != "24331-1" || rep.Display != "Lipid Panel" || rep.Status != StatusFinal {
		t.Fatalf("report = %+v", rep)
	}
	if rep.Performer != "Acme Laboratory, Inc" {
		t.Fatalf("performer = %q", rep.Performer)
	}
	if len(rep.Results) != 4 {
		t.Fatalf("results = %d, want 4", len(rep.Results))
	}
	collected := time.Date(2011, 3, 3, 21, 30, 0, 0, time.UTC)
	for _, r := range rep.Results {
		if r.CollectedAt == nil || !r.CollectedAt.Equal(collected) {
			t.Fatalf("%s collected = %v, want %v", r.ID, r.CollectedAt, collected)
		}
		if r.Unit != "mmol/L" || r.Status != StatusFinal || r.Performer != "Acme Laboratory, Inc" {
			t.Fatalf("result %+v", r)
		}
	}
	hdl := rep.Results[2]
	if hdl.ID != "hdlcholesterol" || hdl.LOINC != "2085-9" || hdl.Display != "Cholesterol in HDL" ||
		hdl.ReferenceLow == nil || *hdl.ReferenceLow != 1.5 || hdl.ReferenceHigh != nil {
		t.Fatalf("hdl = %+v", hdl)
	}

	obs := Observations("u1", reports)
	if len(obs) != 4 {
		t.Fatalf("observations = %d", len(obs))
	}
	byCode := map[string]int{}
	for i, o := range obs {
		byCode[o.CanonicalCode] = i
		if o.Provider != Slug || o.TypeConcept != "ehr" || o.ReportID != "lipids" || !o.Replaceable {
			t.Fatalf("observation %+v", o)
		}
		if o.ContentHash != ContentHash("u1", o.ExternalID) {
			t.Fatal("content hash is not the identity of the result")
		}
	}
	chol := obs[byCode["lab:loinc:35200-5"]]
	if chol.ValueCanonical == nil || !near(*chol.ValueCanonical, 6.3*38.665) || chol.Metadata[MetaNormalizedUnit] != "mg/dL" {
		t.Fatalf("cholesterol normalized = %v %v", chol.ValueCanonical, chol.Metadata[MetaNormalizedUnit])
	}
	// Triglycerides have no exact conversion: no normalized value.
	tg := obs[byCode["lab:loinc:35217-9"]]
	if tg.ValueCanonical != nil {
		t.Fatalf("triglyceride normalized = %v, want none", *tg.ValueCanonical)
	}
	if tg.Metadata[MetaReportDisplay] != "Lipid Panel" || tg.Metadata[MetaReferenceHigh] != 2.0 {
		t.Fatalf("triglyceride metadata = %v", tg.Metadata)
	}
}

// TestDecodeBloodExam reads the HL7 R4 example
// "diagnosticreport-example-f001-bloodexam" with the results of
// "observation-example-f001-glucose" and "observation-example-f005-hemoglobin":
// the report has no collection time, each result has its own period, the
// flags H and L, and the orderer comes from the ServiceRequest.
func TestDecodeBloodExam(t *testing.T) {
	reports, err := Decode(load(t, "hl7-r4-diagnosticreport-example-f001-bloodexam.json"))
	if err != nil {
		t.Fatal(err)
	}
	rep := reports[0]
	if rep.ID != "f001" || rep.LOINC != "58410-2" || rep.Orderer != "Dr. E. van den Broek" ||
		rep.Performer != "Burgers University Medical Centre" || rep.CollectedAt != nil {
		t.Fatalf("report = %+v", rep)
	}
	if len(rep.Results) != 2 {
		t.Fatalf("results = %d", len(rep.Results))
	}
	glu, hb := rep.Results[0], rep.Results[1]
	if glu.ID != "f001" || glu.LOINC != "15074-8" || glu.Interpretation != "H" || glu.Unit != "mmol/L" ||
		*glu.Value != 6.3 || *glu.ReferenceLow != 3.1 || *glu.ReferenceHigh != 6.2 || glu.Performer != "A. Langeveld" {
		t.Fatalf("glucose = %+v", glu)
	}
	if !glu.CollectedAt.Equal(time.Date(2013, 4, 2, 8, 30, 10, 0, time.UTC)) || glu.CollectedEnd != nil {
		t.Fatalf("glucose collected = %v %v", glu.CollectedAt, glu.CollectedEnd)
	}
	if hb.Interpretation != "L" || hb.Unit != "g/dL" || hb.CollectedEnd != nil {
		t.Fatalf("hemoglobin = %+v", hb)
	}
	obs := Observations("u1", reports)
	if obs[0].ValueCanonical == nil || !near(*obs[0].ValueCanonical, 6.3*18.0156) {
		t.Fatalf("glucose normalized = %v", obs[0].ValueCanonical)
	}
	if obs[1].ValueCanonical == nil || !near(*obs[1].ValueCanonical, 7.2) || obs[1].Metadata[MetaNormalizedUnit] != "g/dL" {
		t.Fatalf("hemoglobin normalized = %v", obs[1].ValueCanonical)
	}
	if obs[0].Metadata[MetaOrderer] != "Dr. E. van den Broek" || obs[0].Metadata[MetaInterpretation] != "H" {
		t.Fatalf("metadata = %v", obs[0].Metadata)
	}
}

func TestDecodeSimpleForm(t *testing.T) {
	body := `{"reports":[{"id":"r1","display":"Basic panel","collected_at":"2026-01-02T08:00:00Z","performer":"Lab A",
	  "results":[
	    {"id":"a","loinc":"2345-7","value":99,"unit":"mg/dL","reference_low":70,"reference_high":99,"interpretation":"N"},
	    {"id":"b","code":"COVID","system":"urn:lab","value_string":"positive","interpretation":"critical"},
	    {"id":"c","loinc":"4548-4","status":"cancelled"}
	  ]}]}`
	reports, err := Decode([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	obs := Observations("u1", reports)
	if len(obs) != 3 {
		t.Fatalf("observations = %d", len(obs))
	}
	if obs[0].ValueCanonical == nil || *obs[0].ValueCanonical != 99 {
		t.Fatalf("identity normalization = %v", obs[0].ValueCanonical)
	}
	if obs[1].CanonicalCode != "lab:local:COVID" || obs[1].ValueText != "positive" ||
		obs[1].Metadata[MetaInterpretation] != "AA" || obs[1].Metadata[MetaCritical] != true {
		t.Fatalf("string result = %+v", obs[1])
	}
	if obs[2].ValueNum != nil || obs[2].Metadata[MetaStatus] != StatusCancelled {
		t.Fatalf("cancelled = %+v", obs[2])
	}
	if obs[0].SourceName != "Lab A" || !obs[0].TS.Equal(time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("defaults = %+v", obs[0])
	}
}

func TestDecodeRejects(t *testing.T) {
	vital := `{"resourceType":"Observation","id":"bp","status":"final",
	  "category":[{"coding":[{"system":"http://terminology.hl7.org/CodeSystem/observation-category","code":"vital-signs"}]}],
	  "code":{"coding":[{"system":"http://loinc.org","code":"8867-4"}]},"effectiveDateTime":"2026-01-01T00:00:00Z","valueQuantity":{"value":60}}`
	imaging := `{"resourceType":"DiagnosticReport","id":"x","status":"final",
	  "category":[{"coding":[{"system":"http://terminology.hl7.org/CodeSystem/v2-0074","code":"RAD"}]}],
	  "code":{"text":"CT"},"result":[{"reference":"Observation/o"}]}`
	cases := []struct{ name, body, want string }{
		{"not json", `[`, "not a JSON object"},
		{"other resource", `{"resourceType":"Patient"}`, "resourceType must be"},
		{"vital signs", vital, "category must be laboratory"},
		{"no category", strings.Replace(vital, `"category"`, `"x_category"`, 1), "category laboratory is required"},
		{"imaging report", imaging, "laboratory section"},
		{"dangling result", strings.Replace(imaging, `"RAD"`, `"LAB"`, 1), "not in the upload"},
		{"unknown field", `{"reports":[],"x":1}`, "unknown field"},
		{"empty", `{"reports":[]}`, "at least one report"},
		{"no value", `{"reports":[{"id":"r","collected_at":"2026-01-01T00:00:00Z","results":[{"id":"a","loinc":"2345-7"}]}]}`, "value, value_string or value_code is required"},
		{"two values", `{"reports":[{"id":"r","collected_at":"2026-01-01T00:00:00Z","results":[{"id":"a","loinc":"2345-7","value":1,"value_string":"x"}]}]}`, "more than one"},
		{"bad loinc", `{"reports":[{"id":"r","collected_at":"2026-01-01T00:00:00Z","results":[{"id":"a","loinc":"glucose","value":1}]}]}`, "LOINC code"},
		{"bad status", `{"reports":[{"id":"r","status":"done","collected_at":"2026-01-01T00:00:00Z","results":[{"id":"a","loinc":"2345-7","value":1}]}]}`, "status must be"},
		{"bad flag", `{"reports":[{"id":"r","collected_at":"2026-01-01T00:00:00Z","results":[{"id":"a","loinc":"2345-7","value":1,"interpretation":"X"}]}]}`, "interpretation must be"},
		{"no time", `{"reports":[{"id":"r","results":[{"id":"a","loinc":"2345-7","value":1}]}]}`, "collected_at is required"},
		{"duplicate id", `{"reports":[{"id":"r","collected_at":"2026-01-01T00:00:00Z","results":[{"id":"a","loinc":"2345-7","value":1},{"id":"a","loinc":"2345-7","value":2}]}]}`, "used by another result"},
		{"range order", `{"reports":[{"id":"r","collected_at":"2026-01-01T00:00:00Z","results":[{"id":"a","loinc":"2345-7","value":1,"reference_low":5,"reference_high":1}]}]}`, "reference_low"},
		{"entered in error", strings.Replace(strings.Replace(vital, `"vital-signs"`, `"laboratory"`, 1), `"status":"final"`, `"status":"entered-in-error"`, 1), "status must be one of"},
		{"component", strings.Replace(strings.Replace(vital, `"vital-signs"`, `"laboratory"`, 1), `"valueQuantity":{"value":60}`, `"component":[{}]`, 1), "component is not supported"},
		{"value range", strings.Replace(strings.Replace(vital, `"vital-signs"`, `"laboratory"`, 1), `"valueQuantity"`, `"valueRange"`, 1), "valueRange is not supported"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Decode([]byte(c.body))
			msg, ok := IsInvalid(err)
			if !ok {
				t.Fatalf("err = %v, want an InvalidError", err)
			}
			if !strings.Contains(msg, c.want) {
				t.Fatalf("message %q does not contain %q", msg, c.want)
			}
		})
	}
}

// TestStandaloneObservation reads a single laboratory Observation: a result
// without a report, stored with no report id.
func TestStandaloneObservation(t *testing.T) {
	body := `{"resourceType":"Observation","id":"o1","status":"amended",
	  "category":[{"coding":[{"system":"http://terminology.hl7.org/CodeSystem/observation-category","code":"laboratory"}]}],
	  "code":{"coding":[{"system":"urn:acme","code":"K","display":"Potassium"},{"system":"http://loinc.org","code":"2823-3"}]},
	  "issued":"2026-02-01T10:00:00Z","valueQuantity":{"value":4.1,"comparator":"<","unit":"mmol/L"}}`
	reports, err := Decode([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	r := reports[0].Results[0]
	if reports[0].ID != "" || r.LOINC != "2823-3" || r.Code != "K" || r.System != "urn:acme" || r.Display != "Potassium" ||
		r.Comparator != "<" || r.Status != StatusAmended || !r.IssuedAsCollected {
		t.Fatalf("result = %+v", r)
	}
	o := Observations("u", reports)[0]
	if o.ReportID != "" || o.Metadata[MetaIssuedAsCollected] != true || o.SourceValue != "K" {
		t.Fatalf("observation = %+v", o)
	}
}

// TestNormalizeTable pins every row of the catalog, and the cases that must
// get no normalized value. Each row names its analyte, so a code on the wrong
// analyte fails too.
func TestNormalizeTable(t *testing.T) {
	cases := []struct {
		key, loinc, unit string
		in, want         float64
		wantUnit         string
		ok               bool
	}{
		// The rows that existed before the catalog, unchanged.
		{"glucose", "2345-7", "mmol/L", 5.5, 5.5 * 18.0156, "mg/dL", true},
		{"glucose", "15074-8", "mmol/L", 6.3, 113.49828, "mg/dL", true},
		{"glucose", "2345-7", "mg/dL", 99, 99, "mg/dL", true},
		{"cholesterol_total", "2093-3", "mmol/L", 5.0, 193.325, "mg/dL", true},
		{"cholesterol_hdl", "2085-9", "mmol/L", 1.3, 1.3 * 38.665, "mg/dL", true},
		{"cholesterol_ldl", "13457-7", "mg/dL", 120, 120, "mg/dL", true},
		{"hba1c", "59261-8", "mmol/mol", 48, 48/10.929 + 2.15, "%", true},
		{"hba1c", "4548-4", "%", 6.5, 6.5, "%", true},
		{"creatinine", "14682-9", "umol/L", 88.4, 1, "mg/dL", true},
		{"creatinine", "2160-0", "mg/dL", 0.9, 0.9, "mg/dL", true},
		{"vitamin_d_25oh", "14635-7", "nmol/L", 74.88, 30, "ng/mL", true},
		{"vitamin_d_25oh", "1989-3", "ng/mL", 30, 30, "ng/mL", true},
		// Mass and molar conversions of the new analytes, input 1.
		{"apob", "1884-6", "g/L", 1, 100, "mg/dL", true},
		{"apoa1", "1869-7", "g/L", 1, 100, "mg/dL", true},
		{"triglycerides", "2571-8", "g/L", 1, 100, "mg/dL", true},
		{"triglycerides", "14927-8", "g/L", 1, 100, "mg/dL", true},
		{"fibrinogen", "3255-7", "g/L", 1, 100, "mg/dL", true},
		{"transferrin", "3034-6", "g/L", 1, 100, "mg/dL", true},
		{"lpa_mass", "10835-7", "mg/L", 1, 0.1, "mg/dL", true},
		{"hs_crp", "30522-7", "mg/dL", 1, 10, "mg/L", true},
		{"crp", "1988-5", "mg/dL", 1, 10, "mg/L", true},
		{"hemoglobin", "718-7", "g/dL", 7.2, 7.2, "g/dL", true},
		{"hemoglobin", "718-7", "g/L", 1, 0.1, "g/dL", true},
		{"mchc", "786-4", "g/L", 1, 0.1, "g/dL", true},
		{"albumin", "1751-7", "g/L", 1, 0.1, "g/dL", true},
		{"total_protein", "2885-2", "g/L", 1, 0.1, "g/dL", true},
		{"hematocrit", "4544-3", "L/L", 1, 100, "%", true},
		{"alt", "1742-6", "ukat/L", 1, 60, "U/L", true},
		{"ast", "1920-8", "ukat/L", 1, 60, "U/L", true},
		{"alp", "6768-6", "ukat/L", 1, 60, "U/L", true},
		{"ggt", "2324-2", "ukat/L", 1, 60, "U/L", true},
		{"ck", "2157-6", "ukat/L", 1, 60, "U/L", true},
		{"ldh", "2532-0", "ukat/L", 1, 60, "U/L", true},
		{"ldh", "14804-9", "ukat/L", 1, 60, "U/L", true},
		{"non_hdl_cholesterol", "43396-1", "mmol/L", 1, 38.665, "mg/dL", true},
		{"vldl_cholesterol", "13458-5", "mmol/L", 1, 38.665, "mg/dL", true},
		{"homocysteine", "13965-9", "mg/L", 1, 1000.0 / 135.19, "umol/L", true},
		{"urate", "3084-1", "umol/L", 1, 0.016811, "mg/dL", true},
		{"bilirubin_total", "1975-2", "umol/L", 1, 0.05847, "mg/dL", true},
		{"urea_nitrogen", "3094-0", "mmol/L", 1, 2.8014, "mg/dL", true},
		{"urine_acr", "9318-7", "mg/mmol", 1, 1000.0 / 113.12, "mg/g", true},
		{"calcium", "17861-6", "mmol/L", 1, 4.0078, "mg/dL", true},
		{"magnesium", "19123-9", "mmol/L", 1, 2.4305, "mg/dL", true},
		{"phosphate", "2777-1", "mmol/L", 1, 3.0974, "mg/dL", true},
		{"free_t4", "3024-7", "pmol/L", 1, 0.077687, "ng/dL", true},
		{"free_t3", "3051-0", "pmol/L", 1, 0.65097, "pg/mL", true},
		{"iron", "2498-4", "umol/L", 1, 5.5845, "ug/dL", true},
		{"tibc", "2500-7", "umol/L", 1, 5.5845, "ug/dL", true},
		{"vitamin_b12", "2132-9", "pmol/L", 1, 1.3554, "pg/mL", true},
		{"folate", "2284-8", "nmol/L", 1, 0.4414, "ng/mL", true},
		{"testosterone_total", "2986-8", "nmol/L", 1, 28.84, "ng/dL", true},
		{"progesterone", "2839-9", "nmol/L", 1, 0.3145, "ng/mL", true},
		{"cortisol", "2143-6", "nmol/L", 1, 0.03625, "ug/dL", true},
		{"estradiol", "2243-4", "pmol/L", 1, 0.2724, "pg/mL", true},
		{"dhea_s", "2191-5", "umol/L", 1, 36.85, "ug/dL", true},
		// Pairs that only rename the unit: factor 1.
		{"insulin", "20448-7", "m[IU]/L", 1, 1, "u[IU]/mL", true},
		{"c_peptide", "1986-9", "ug/L", 1, 1, "ng/mL", true},
		{"il6", "26881-3", "ng/L", 1, 1, "pg/mL", true},
		{"wbc", "6690-2", "10*9/L", 1, 1, "10*3/uL", true},
		{"platelets", "777-3", "10*9/L", 1, 1, "10*3/uL", true},
		{"rbc", "789-8", "10*12/L", 1, 1, "10*6/uL", true},
		{"neutrophils", "751-8", "10*9/L", 1, 1, "10*3/uL", true},
		{"lymphocytes", "731-0", "10*9/L", 1, 1, "10*3/uL", true},
		{"monocytes", "742-7", "10*9/L", 1, 1, "10*3/uL", true},
		{"eosinophils", "711-2", "10*9/L", 1, 1, "10*3/uL", true},
		{"basophils", "704-7", "10*9/L", 1, 1, "10*3/uL", true},
		{"sodium", "2951-2", "meq/L", 1, 1, "mmol/L", true},
		{"potassium", "2823-3", "meq/L", 1, 1, "mmol/L", true},
		{"chloride", "2075-0", "meq/L", 1, 1, "mmol/L", true},
		{"bicarbonate", "2028-9", "meq/L", 1, 1, "mmol/L", true},
		{"tsh", "3016-3", "u[IU]/mL", 1, 1, "m[IU]/L", true},
		{"tpo_antibodies", "8099-4", "k[IU]/L", 1, 1, "[IU]/mL", true},
		{"tg_antibodies", "8098-6", "k[IU]/L", 1, 1, "[IU]/mL", true},
		{"ferritin", "2276-4", "ug/L", 1, 1, "ng/mL", true},
		{"lh", "10501-5", "[IU]/L", 1, 1, "m[IU]/mL", true},
		{"fsh", "15067-2", "[IU]/L", 1, 1, "m[IU]/mL", true},
		{"prolactin", "2842-3", "ug/L", 1, 1, "ng/mL", true},
		{"igf1", "2484-4", "ug/L", 1, 1, "ng/mL", true},
		{"amh", "38476-8", "ug/L", 1, 1, "ng/mL", true},
		{"pth", "2731-8", "ng/L", 1, 1, "pg/mL", true},
		{"psa", "2857-1", "ug/L", 1, 1, "ng/mL", true},
		{"nt_probnp", "33762-6", "ng/L", 1, 1, "pg/mL", true},
		{"hs_troponin_t", "67151-1", "pg/mL", 1, 1, "ng/L", true},
		{"hs_troponin_i", "89579-7", "pg/mL", 1, 1, "ng/L", true},
		// Never guessed: an unknown unit spelling, an analyte outside the
		// catalog, a unit with no exact conversion for the analyte.
		{"glucose", "2345-7", "mmol/l", 5.5, 0, "", false},
		{"glucose", "2345-7", "g/L", 1, 0, "", false},
		{"", "35217-9", "mmol/L", 1.3, 0, "", false},
		{"triglycerides", "2571-8", "mmol/L", 1, 0, "", false},
		{"insulin", "20448-7", "pmol/L", 1, 0, "", false},
		{"lpa_mass", "10835-7", "nmol/L", 1, 0, "", false},
		{"lpa_molar", "43583-4", "mg/dL", 1, 0, "", false},
		{"bilirubin_direct", "1968-7", "umol/L", 1, 0, "", false},
		{"", "", "mmol/L", 5, 0, "", false},
	}
	for _, c := range cases {
		got, unit, ok := Normalize(c.loinc, c.in, c.unit)
		if ok != c.ok || unit != c.wantUnit || (ok && !near(got, c.want)) {
			t.Errorf("Normalize(%s, %v, %s) = %v %q %v, want %v %q %v", c.loinc, c.in, c.unit, got, unit, ok, c.want, c.wantUnit, c.ok)
		}
		if c.key != "" {
			if a, found := ByLOINC(c.loinc); !found || a.Key != c.key {
				t.Errorf("code %s belongs to %q, want %s", c.loinc, a.Key, c.key)
			}
		}
	}
}

// TestContentHashIgnoresAmendments: an amended copy (other value, other
// collection time) has the identity of the first.
func TestContentHashIgnoresAmendments(t *testing.T) {
	mk := func(v float64, at string) []Report {
		body := `{"reports":[{"id":"r","collected_at":"` + at + `","results":[{"id":"a","loinc":"2345-7","value":` +
			strconv.FormatFloat(v, 'g', -1, 64) + `}]}]}`
		reports, err := Decode([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return reports
	}
	a := Observations("u", mk(90, "2026-01-01T00:00:00Z"))[0]
	b := Observations("u", mk(95, "2026-01-01T01:00:00Z"))[0]
	if a.ContentHash != b.ContentHash {
		t.Fatal("an amended copy changed the identity")
	}
	if Observations("v", mk(90, "2026-01-01T00:00:00Z"))[0].ContentHash == a.ContentHash {
		t.Fatal("two users share an identity")
	}
}
