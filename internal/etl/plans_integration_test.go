// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// joinWaste runs a statement under EXPLAIN ANALYZE and returns how many row
// pairs its joins compared for nothing.
func (e *env) joinWaste(sql string, args ...any) float64 {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	require.NoError(e.t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var raw []byte
	require.NoError(e.t, tx.QueryRow(ctx, `EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) `+sql, args...).Scan(&raw))
	var plan any
	require.NoError(e.t, json.Unmarshal(raw, &plan))
	var waste float64
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			removed, _ := v["Rows Removed by Join Filter"].(float64)
			loops, _ := v["Actual Loops"].(float64)
			waste += removed * loops
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(plan)
	return waste
}

// joinFilters returns the conditions the generic plan of a statement checks
// pair by pair, the plan a prepared statement settles on.
func (e *env) joinFilters(sql string) []string {
	e.t.Helper()
	ctx := context.Background()
	conn, err := e.pool.Acquire(ctx)
	require.NoError(e.t, err)
	defer conn.Release()
	// Not through pgx, which wants a value for each parameter.
	res, err := conn.Conn().PgConn().Exec(ctx, `EXPLAIN (GENERIC_PLAN) `+sql).ReadAll()
	require.NoError(e.t, err)
	var out []string
	for _, r := range res {
		for _, row := range r.Rows {
			if line := strings.TrimSpace(string(row[0])); strings.HasPrefix(line, "Join Filter:") {
				out = append(out, line)
			}
		}
	}
	return out
}

// The writer reads the samples of many hours or days in one statement. Each
// range is looked up in the index, also when the planner knows nothing about
// the table yet, as on a new instance that takes a first import: comparing
// every range with every sample makes the import quadratic.
func TestRangeReadsDoNotNeedPlannerStatistics(t *testing.T) {
	e := newEnv(t)
	first := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	const days = 200
	// A sample every hour, of two types and two providers.
	e.exec(`INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, source_name, quantity_type, value, unit, start_date, content_hash)
		SELECT $1, $2, p, 'x', q, 1, 'count', $3::timestamptz + make_interval(hours => h), p || q || h
		FROM unnest(ARRAY['oura', 'whoop']) p, unnest(ARRAY['step_count', 'heart_rate']) q, generate_series(0, $4::int - 1) h`,
		e.tenant, e.user, first, days*24)
	e.exec(`DELETE FROM pg_statistic WHERE starelid::regclass::text LIKE ANY (ARRAY['%hyper%', '%quantity_%'])`)

	var types []string
	var buckets, lo, hi []time.Time
	for h := range hourBatch {
		types, buckets = append(types, "step_count"), append(buckets, first.Add(time.Duration(h)*time.Hour))
	}
	var idx []int32
	var providers, zones []string
	for d := range days {
		at := first.AddDate(0, 0, d)
		idx, providers = append(idx, int32(d)), append(providers, "oura")
		zones = append(zones, "UTC")
		lo, hi = append(lo, at), append(hi, at.AddDate(0, 0, 1))
	}
	end := first.AddDate(0, 0, days)

	assert.Zero(t, e.joinWaste(hourSamples, e.tenant, e.user, types, buckets, first, end), "the samples of the hours")
	assert.Zero(t, e.joinWaste(derivedSamples, e.tenant, e.user, idx, providers, zones, lo, hi, lo, hi, []string{"step_count"}, first, end, []string{}),
		"the samples of the days")
	assert.Zero(t, e.joinWaste(meanSamples, e.tenant, e.user, idx, providers, lo, lo, lo, hi, []string{"step_count"}, first, end, "step_count", figureSpan, dayMaxSpan),
		"the heart records of the days")
	assert.Zero(t, e.joinWaste(besideFigures, e.tenant, e.user, providers, lo, hi, first, "step_count", figureSpan, end), "the records beside the figures")

	// The buckets of the hours: none is stale, and each finds its group
	// without going through the others.
	none := make([]string, len(types))
	provs, keys, worn := make([]string, len(types)), make([][]byte, len(types)), make([]bool, len(types))
	for i := range types {
		provs[i], keys[i] = "oura", []byte("k")
	}
	e.exec(hourUpsert, e.tenant, e.user, types, provs, keys, none, worn, none, buckets, keys, keys)
	assert.Zero(t, e.joinWaste(hourStale, e.tenant, e.user, types, buckets, first, end, types, provs, keys, none, worn, none, buckets,
		[]string{"step_count"}), "the stale buckets")

	for name, sql := range map[string]string{"hourSamples": hourSamples, "derivedSamples": derivedSamples, "meanSamples": meanSamples,
		"besideFigures": besideFigures, "hourStale": hourStale} {
		assert.Empty(t, e.joinFilters(sql), name)
	}
}

// The ids of new samples follow the order of the upload, whatever plan the
// statement that skips the stored ones gets: reads break a tie on the start
// time by id, so another order would change what a list, an export or a FHIR
// page answers for the same data.
func TestNewSamplesKeepTheOrderOfTheUpload(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		// A stored history much larger than the upload, which makes the
		// planner build its hash table on the upload.
		e.exec(`INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, source_name, quantity_type, value, unit, start_date, content_hash)
			SELECT $1, $2, 'oura', 'x', 'step_count', 1, 'count', $3::timestamptz + make_interval(secs => s), 'stored' || s
			FROM generate_series(0, 49999) s`, e.tenant, e.user, at)
		e.exec(`ANALYZE ohs_data.quantity_samples`)

		var acc model.MapResult
		var want, got []string
		for i := range 500 {
			id := fmt.Sprintf("new-%03d", i)
			want = append(want, id)
			acc.QuantitySamples = append(acc.QuantitySamples, model.QuantitySample{
				ExternalID: id, SourceName: "x", QuantityType: "step_count", Value: float64(i), Unit: "count",
				// Ten samples share each start time.
				StartDate: at.Add(time.Duration(i/10) * 1000 * time.Second), ContentHash: id,
			})
		}
		e.writeMode(e.user, &acc)
		require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT array_agg(external_id ORDER BY id)
			FROM ohs_data.quantity_samples WHERE tenant_id = $1 AND user_id = $2 AND external_id LIKE 'new-%'`,
			e.tenant, e.user).Scan(&got))
		assert.Equal(t, want, got)
	})
}
