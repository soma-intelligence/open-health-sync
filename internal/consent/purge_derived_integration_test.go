// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package consent_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/consent"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// Heart data revoked: a derived day loses its heart figures and what its metadata says of them, and a day that had
// nothing else goes. Neither counts as a record of the user.
func TestPurgeDerivedHeartFigures(t *testing.T) {
	for _, clear := range []bool{true, false} {
		t.Run(fmt.Sprintf("clear %t", clear), func(t *testing.T) {
			ctx := context.Background()
			pool, err := db.Open(ctx, db.TestDB(t))
			require.NoError(t, err)
			defer pool.Close()
			var v *vault.Vault
			if !clear {
				p, err := vault.OpenProvider(ctx, config.Vault{Provider: "local", RootKey: bytes.Repeat([]byte{8}, 32)})
				require.NoError(t, err)
				v = vault.New(pool, p, vault.Options{CanOpen: true})
			}
			st := tenant.New(pool).WithVault(v)
			tn, _, err := st.CreateTenant(ctx, "purge")
			require.NoError(t, err)
			u, err := st.CreateUser(ctx, tn.ID, "purge-1")
			require.NoError(t, err)

			at := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
			steps := 9000
			sample := func(provider, qt, unit string, v float64, day int) model.QuantitySample {
				return model.QuantitySample{Provider: provider, QuantityType: qt, Unit: unit, Value: v, StartDate: at.AddDate(0, 0, day),
					EndDate: at.AddDate(0, 0, day), ContentHash: fmt.Sprint(provider, qt, day)}
			}
			for _, provider := range []string{"polar", "withings"} {
				_, err := etl.WriteSynthetic(ctx, pool, v, tn.ID, u.ID, provider, &model.MapResult{
					QuantitySamples: []model.QuantitySample{
						sample(provider, model.QTStepCount, "count", 100, 0), sample(provider, model.QTRestingHeartRate, "bpm", 52, 0),
						sample(provider, model.QTHRVRMSSD, "ms", 40, 1), sample(provider, model.QTHRVRMSSD, "ms", 41, 2)},
					// A summary of the provider's own, whose HRV a derived row beside it holds.
					DailySummaries: []model.DailySummary{{Provider: provider, SummaryDate: at.AddDate(0, 0, 2).Truncate(24 * time.Hour),
						StepCount: &steps, ContentHash: "own" + provider}},
				})
				require.NoError(t, err)
			}
			days := func(provider string) (out []string) {
				t.Helper()
				sel := vault.Select("daily_summaries", `step_count, resting_hr, hrv_avg_ms, metadata`)
				rows, err := pool.Query(ctx, `SELECT `+sel.List("")+` FROM ohs_data.daily_summaries
					WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 ORDER BY summary_date, derived NULLS FIRST`, tn.ID, u.ID, provider)
				require.NoError(t, err)
				defer rows.Close()
				for rows.Next() {
					var n *int
					var hr, hrv *float64
					var md []byte
					require.NoError(t, sel.Scan(ctx, vault.NewReader(v, tn.ID, u.ID), rows, []any{&n, &hr, &hrv, &md}))
					out = append(out, fmt.Sprint(n != nil, hr != nil, hrv != nil, bytes.Contains(md, []byte("figures"))))
				}
				require.NoError(t, rows.Err())
				return out
			}
			all := []string{"true true false true", "false false true true", "true false false false", "false false true true"}
			require.Equal(t, all, days("polar"))

			set(t, pool, tn.ID, u.ID, "polar", consent.Activity)
			purger := consent.NewPurger(pool).WithVault(v)
			for did := true; did; {
				did, err = purger.Once(ctx)
				require.NoError(t, err)
			}
			assert.Equal(t, []string{"true false false false", "true false false false"}, days("polar"))
			assert.Equal(t, all, days("withings"), "another source is untouched")
			assert.Equal(t, 3, count(t, pool, `SELECT rows_deleted::int FROM ohs_sync.consent_purges WHERE user_id = $1 AND category = 'heart'`, u.ID),
				"the samples alone are records")
		})
	}
}
