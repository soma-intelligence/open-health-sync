// SPDX-License-Identifier: AGPL-3.0-only

package smartfhir

import (
	"encoding/json"
	"fmt"

	"github.com/soma-intelligence/open-health-sync/internal/labs"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// chartResource is what the mapper reads of a chart resource: enough to store
// it under its id and to see that it was entered in error.
type chartResource struct {
	ResourceType       string          `json:"resourceType"`
	ID                 string          `json:"id"`
	Meta               meta            `json:"meta"`
	Status             string          `json:"status"`
	VerificationStatus codeableConcept `json:"verificationStatus"`
}

// enteredInError reports whether the health system took the resource back: its
// status says so, or the verification status of a condition or an allergy.
func (r chartResource) enteredInError() bool {
	if r.Status == "entered-in-error" {
		return true
	}
	for _, c := range r.VerificationStatus.Coding {
		if c.Code == "entered-in-error" {
			return true
		}
	}
	return false
}

// mapChart turns one chart resource into the clinical record that holds it, or
// into its deletion.
func mapChart(line []byte, userID, dataType, category string) (model.MapResult, error) {
	var r chartResource
	if err := json.Unmarshal(line, &r); err != nil {
		return model.MapResult{}, fmt.Errorf("smart_fhir: %s: %w", dataType, err)
	}
	if r.ResourceType != dataType || !fhirID.MatchString(r.ID) {
		return model.MapResult{}, fmt.Errorf("smart_fhir: %s: line is not a %s with an id", dataType, dataType)
	}
	ref := r.ResourceType + "/" + r.ID
	if r.enteredInError() {
		return model.MapResult{Deletions: []model.Deletion{{ExternalID: ref}}}, nil
	}
	rec := model.ClinicalRecord{
		UserID: userID, Provider: Slug, ResourceType: r.ResourceType, ExternalID: ref, Category: category, Resource: line,
	}
	if t, ok := parseFHIRTime(r.Meta.LastUpdated); ok {
		rec.SourceModified = t.UTC()
	}
	return model.MapResult{ClinicalRecords: []model.ClinicalRecord{rec}}, nil
}

// reportBundle is a DiagnosticReport line that came with its laboratory
// results (bundleReport): a Bundle of type collection, the report first.
type reportBundle struct {
	ResourceType string `json:"resourceType"`
	Entry        []struct {
		Resource json.RawMessage `json:"resource"`
	} `json:"entry"`
}

// mapReport turns one DiagnosticReport line into the clinical record of the
// report and the lab results that came with it.
func mapReport(line []byte, userID string) (model.MapResult, error) {
	var b reportBundle
	if err := json.Unmarshal(line, &b); err != nil {
		return model.MapResult{}, fmt.Errorf("smart_fhir: DiagnosticReport: %w", err)
	}
	report := json.RawMessage(line)
	var results []json.RawMessage
	if b.ResourceType == "Bundle" {
		if len(b.Entry) == 0 {
			return model.MapResult{}, fmt.Errorf("smart_fhir: DiagnosticReport: the line is an empty Bundle")
		}
		report = b.Entry[0].Resource
		for _, e := range b.Entry[1:] {
			results = append(results, e.Resource)
		}
	}
	category := model.CategoryClinical
	if len(results) > 0 || labs.IsLabReport(report) {
		category = model.CategoryLabs
	}
	res, err := mapChart(report, userID, DataTypeDiagnosticReport, category)
	if err != nil || len(results) == 0 {
		return res, err
	}
	// The results stand on their own: an Observation taken back is deleted,
	// and those of a report taken back are read without it.
	kept := results[:0:0]
	for _, r := range results {
		var o observation
		if err := json.Unmarshal(r, &o); err != nil {
			return model.MapResult{}, fmt.Errorf("smart_fhir: DiagnosticReport: result: %w", err)
		}
		if o.Status == "entered-in-error" {
			res.Deletions = append(res.Deletions, model.Deletion{ExternalID: o.ID})
			continue
		}
		kept = append(kept, r)
	}
	if len(res.ClinicalRecords) == 0 {
		for _, r := range kept {
			obs, _, err := labs.ChartResult(userID, Slug, r)
			if err != nil {
				return model.MapResult{}, fmt.Errorf("smart_fhir: DiagnosticReport: %w", err)
			}
			for i := range obs {
				obs[i].KeepReport = false
			}
			res.Observations = append(res.Observations, obs...)
		}
		return res, nil
	}
	obs, left, err := labs.ChartReport(userID, Slug, report, kept)
	if err != nil {
		return model.MapResult{}, fmt.Errorf("smart_fhir: DiagnosticReport: %w", err)
	}
	logLeft(left)
	res.Observations = obs
	return res, nil
}
