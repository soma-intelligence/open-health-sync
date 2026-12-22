// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/labs"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

const ehr = "smart_fhir"

func condition(id, text string) model.ClinicalRecord {
	return model.ClinicalRecord{Provider: ehr, ResourceType: "Condition", ExternalID: "Condition/" + id, Category: model.CategoryClinical,
		Resource: json.RawMessage(`{"resourceType": "Condition", "id": "` + id + `", "code": {"text": "` + text + `"}}`)}
}

func chart(rs ...model.ClinicalRecord) *model.MapResult { return &model.MapResult{ClinicalRecords: rs} }

type clinicalStored struct {
	text              string
	captured, updated time.Time
}

func (e *env) clinicalRows() map[string]clinicalStored {
	e.t.Helper()
	rows, err := e.read().Query(context.Background(), `SELECT external_id, resource->'code'->>'text', captured_at, updated_at
		FROM ohs_data.clinical_records WHERE tenant_id = $1 AND user_id = $2`, e.tenant, e.user)
	require.NoError(e.t, err)
	defer rows.Close()
	out := map[string]clinicalStored{}
	for rows.Next() {
		var id string
		var r clinicalStored
		require.NoError(e.t, rows.Scan(&id, &r.text, &r.captured, &r.updated))
		out[id] = r
	}
	require.NoError(e.t, rows.Err())
	return out
}

// The latest copy of a resource replaces the stored one, an unchanged copy
// only moves its capture time, and a copy from an older object is held back.
func TestWriter_ClinicalRecordsLatestWins(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
		t2, t3 := t1.Add(24*time.Hour), t1.Add(48*time.Hour)

		c := e.writeAt(t1, chart(condition("a", "Asthma"), condition("b", "Eczema")))
		assert.Equal(t, TableCount{Written: 2}, c[tClinical])
		first := e.clinicalRows()
		require.Len(t, first, 2)
		assert.Equal(t, "Asthma", first["Condition/a"].text)

		c = e.writeAt(t2, chart(condition("a", "Asthma"), condition("b", "Eczema")))
		assert.Equal(t, TableCount{Skipped: 2}, c[tClinical])
		same := e.clinicalRows()["Condition/a"]
		assert.True(t, same.captured.Equal(t2), "still in the chart a day later")
		assert.True(t, same.updated.Equal(first["Condition/a"].updated), "nothing changed")

		c = e.writeAt(t3, chart(condition("a", "Mild asthma")))
		assert.Equal(t, TableCount{Written: 1}, c[tClinical])
		amended := e.clinicalRows()
		require.Len(t, amended, 2, "an amended resource replaces, it does not add")
		assert.Equal(t, "Mild asthma", amended["Condition/a"].text)
		assert.True(t, amended["Condition/a"].updated.After(same.updated))

		c = e.writeAt(t2, chart(condition("a", "Asthma")))
		assert.Equal(t, TableCount{Skipped: 1}, c[tClinical])
		assert.Equal(t, amended, e.clinicalRows(), "a replayed object never brings the old copy back")

		// Two copies in one object: the last one.
		c = e.writeAt(t3.Add(time.Hour), chart(condition("b", "x"), condition("b", "Eczema, resolved")))
		assert.Equal(t, TableCount{Written: 1, Skipped: 1}, c[tClinical])
		assert.Equal(t, "Eczema, resolved", e.clinicalRows()["Condition/b"].text)
	})
}

// A resource taken back is deleted and stays so, unless the health system
// changed it after that.
func TestWriter_ClinicalRecordDeleted(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(24 * time.Hour)
		gone := &model.MapResult{Deletions: []model.Deletion{{Provider: ehr, ExternalID: "Condition/a"}}}

		e.writeAt(t1, chart(condition("a", "Asthma"), condition("b", "Eczema")))
		e.writeAt(t2, gone)
		assert.NotContains(t, e.clinicalRows(), "Condition/a")
		assert.Contains(t, e.clinicalRows(), "Condition/b")

		e.writeAt(t1, chart(condition("a", "Asthma")))
		assert.NotContains(t, e.clinicalRows(), "Condition/a", "an older copy does not bring it back")

		again := condition("a", "Asthma")
		again.SourceModified = t2.Add(time.Hour)
		e.writeAt(t2.Add(2*time.Hour), chart(again))
		assert.Contains(t, e.clinicalRows(), "Condition/a", "restored by the health system after its deletion")
	})
}

func ehrObs(id, code, text string) model.Observation {
	return model.Observation{Provider: ehr, TS: time.Date(2026, 9, 30, 8, 0, 0, 0, time.UTC), CanonicalCode: model.EHRCodePrefix + code,
		ValueText: text, TypeConcept: "ehr", ExternalID: id, Replaceable: true, ContentHash: "obs-" + id}
}

// The deletion of an Observation takes every value it gave: itself, or its
// components "<id>_<n>", and leaves an id that only starts the same.
func TestWriter_DeletionTakesObservations(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
		batch := func() *model.MapResult {
			return &model.MapResult{Observations: []model.Observation{ehrObs("p", "loinc:1", "a"), ehrObs("p_1", "loinc:2", "b"),
				ehrObs("p_2", "loinc:3", "c"), ehrObs("p-1", "loinc:4", "d")}}
		}
		e.writeAt(t1, batch())
		require.Equal(t, 4, e.count(tObservation))
		e.writeAt(t1.Add(time.Hour), &model.MapResult{Deletions: []model.Deletion{{Provider: ehr, ExternalID: "p"}}})
		assert.Equal(t, 1, e.count(tObservation))
		e.writeAt(t1, batch())
		assert.Equal(t, 1, e.count(tObservation), "older copies stay deleted")
	})
}

// A lab result read again without its report keeps the report it was stored
// with, and what the row says about it; the value is the latest one.
func TestWriter_LabResultKeepsItsReport(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		glucose := func(v string) json.RawMessage {
			return json.RawMessage(`{"resourceType":"Observation","id":"glu","status":"final","category":[{"coding":[{"code":"laboratory"}]}],
"code":{"coding":[{"system":"http://loinc.org","code":"2345-7"}]},"effectiveDateTime":"2026-09-30T08:00:00Z","valueQuantity":{"value":` + v + `,"unit":"mg/dL"}}`)
		}
		stored := func() (report *string, status *string, value float64) {
			t.Helper()
			require.NoError(t, e.read().QueryRow(context.Background(), `SELECT report_id, metadata->>'`+labs.MetaReportStatus+`', value_num
				FROM ohs_data.observations WHERE tenant_id = $1 AND user_id = $2`, e.tenant, e.user).Scan(&report, &status, &value))
			return report, status, value
		}
		t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
		report := json.RawMessage(`{"resourceType":"DiagnosticReport","id":"r","status":"final","code":{"text":"Panel"}}`)
		with, _, err := labs.ChartReport(e.user.String(), ehr, report, []json.RawMessage{glucose("104")})
		require.NoError(t, err)
		e.writeAt(t1, &model.MapResult{Observations: with})

		alone, _, err := labs.ChartResult(e.user.String(), ehr, glucose("99"))
		require.NoError(t, err)
		c := e.writeAt(t1.Add(time.Hour), &model.MapResult{Observations: alone})
		assert.Equal(t, TableCount{Written: 1}, c[tObservation])
		id, status, value := stored()
		require.NotNil(t, id)
		assert.Equal(t, "smart_fhir:r", *id)
		require.NotNil(t, status)
		assert.Equal(t, "final", *status)
		assert.InDelta(t, 99, value, 0)

		// The report again, unchanged since: nothing moves back and forth.
		again, _, err := labs.ChartReport(e.user.String(), ehr, report, []json.RawMessage{glucose("99")})
		require.NoError(t, err)
		c = e.writeAt(t1.Add(2*time.Hour), &model.MapResult{Observations: again})
		assert.Equal(t, TableCount{Skipped: 1}, c[tObservation])
	})
}

// Coverage names no code and no type of a chart.
func TestCoverage_ClinicalRecordsHaveOneKey(t *testing.T) {
	b := newCoverageBuilder(time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC))
	b.add(&model.MapResult{ClinicalRecords: chart(condition("a", "Asthma"), condition("b", "Eczema")).ClinicalRecords,
		Observations: []model.Observation{ehrObs("p", "loinc:72166-2", "Former smoker")}})
	got := map[string]int{}
	for _, c := range b.entries() {
		got[c.Metric+" "+c.Date.Format(time.DateOnly)] += c.Count
	}
	assert.Equal(t, map[string]int{"clinical_record 2026-10-02": 2, "clinical_record 2026-09-30": 1}, got)
}
