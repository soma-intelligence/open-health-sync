// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/labs"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// Health records (docs/specs/health-records.md): the observations of a chart
// that are neither vital signs nor lab results, and its FHIR resources.

// ehrCond keeps those observations. It is a LIKE for the reason labCond is.
const ehrCond = "canonical_code LIKE '" + model.EHRCodePrefix + "%'"

// EHRObservation is one coded value of a health record that is neither a
// vital sign Open Health Sync knows nor a lab result: a smoking status, the
// answer to a questionnaire.
type EHRObservation struct {
	ID int64 `json:"id"`
	// Code is the stored code: ehr:loinc:<code> or ehr:<system>|<code>.
	Code    string `json:"code"`
	Display string `json:"display,omitempty"`
	// Categories are the HL7 observation categories the source files it under.
	Categories     []string  `json:"categories"`
	Value          *float64  `json:"value"`
	Unit           *string   `json:"unit"`
	Comparator     string    `json:"comparator,omitempty"`
	ValueString    *string   `json:"value_string"`
	ValueCode      *string   `json:"value_code"`
	ValueSystem    string    `json:"value_system,omitempty"`
	Interpretation string    `json:"interpretation,omitempty"`
	ReferenceLow   *float64  `json:"reference_low"`
	ReferenceHigh  *float64  `json:"reference_high"`
	ReferenceText  string    `json:"reference_text,omitempty"`
	Status         string    `json:"status"`
	EffectiveAt    time.Time `json:"effective_at"`
	// ExternalID is the id of the source's Observation. Two values of one
	// Observation (its components) share it.
	ExternalID string `json:"external_id"`
	Provenance
}

var ehrSel = vault.Select("observations", `id, ts, canonical_code, value_num, value_code, value_text, unit_ucum,
	source_value, external_id, metadata, provider, source_slug, device_id, ingested_at`)

// ehrMetadata is what the metadata of such an observation holds
// (connectors/smartfhir, baseMetadata).
type ehrMetadata struct {
	FHIRID         string   `json:"fhir_id"`
	Status         string   `json:"fhir_status"`
	Category       string   `json:"category"`
	Comparator     string   `json:"comparator"`
	ValueSystem    string   `json:"value_system"`
	Interpretation string   `json:"interpretation"`
	ReferenceLow   *float64 `json:"reference_low"`
	ReferenceHigh  *float64 `json:"reference_high"`
	ReferenceText  string   `json:"reference_text"`
}

func scanEHR(ctx context.Context, keys *vault.Reader, r pgx.Rows) (EHRObservation, error) {
	var (
		x                 EHRObservation
		display, external *string
		meta              json.RawMessage
		md                ehrMetadata
	)
	err := ehrSel.Scan(ctx, keys, r, []any{&x.ID, &x.EffectiveAt, &x.Code, &x.Value, &x.ValueCode, &x.ValueString, &x.Unit,
		&display, &external, &meta, &x.Provider, &x.Source, &x.Device, &x.IngestedAt})
	if err != nil {
		return EHRObservation{}, err
	}
	if len(meta) > 0 {
		if err := json.Unmarshal(meta, &md); err != nil {
			return EHRObservation{}, fmt.Errorf("observation metadata: %w", err)
		}
	}
	for _, p := range []**string{&x.ValueCode, &x.ValueString, &x.Unit, &x.Source, &x.Device} {
		if *p != nil && **p == "" {
			*p = nil
		}
	}
	if display != nil {
		x.Display = *display
	}
	x.ExternalID = md.FHIRID
	if x.ExternalID == "" && external != nil {
		x.ExternalID = *external
	}
	x.Categories = []string{}
	if md.Category != "" {
		x.Categories = strings.Split(md.Category, ",")
	}
	x.Status, x.Comparator, x.ValueSystem, x.Interpretation = md.Status, md.Comparator, md.ValueSystem, md.Interpretation
	x.ReferenceLow, x.ReferenceHigh, x.ReferenceText = md.ReferenceLow, md.ReferenceHigh, md.ReferenceText
	utc(&x.EffectiveAt)
	utc(&x.IngestedAt)
	return x, nil
}

// EHRObservations lists those observations of the user, by effective time then
// id (the archive).
func EHRObservations(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[EHRObservation], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[EHRObservation]{}, err
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Page[EHRObservation]{}, err
	}
	l := list{table: "ohs_data.observations", timeCol: "ts", cols: ehrSel.List(""),
		where: func(func(any) string, normalized) []string { return []string{ehrCond} }}
	keys := keysFor(ctx, tenantID, userID)
	return runOnce(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (EHRObservation, time.Time, int64, error) {
		x, err := scanEHR(ctx, keys, r)
		return x, x.EffectiveAt, x.ID, err
	})
}

// ClinicalTypes are the FHIR types a chart is stored as, in the order the
// documentation lists them.
var ClinicalTypes = []string{"Condition", "AllergyIntolerance", "MedicationRequest", "Immunization", "Procedure", "DiagnosticReport"}

// ClinicalRecord is one FHIR resource of a user's chart as the health system
// returned it.
type ClinicalRecord struct {
	ID           int64  `json:"id"`
	Provider     string `json:"provider"`
	ResourceType string `json:"resource_type"`
	// ExternalID is the resource's reference at the source, "<type>/<id>".
	ExternalID string `json:"external_id"`
	// Category is its consent category: clinical, or labs for the report of
	// laboratory results.
	Category   string          `json:"category"`
	Resource   json.RawMessage `json:"resource"`
	IngestedAt time.Time       `json:"ingested_at"`
	// UpdatedAt is when the resource last changed here.
	UpdatedAt time.Time `json:"updated_at"`
}

var clinicalSel = vault.Select("clinical_records", `id, provider, resource_type, external_id, category, resource, ingested_at, updated_at`)

func scanClinical(ctx context.Context, keys *vault.Reader, r vault.Scanner) (ClinicalRecord, error) {
	var x ClinicalRecord
	err := clinicalSel.Scan(ctx, keys, r, []any{&x.ID, &x.Provider, &x.ResourceType, &x.ExternalID, &x.Category, &x.Resource, &x.IngestedAt, &x.UpdatedAt})
	utc(&x.IngestedAt)
	utc(&x.UpdatedAt)
	return x, err
}

// ClinicalFilter says which resources of a chart a read returns.
type ClinicalFilter struct {
	// Types keeps the resources of these FHIR types; nil keeps every type.
	Types []string
	// Category, when set, keeps those of one consent category.
	Category string
	// Keep, when set, is asked about each opened resource: what is sealed (a
	// code, a date) can only be compared once it is read.
	Keep func(ClinicalRecord) bool
}

// ClinicalRecords reads up to limit resources of the user's chart whose id is
// after after, in the order of their ids: the one they were first stored in,
// which no update changes, so a client that pages through a chart misses none.
// more says that another one follows the last returned.
func ClinicalRecords(ctx context.Context, db Querier, tenantID, userID uuid.UUID, f ClinicalFilter, after int64, limit int) (recs []ClinicalRecord, more bool, err error) {
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return nil, false, err
	}
	where := "tenant_id = $1 AND user_id = $2 AND id > $3"
	args := []any{tenantID, userID, after}
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if f.Types != nil {
		where += " AND resource_type = ANY(" + arg(f.Types) + "::text[])"
	}
	if f.Category != "" {
		where += " AND category = " + arg(f.Category)
	}
	sql := `SELECT ` + clinicalSel.List("") + ` FROM ohs_data.clinical_records WHERE ` + where + ` ORDER BY id LIMIT ` + arg(limit+1)
	keys := keysFor(ctx, tenantID, userID)
	for {
		rows, err := db.Query(ctx, sql, args...)
		if err != nil {
			return nil, false, fmt.Errorf("read: clinical records: %w", err)
		}
		n := 0
		for rows.Next() {
			x, err := scanClinical(ctx, keys, rows)
			if err != nil {
				rows.Close()
				return nil, false, fmt.Errorf("read: clinical records: scan: %w", err)
			}
			n++
			args[2] = x.ID
			if f.Keep != nil && !f.Keep(x) {
				continue
			}
			if len(recs) == limit {
				rows.Close()
				return recs, true, rows.Err()
			}
			recs = append(recs, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, false, fmt.Errorf("read: clinical records: %w", err)
		}
		if n <= limit {
			return recs, false, nil
		}
	}
}

// ClinicalRecordByID reads one resource of the user's chart, ErrNotFound when
// it has none of that type and id.
func ClinicalRecordByID(ctx context.Context, db Querier, tenantID, userID uuid.UUID, resourceType string, id int64) (ClinicalRecord, error) {
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return ClinicalRecord{}, err
	}
	x, err := scanClinical(ctx, keysFor(ctx, tenantID, userID), db.QueryRow(ctx, `SELECT `+clinicalSel.List("")+`
		FROM ohs_data.clinical_records WHERE tenant_id = $1 AND user_id = $2 AND resource_type = $3 AND id = $4`,
		tenantID, userID, resourceType, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return ClinicalRecord{}, ErrNotFound
	}
	if err != nil {
		return ClinicalRecord{}, fmt.Errorf("read: clinical record: %w", err)
	}
	return x, nil
}

// SourceRef names a resource by its reference at the source: "Condition/x".
type SourceRef struct{ Provider, Ref string }

// StoredRef is the row that holds the resource a SourceRef names. Lab and EHR
// say which kind of observation the row is; neither is set for a resource of a
// chart, whose type the reference names.
type StoredRef struct {
	ID       int64
	Lab, EHR bool
}

// ResolveRefs finds the user's rows that refs name: the resources of a chart
// and the observations read from it. One left out is not stored.
func ResolveRefs(ctx context.Context, db Querier, tenantID, userID uuid.UUID, refs []SourceRef) (map[SourceRef]StoredRef, error) {
	out := map[SourceRef]StoredRef{}
	if len(refs) == 0 {
		return out, nil
	}
	var chart, chartOf, obs, obsOf []string
	for _, r := range refs {
		if id, ok := strings.CutPrefix(r.Ref, "Observation/"); ok {
			obs, obsOf = append(obs, id), append(obsOf, r.Provider)
			continue
		}
		chart, chartOf = append(chart, r.Ref), append(chartOf, r.Provider)
	}
	read := func(sql string, scan func(pgx.Rows) error, ids, providers []string) error {
		if len(ids) == 0 {
			return nil
		}
		rows, err := db.Query(ctx, sql, tenantID, userID, providers, ids)
		if err != nil {
			return fmt.Errorf("read: references: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return fmt.Errorf("read: references: scan: %w", err)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("read: references: %w", err)
		}
		return nil
	}
	// ANY over each list, then the pair from the row: the few extra rows two
	// providers with one id would give are other references' or unused.
	err := read(`SELECT id, provider, external_id FROM ohs_data.clinical_records
		WHERE tenant_id = $1 AND user_id = $2 AND provider = ANY($3::text[]) AND external_id = ANY($4::text[])`,
		func(r pgx.Rows) error {
			var id int64
			var k SourceRef
			if err := r.Scan(&id, &k.Provider, &k.Ref); err != nil {
				return err
			}
			out[k] = StoredRef{ID: id}
			return nil
		}, chart, chartOf)
	if err != nil {
		return nil, err
	}
	err = read(`SELECT id, provider, external_id, canonical_code FROM ohs_data.observations
		WHERE tenant_id = $1 AND user_id = $2 AND provider = ANY($3::text[]) AND external_id = ANY($4::text[])`,
		func(r pgx.Rows) error {
			var s StoredRef
			var k SourceRef
			var code string
			if err := r.Scan(&s.ID, &k.Provider, &k.Ref, &code); err != nil {
				return err
			}
			s.Lab, s.EHR = labs.IsLab(code), strings.HasPrefix(code, model.EHRCodePrefix)
			if s.Lab || s.EHR {
				k.Ref = "Observation/" + k.Ref
				out[k] = s
			}
			return nil
		}, obs, obsOf)
	if err != nil {
		return nil, err
	}
	return out, nil
}
