// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package consent_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/consent"
	"github.com/soma-intelligence/open-health-sync/internal/db"
)

// Revoking clinical purges the chart of that source and the observations of
// its health record; the lab results and their reports are labs, and go with
// that category.
func TestPurgeClinical(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	defer pool.Close()
	ten, user := uuid.New(), uuid.New()
	for _, r := range [][3]string{{"smart_fhir", "Condition/c-1", "clinical"}, {"smart_fhir", "DiagnosticReport/xray", "clinical"},
		{"smart_fhir", "DiagnosticReport/panel", "labs"}, {"other_ehr", "Condition/c-1", "clinical"}} {
		_, err := pool.Exec(ctx, `INSERT INTO ohs_data.clinical_records (tenant_id, user_id, provider, resource_type, external_id, category, resource)
			VALUES ($1, $2, $3, split_part($4, '/', 1), $4, $5, '{}')`, ten, user, r[0], r[1], r[2])
		require.NoError(t, err)
	}
	for _, code := range []string{"ehr:loinc:72166-2", "lab:loinc:2345-7"} {
		_, err := pool.Exec(ctx, `INSERT INTO ohs_data.observations (tenant_id, user_id, provider, ts, canonical_code, value_num, content_hash, external_id)
			VALUES ($1, $2, 'smart_fhir', now(), $3, 1, $3, $3)`, ten, user, code)
		require.NoError(t, err)
	}
	left := func() (chart, reports, ehr, labs int) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE category = 'clinical'), count(*) FILTER (WHERE category = 'labs')
			FROM ohs_data.clinical_records WHERE tenant_id = $1 AND user_id = $2 AND provider = 'smart_fhir'`, ten, user).Scan(&chart, &reports))
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE canonical_code LIKE 'ehr:%'), count(*) FILTER (WHERE canonical_code LIKE 'lab:%')
			FROM ohs_data.observations WHERE tenant_id = $1 AND user_id = $2`, ten, user).Scan(&ehr, &labs))
		return chart, reports, ehr, labs
	}
	drain := func() {
		purger := consent.NewPurger(pool)
		for {
			did, err := purger.Once(ctx)
			require.NoError(t, err)
			if !did {
				return
			}
		}
	}

	set(t, pool, ten, user, "smart_fhir", consent.Clinical, consent.Labs)
	drain()
	set(t, pool, ten, user, "smart_fhir", consent.Labs)
	drain()
	chart, reports, ehr, labs := left()
	assert.Equal(t, [4]int{0, 1, 0, 1}, [4]int{chart, reports, ehr, labs}, "clinical revoked")
	assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM ohs_data.clinical_records
		WHERE tenant_id = $1 AND user_id = $2 AND provider = 'other_ehr'`, ten, user), "another source is untouched")

	set(t, pool, ten, user, "smart_fhir", consent.Clinical)
	drain()
	chart, reports, ehr, labs = left()
	assert.Equal(t, [4]int{}, [4]int{chart, reports, ehr, labs}, "labs revoked")
}
