// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"context"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
)

// EachSample decides the merged view in one pass; the rule written in SQL
// (sqlSamples) is the reference. Random records of every kind of rule, on a
// minute grid so that records touch, coincide and start together, some longer
// than their metric's span, must come out the same record for record, for
// every type and for a range.
func TestEachSampleMatchesTheSQLRule(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "stream")
	require.NoError(t, err)

	for seed := range uint64(4) {
		u, err := store.CreateUser(ctx, tn.ID, uuid.NewString())
		require.NoError(t, err)
		randomSamples(t, pool, tn.ID, u.ID, rand.New(rand.NewPCG(seed, 7)), 1500, seed >= 2)
		if seed%2 == 1 {
			require.NoError(t, fusion.SavePriorities(ctx, pool, tn.ID, u.ID, fusion.Priorities{
				"heart_rate": {"withings", "garmin"}, "zz_custom": {"zz_unranked"},
			}))
		}
		queries := []Query{{}, {Start: randomT0.Add(2 * time.Hour), End: randomT0.Add(30 * time.Hour)}, {Start: randomT0.Add(3 * time.Hour)}}
		for _, typ := range randomTypes {
			queries = append(queries, Query{Type: typ})
		}
		if seed == 2 {
			// Scores rank a metric outside every group only when read alone.
			p := fusion.NewPolicy(nil, map[string]map[string]float64{"zz_custom": {"withings": 2}, "heart_rate": {"oura": 1}})
			queries = append(queries, Query{Policy: &p}, Query{Policy: &p, Type: "zz_custom"})
		}
		for _, q := range queries {
			var want []Sample
			pq := q
			pq.Limit = 97 // pages that end inside runs of one start time
			for {
				pg, err := sqlSamples(ctx, pool, tn.ID, u.ID, pq)
				require.NoError(t, err)
				want = append(want, pg.Records...)
				if pg.NextCursor == "" {
					break
				}
				pq.Cursor = pg.NextCursor
			}
			var got []Sample
			batches := 0
			require.NoError(t, EachSample(ctx, pool, tn.ID, u.ID, q, func(b []Sample) error {
				require.LessOrEqual(t, len(b), MaxLimit)
				batches++
				got = append(got, b...)
				return nil
			}))
			require.Positive(t, batches)
			require.Equal(t, ids(want), ids(got), "seed %d, query %+v", seed, q)
			require.Equal(t, want, got)
			var all int
			require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM ohs_data.quantity_samples WHERE user_id = $1", u.ID).Scan(&all))
			if q == (Query{}) {
				require.Less(t, len(got), all, "the merged view leaves records out")
				require.NotEmpty(t, got)
			}
		}
	}

	err = EachSample(ctx, pool, tn.ID, uuid.New(), Query{}, func([]Sample) error { return nil })
	require.ErrorIs(t, err, ErrNotFound)
	var qe *QueryError
	require.ErrorAs(t, EachSample(ctx, pool, tn.ID, uuid.New(), Query{Limit: 5}, nil), &qe)
}

func ids(s []Sample) []int64 {
	out := make([]int64, len(s))
	for i, x := range s {
		out[i] = x.ID
	}
	return out
}
