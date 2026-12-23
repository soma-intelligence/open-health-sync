// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Clinical records (docs/specs/health-records.md).
//
// A row is one resource of the user's chart, found by its provider and its
// reference at the source. The latest copy replaces the stored one whole, in
// the order of the capture times of the raw objects (notStale), so a replayed
// old object never brings an old copy back. A copy equal to the stored one
// writes no resource and only moves its capture time forward: updated_at is
// when the resource last changed here, which is what a FHIR client reads as
// meta.lastUpdated.

const tClinical = "clinical_records"

var clinicalColumns = []string{"tenant_id", "user_id", "provider", "resource_type", "external_id", "category", "resource", "captured_at"}

var clinicalShape = newShape(tClinical, clinicalColumns, nil, nil)

const clinicalConflict = "tenant_id, user_id, provider, external_id"

// The conflict action of a clear and of a sealed copy. The sealed one also
// converts a stored clear row: it sets resource to NULL.
var (
	clinicalLatestWins = " ON CONFLICT (" + clinicalConflict + `) DO UPDATE SET resource = EXCLUDED.resource,
		category = EXCLUDED.category, captured_at = EXCLUDED.captured_at, updated_at = now()
		WHERE ` + tClinical + `.resource IS DISTINCT FROM EXCLUDED.resource
		  AND ` + notStale(tClinical+".captured_at", "EXCLUDED.captured_at")
	clinicalLatestWinsSealed = " ON CONFLICT (" + clinicalConflict + `) DO UPDATE SET ` +
		strings.Join(clinicalShape.sealedSet("EXCLUDED", nil), ", ") + `, category = EXCLUDED.category, updated_at = now()
		WHERE ` + clinicalShape.sealedDistinct(tClinical, "EXCLUDED", nil) + clinicalShape.notStale(tClinical, "EXCLUDED")
	clinicalAdvance = advanceCapture(tClinical, clinicalConflict)
)

func clinicalRow(sc scope, r model.ClinicalRecord) []any {
	return []any{sc.tenant, sc.user, sc.providerOr(r.Provider), r.ResourceType, r.ExternalID, r.Category, r.Resource, sc.capturedAt()}
}

// writeClinicalRecords writes the resources of one object: of several copies
// of one resource the last one. Rows go in the order of their key, so two jobs
// of one user lock them in the same order.
func (w *Writer) writeClinicalRecords(ctx context.Context, tx TxLike, sc scope, recs []model.ClinicalRecord) (written, skipped int, err error) {
	last := make(map[recordKey]model.ClinicalRecord, len(recs))
	for _, r := range recs {
		last[recordKey{sc.providerOr(r.Provider), r.ExternalID}] = r
	}
	skipped = len(recs) - len(last)
	keys := make([]recordKey, 0, len(last))
	for k := range last {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b recordKey) int {
		return strings.Compare(a.provider+"\x00"+a.id, b.provider+"\x00"+b.id)
	})
	rows := make([][]any, 0, len(keys))
	for _, k := range keys {
		row, err := clinicalShape.finish(sc, clinicalRow(sc, last[k]))
		if err != nil {
			return 0, 0, err
		}
		rows = append(rows, row)
	}
	replace := clinicalLatestWins
	if sc.uv != nil {
		replace = clinicalLatestWinsSealed
	}
	columns := clinicalShape.columns(sc)
	n, k, err := w.upsertBatches(ctx, tx, sc, tClinical, insertHead(tClinical, columns), replace, clinicalAdvance, len(columns), rows)
	return n, skipped + k, err
}

// sourceModified is the metadata a tombstone check reads (modifiedAfter) for a
// record that keeps its modification time in a field.
func sourceModified(at time.Time) map[string]any {
	if at.IsZero() {
		return nil
	}
	return map[string]any{model.MetadataSourceModified: at.UTC().Format(time.RFC3339Nano)}
}
