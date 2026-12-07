// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// statsFixture holds the samples of statsSamples, sealed, under one user.
type statsFixture struct {
	pool         *pgxpool.Pool
	v            *vault.Vault
	tenant, user uuid.UUID
	samples      map[string]*model.MapResult
}

// statsSamples are heart rates of three streams (a ring, and a watch and a
// phone behind one provider) every seven minutes over the given windows.
// The values are multiples of a quarter, so a sum does not depend on the
// order of its terms.
func statsSamples(windows ...[2]time.Time) map[string]*model.MapResult {
	out := map[string]*model.MapResult{"oura": {}, "apple_health": {}}
	i := 0
	for _, w := range windows {
		for at := w[0]; at.Before(w[1]); at = at.Add(7 * time.Minute) {
			i++
			add := func(provider, name, bundle, product string, v float64) {
				s := model.QuantitySample{Provider: provider, SourceName: name, SourceBundleID: bundle, ProductType: product,
					QuantityType: "heart_rate", Value: v, Unit: "bpm", IsPrimarySource: true, StartDate: at, EndDate: at,
					Metadata: map[string]any{"timezone": "Europe/Paris"}}
				s.ContentHash = model.ComputeContentHash(map[string]string{"p": provider, "n": name, "at": at.Format(time.RFC3339Nano)})
				out[provider].QuantitySamples = append(out[provider].QuantitySamples, s)
			}
			add("oura", "Ring", "", "", 50+float64(i%37)*0.25)
			if i%2 == 0 {
				add("apple_health", "Apple Watch", "com.apple.health.W", "Watch7,1", 60+float64(i%53)*0.5)
			}
			if i%3 == 0 {
				add("apple_health", "iPhone", "com.apple.health.P", "iPhone16,1", 70+float64(i%11)*0.75)
			}
		}
	}
	return out
}

func newStatsFixture(t *testing.T, windows ...[2]time.Time) statsFixture {
	t.Helper()
	ctx := context.Background()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	p, err := vault.OpenProvider(ctx, config.Vault{Provider: "local", RootKey: bytes.Repeat([]byte{4}, 32)})
	require.NoError(t, err)
	f := statsFixture{pool: pool, v: vault.New(pool, p, vault.Options{CanOpen: true}), samples: statsSamples(windows...)}
	st := tenant.New(pool).WithVault(f.v)
	tn, _, err := st.CreateTenant(ctx, "stats")
	require.NoError(t, err)
	f.tenant = tn.ID
	u, err := st.CreateUser(ctx, tn.ID, "stats")
	require.NoError(t, err)
	f.user = u.ID
	for provider, mr := range f.samples {
		_, err := etl.WriteSynthetic(ctx, pool, f.v, tn.ID, u.ID, provider, mr)
		require.NoError(t, err)
	}

	var samples, buckets int
	require.NoError(t, pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM ohs_data.quantity_samples WHERE user_id = $1),
			(SELECT count(*) FROM ohs_data.quantity_hourly_sealed WHERE user_id = $1)`, f.user).
		Scan(&samples, &buckets))
	require.NotZero(t, samples, "the user has samples")
	require.NotZero(t, buckets, "the user has hourly buckets")
	// The merged view ranks a stream by its source slug: the writer leaves
	// it to the provider, which wantStats ranks by.
	var otherSlugs int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM ohs_data.quantity_samples
		WHERE user_id = $1 AND coalesce(source_slug, provider) <> provider`, f.user).Scan(&otherSlugs))
	require.Zero(t, otherSlugs)
	return f
}

// wantStats computes the buckets q must answer from the samples the fixture
// wrote, in the test, as the statistics are specified: one bucket per
// interval and stream (provider, source and unit) in the all view, ordered
// by them; per interval, in the merged view, the stream ranked first by the
// order of sources, then worn on the body (a watch), then by provider. The
// statistics cannot be computed in SQL any more: the values are sealed.
func wantStats(f statsFixture, q StatsQuery, order []string) []StatsBucket {
	loc := q.Location
	if loc == nil {
		loc = time.UTC
	}
	start, end := floorInterval(q.Start, q.Interval, loc), ceilInterval(q.End, q.Interval, loc)
	// intervalOf is the start of the interval holding at: local midnight, or
	// the hour the wall clock reads at the offset in force at at.
	intervalOf := func(at time.Time) time.Time {
		l := at.In(loc)
		if q.Interval == IntervalDay {
			return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
		}
		_, off := l.Zone()
		shift := time.Duration(off) * time.Second
		return at.Add(shift).Truncate(time.Hour).Add(-shift).In(loc)
	}
	type stream struct {
		start            int64
		provider, source string
	}
	index := map[stream]int{}
	var all []StatsBucket
	for provider, mr := range f.samples {
		if q.Provider != "" && provider != q.Provider {
			continue
		}
		for _, s := range mr.QuantitySamples {
			if s.QuantityType != q.Type || s.StartDate.Before(start) || !s.StartDate.Before(end) {
				continue
			}
			source := s.SourceBundleID
			if source == "" {
				source = s.SourceName
			}
			at := intervalOf(s.StartDate)
			k := stream{at.UnixMicro(), provider, source}
			i, ok := index[k]
			if !ok {
				unit := s.Unit
				worn := 1
				if strings.Contains(strings.ToLower(s.ProductType+s.SourceName), "watch") {
					worn = 0
				}
				i = len(all)
				index[k] = i
				all = append(all, StatsBucket{Start: at, Provider: provider, Source: source, Unit: &unit,
					Min: s.Value, Max: s.Value, worn: worn})
			}
			b := &all[i]
			b.Count++
			b.Sum += s.Value
			b.Min, b.Max = min(b.Min, s.Value), max(b.Max, s.Value)
		}
	}
	for i := range all {
		all[i].Avg = all[i].Sum / float64(all[i].Count)
	}
	slices.SortFunc(all, func(a, b StatsBucket) int {
		return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Source, b.Source))
	})
	out := all
	if q.View != ViewAll {
		out = nil
		for _, b := range all {
			if n := len(out); n > 0 && out[n-1].Start.Equal(b.Start) {
				best := &out[n-1]
				if cmp.Or(cmp.Compare(sourceRank(order, b.Provider), sourceRank(order, best.Provider)),
					cmp.Compare(b.worn, best.worn), cmp.Compare(b.Provider, best.Provider)) < 0 {
					*best = b
				}
				continue
			}
			out = append(out, b)
		}
	}
	if out == nil {
		out = []StatsBucket{}
	}
	for i := range out {
		out[i].worn = 0
	}
	return out
}

// asJSON is the answer as the API serves it.
func asJSON(t *testing.T, s Stats) string {
	t.Helper()
	b, err := json.MarshalIndent(s, "", " ")
	require.NoError(t, err)
	return string(b)
}

// Plan Task 14, review focus 1: the statistics computed in Go from sealed
// rows are the ones the samples written give, computed in the test. Every
// query is answered alike: hourly and daily, in UTC, in zones with a whole
// hour offset across a change of clocks (the sealed hourly buckets) and in
// zones at a half hour offset (the samples), merged and not, with and
// without a provider filter.
func TestSealedStatsMatchTheSamples(t *testing.T) {
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	// Around the end of daylight saving in Los Angeles (2026-11-01) and its
	// start in Adelaide (2026-10-04).
	f := newStatsFixture(t, [2]time.Time{day(10, 3), day(10, 5)}, [2]time.Time{day(10, 31), day(11, 3)})
	ctx := WithVault(context.Background(), f.v)
	order := fusion.NewPolicy(fusion.Priorities{fusion.All: {"apple_health", "oura"}}, nil)
	stored, err := policy(ctx, f.pool, f.tenant, f.user, Query{})
	require.NoError(t, err)

	n := 0
	for _, zoneName := range []string{"UTC", "America/Los_Angeles", "Europe/Paris", "Asia/Kolkata", "Australia/Adelaide"} {
		loc := zone(t, zoneName)
		for _, interval := range []string{IntervalHour, IntervalDay} {
			for _, view := range []View{ViewMerged, ViewAll} {
				for _, provider := range []string{"", "oura"} {
					for _, pol := range []*fusion.Policy{nil, &order} {
						q := StatsQuery{Type: "heart_rate", Interval: interval, Location: loc, View: view, Provider: provider,
							Policy: pol, Start: day(10, 2), End: day(11, 4)}
						name := fmt.Sprintf("%s %s %s provider=%q policy=%v", zoneName, interval, view, provider, pol != nil)
						ranked := stored.Order(q.Type)
						if pol != nil {
							ranked = pol.Order(q.Type)
						}
						want := wantStats(f, q, ranked)
						require.NotEmpty(t, want, name)

						got, err := SampleStats(ctx, f.pool, f.tenant, f.user, q)
						require.NoError(t, err, name)
						require.False(t, got.Truncated, name)
						require.Equal(t, asJSON(t, Stats{Buckets: want}), asJSON(t, Stats{Buckets: got.Buckets}), name)
						n++
					}
				}
			}
		}
	}
	assert.Equal(t, 80, n)

	// An empty range has no bucket, and a truncated answer says so.
	empty, err := SampleStats(ctx, f.pool, f.tenant, f.user, StatsQuery{Type: "heart_rate", Interval: IntervalDay,
		Start: day(1, 1), End: day(1, 3)})
	require.NoError(t, err)
	assert.Empty(t, empty.Buckets)
	assert.NotNil(t, empty.Buckets)

	was := MaxStatsRows
	MaxStatsRows = 5
	q := StatsQuery{Type: "heart_rate", Interval: IntervalHour, View: ViewAll, Start: day(10, 31), End: day(11, 1)}
	got, err := SampleStats(ctx, f.pool, f.tenant, f.user, q)
	MaxStatsRows = was
	require.NoError(t, err)
	assert.True(t, got.Truncated)
	assert.Equal(t, asJSON(t, Stats{Buckets: wantStats(f, q, nil)[:5]}), asJSON(t, Stats{Buckets: got.Buckets}))

	// Hours that hold sealed samples and have lost their buckets are
	// answered from the samples.
	_, err = f.pool.Exec(ctx, `DELETE FROM ohs_data.quantity_hourly_sealed WHERE user_id = $1 AND bucket >= $2`, f.user, day(10, 31))
	require.NoError(t, err)
	for _, view := range []View{ViewMerged, ViewAll} {
		q := StatsQuery{Type: "heart_rate", Interval: IntervalDay, View: view, Location: zone(t, "America/Los_Angeles"),
			Start: day(10, 2), End: day(11, 4)}
		got, err := SampleStats(ctx, f.pool, f.tenant, f.user, q)
		require.NoError(t, err)
		assert.Equal(t, asJSON(t, Stats{Buckets: wantStats(f, q, stored.Order(q.Type))}), asJSON(t, Stats{Buckets: got.Buckets}),
			"without buckets, %s", view)
	}
}

// A sealed bucket or sample that does not open fails the statistics: the
// answer never comes back with the bucket left out or a zero in its place.
func TestSealedStatsFailOnARowThatDoesNotOpen(t *testing.T) {
	day := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	f := newStatsFixture(t, [2]time.Time{day, day.Add(6 * time.Hour)})
	ctx := WithVault(context.Background(), f.v)
	q := StatsQuery{Type: "heart_rate", Interval: IntervalHour, Start: day, End: day.AddDate(0, 0, 1)}
	_, err := SampleStats(ctx, f.pool, f.tenant, f.user, q)
	require.NoError(t, err)

	// One bit of one hourly bucket.
	_, err = f.pool.Exec(ctx, `UPDATE ohs_data.quantity_hourly_sealed SET sealed = set_byte(sealed, length(sealed) - 1,
			get_byte(sealed, length(sealed) - 1) # 1)
		WHERE (tenant_id, user_id, quantity_type, provider, source_key, slug, worn, unit, bucket) IN (
			SELECT tenant_id, user_id, quantity_type, provider, source_key, slug, worn, unit, bucket
			FROM ohs_data.quantity_hourly_sealed WHERE user_id = $1 ORDER BY bucket DESC LIMIT 1)`, f.user)
	require.NoError(t, err)
	_, err = SampleStats(ctx, f.pool, f.tenant, f.user, q)
	var open *vault.OpenError
	require.ErrorAs(t, err, &open)
	assert.Equal(t, "quantity_hourly_sealed", open.Table)

	// The samples path (a half hour zone) meets a sample that does not open.
	_, err = f.pool.Exec(ctx, `UPDATE ohs_data.quantity_samples SET sealed = set_byte(sealed, 9, get_byte(sealed, 9) # 1)
		WHERE id = (SELECT max(id) FROM ohs_data.quantity_samples WHERE user_id = $1)`, f.user)
	require.NoError(t, err)
	q.Location = zone(t, "Asia/Kolkata")
	_, err = SampleStats(ctx, f.pool, f.tenant, f.user, q)
	require.ErrorAs(t, err, &open)
	assert.Equal(t, "quantity_samples", open.Table)

	// Without a vault the sealed rows are not readable at all.
	q.Location = time.UTC
	_, err = Samples(context.Background(), f.pool, f.tenant, f.user, Query{Type: "heart_rate"})
	assert.ErrorIs(t, err, vault.ErrNoVault)
}
