// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package synthtest_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	_ "github.com/soma-intelligence/open-health-sync/connectors/all"
	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/restate"
	"github.com/soma-intelligence/open-health-sync/internal/synth"
	"github.com/soma-intelligence/open-health-sync/internal/synth/applehealth"
	"github.com/soma-intelligence/open-health-sync/internal/synth/fitbit"
	"github.com/soma-intelligence/open-health-sync/internal/synth/oura"
	"github.com/soma-intelligence/open-health-sync/internal/synth/polar"
	"github.com/soma-intelligence/open-health-sync/internal/synth/synthtest"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

func TestCorrections(t *testing.T) {
	ctx := t.Context()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	raw, err := rawstore.Open("file://" + t.TempDir())
	require.NoError(t, err)
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "corrections")
	require.NoError(t, err)

	var checks []func(context.Context, string)
	for i, p := range []struct {
		slug    string
		persona synth.Persona
		render  synthtest.Render
		types   []string
	}{
		{applehealth.Slug, synth.PersonaActive, watchAndPhone, []string{"HKQuantityTypeIdentifierStepCount"}},
		{fitbit.Slug, synth.PersonaNightShift, fitbit.Lines, []string{"steps", "distance", "active-energy-burned", "floors"}},
		{polar.Slug, synth.PersonaSedentary, polar.Lines, []string{"activity"}},
		{oura.Slug, synth.PersonaCycle, oura.Lines, []string{"daily_activity"}},
	} {
		tl := synth.Build(synth.Options{Seed: uint64(i + 1), Persona: p.persona, Days: 30,
			Start: time.Date(2025, 2, 20, 0, 0, 0, 0, time.UTC)})
		loc := tl.Home
		if p.slug == polar.Slug {
			// Polar sends a calendar date without a zone. Place it in the
			// account's zone, including the short day in March.
			loc, err = time.LoadLocation("America/Los_Angeles")
			require.NoError(t, err)
		}
		lines := p.render(tl)
		c, ok := connector.Get(p.slug)
		require.True(t, ok)
		var files [][]synth.Line
		for _, typ := range p.types {
			var parts [2][]synth.Line
			next := 0
			for _, l := range lines {
				if l.DataType == typ {
					parts[next] = append(parts[next], l)
					next = 1 - next
				}
			}
			for _, part := range parts {
				require.Positive(t, len(part), "%s %s", p.slug, typ)
				for _, r := range synthtest.Run(c, part, tl.Opt.Now) {
					require.Equal(t, synthtest.Stored, r.Outcome, "%s %s", p.slug, typ)
					require.Zero(t, len(r.Broken), "%s %s", p.slug, typ)
				}
				files = append(files, part)
			}
		}
		want := knownDays(tl, p.slug)
		for _, order := range []string{"forward", "reverse"} {
			if order == "reverse" {
				slices.Reverse(files)
			}
			name := p.slug + "/" + order
			u, err := store.CreateUser(ctx, tn.ID, name)
			require.NoError(t, err)
			_, err = store.SetUserTimezone(ctx, tn.ID, u.ID, loc.String())
			require.NoError(t, err)
			for _, file := range files {
				processFile(t, pool, raw, tn.ID, u.ID, p.slug, file)
			}
			check := func(ctx context.Context, stage string) {
				label := name + "/" + stage
				checkDays(t, ctx, pool, tn.ID, u.ID, label, loc, tl.Days, want)
				if p.slug == polar.Slug {
					samples, err := read.Samples(ctx, pool, tn.ID, u.ID, read.Query{Type: model.QTStepCount})
					require.NoError(t, err)
					require.Equal(t, 30, len(samples.Records), label)
					for i, s := range samples.Records {
						midnight, err := time.ParseInLocation(time.DateOnly, tl.Days[i].Date, loc)
						require.NoError(t, err)
						require.True(t, s.StartDate.Equal(midnight), "%s %s: wrong midnight", label, tl.Days[i].Date)
					}
				}
			}
			check(ctx, "clear")
			checks = append(checks, check)
		}
	}
	pass := func(ctx context.Context, v *vault.Vault, stage string) {
		_, err := restate.RequestAll(ctx, pool)
		require.NoError(t, err)
		r := etl.Restater{Pool: pool, Vault: v, Share: 1}
		n, err := r.Pass(ctx)
		require.NoError(t, err)
		require.Equal(t, len(checks), n)
		for _, check := range checks {
			check(ctx, stage)
		}
	}
	pass(ctx, nil, "clear-pass")
	root, err := vault.OpenProvider(ctx, config.Vault{Provider: "local", RootKey: bytes.Repeat([]byte{7}, 32)})
	require.NoError(t, err)
	v := vault.New(pool, root, vault.Options{CanOpen: true})
	report, err := vault.Seal(ctx, v, pool, raw, vault.SealOptions{Rows: etl.Sealer{}})
	require.NoError(t, err)
	require.Positive(t, report.TotalRows())
	status, err := vault.Status(ctx, pool)
	require.NoError(t, err)
	require.True(t, status.Sealed())
	sealed := vault.NewContext(ctx, v)
	for _, check := range checks {
		check(sealed, "sealed")
	}
	pass(sealed, v, "sealed-pass")
	status, err = vault.Status(ctx, pool)
	require.NoError(t, err)
	require.True(t, status.Sealed())
}

// The phone undercounts the morning that the watch saw. Only the phone
// records the afternoon. Neither device alone gives the day's total.
func watchAndPhone(tl *synth.Timeline) []synth.Line {
	g := applehealth.NewGenerator(tl)
	r := synth.NewRand(tl.Opt.Seed, "steps")
	const typ = "HKQuantityTypeIdentifierStepCount"
	var lines []synth.Line
	add := func(s applehealth.Source, start, end time.Time, steps float64) {
		b, err := json.Marshal(synth.Doc{"uuid": r.UUID(), "quantityType": typ, "unit": "count", "value": steps,
			"startDate": start, "endDate": end, "sourceName": s.Name, "sourceBundleId": s.Bundle, "productType": s.ProductType})
		if err != nil {
			panic(err)
		}
		lines = append(lines, synth.Line{DataType: typ, Day: start.UTC().Truncate(24 * time.Hour), JSON: b})
	}
	for _, d := range tl.Days {
		noon := synth.AtLocal(d, 12)
		am := tl.Steps(d.Start, noon)
		add(g.Watch, d.Start, noon, am)
		add(g.Phone, d.Start, noon, math.Floor(am/2))
		add(g.Phone, noon, d.End, tl.Totals(d).Steps-am)
	}
	return lines
}

func processFile(t *testing.T, pool *pgxpool.Pool, raw rawstore.Store, tn, user uuid.UUID, slug string, lines []synth.Line) {
	t.Helper()
	ctx := t.Context()
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	for _, l := range lines {
		_, err := fmt.Fprintf(z, "%s\n", l.JSON)
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	batch := uuid.NewString()
	key := rawstore.Key(tn, user, slug, lines[0].Day, batch, 0)
	require.NoError(t, raw.Put(ctx, key, bytes.NewReader(buf.Bytes())))
	_, err := pool.Exec(ctx, `INSERT INTO ohs_sync.raw_objects
		(tenant_id, user_id, provider, key, content_hash, size_bytes, batch, part, data_type)
		VALUES ($1,$2,$3,$4,$5,$6,$7,0,$8)`,
		tn, user, slug, key, fmt.Sprintf("%x", sha256.Sum256(buf.Bytes())), buf.Len(), batch, lines[0].DataType)
	require.NoError(t, err)
	_, err = etl.Process(ctx, pool, raw, queue.ETLJob{TenantID: tn, UserID: user, Provider: slug, Key: key, Tier: queue.TierStandard})
	require.NoError(t, err)
}

type dailyFigures map[string][]float64

func knownDays(tl *synth.Timeline, slug string) dailyFigures {
	want := dailyFigures{}
	for _, d := range tl.Days {
		tot := tl.Totals(d)
		add := func(q string, n float64) { want[q] = append(want[q], n) }
		switch slug {
		case fitbit.Slug:
			// The export skips intervals with no steps and rounds each
			// interval separately, before the day is summed.
			var steps, mm, hundredths float64
			const step = 15 * time.Minute
			for _, a := range tl.Every(d.Start, d.End, step) {
				b := a.Add(step)
				if n := tl.Steps(a, b); n > 0 {
					steps += n
					mm += math.Round(tl.Distance(a, b) * 1000)
					hundredths += math.Round(tl.ActiveEnergy(a, b) * 100)
				}
			}
			add(model.QTStepCount, steps)
			add(model.QTDistanceWalkingRunning, mm/1000)
			add(model.QTActiveEnergyBurned, hundredths/100)
			add(model.QTFlightsClimbed, tot.FloorsUp)
		case polar.Slug, oura.Slug:
			add(model.QTStepCount, tot.Steps)
			add(model.QTActiveEnergyBurned, math.Round(tot.ActiveKcal))
			add(model.QTTotalEnergyBurned, math.Round(tot.ActiveKcal+tot.BasalKcal))
			dist := tot.DistanceM
			if slug == oura.Slug {
				dist = math.Round(dist * 1.1) // equivalent walking distance
			}
			add(model.QTDistanceWalkingRunning, dist)
		case applehealth.Slug:
			add(model.QTStepCount, tot.Steps)
		}
	}
	return want
}

func checkDays(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tn, user uuid.UUID, name string, loc *time.Location, days []synth.Day, want dailyFigures) {
	t.Helper()
	page, err := read.Daily(ctx, pool, tn, user, read.Query{})
	require.NoError(t, err)
	require.Equal(t, 30, len(page.Records), name)
	start, err := time.ParseInLocation(time.DateOnly, days[0].Date, loc)
	require.NoError(t, err)
	for q, expected := range want {
		stats, err := read.SampleStats(ctx, pool, tn, user, read.StatsQuery{Type: q, Interval: read.IntervalDay, Start: start, End: start.AddDate(0, 0, 30)})
		require.NoError(t, err)
		require.Equal(t, loc.String(), stats.TimeZone, name)
		require.False(t, stats.Truncated)
		require.Equal(t, 30, len(stats.Buckets), "%s %s", name, q)
		for i, d := range page.Records {
			label := name + " " + days[i].Date + " " + q
			require.Equal(t, days[i].Date, d.Date, label)
			b := stats.Buckets[i]
			require.True(t, b.Start.Equal(start.AddDate(0, 0, i)), label)
			var value float64
			switch q {
			case model.QTStepCount:
				require.NotNil(t, d.StepCount, label)
				value = float64(*d.StepCount)
			case model.QTFlightsClimbed:
				require.NotNil(t, d.FloorsClimbed, label)
				value = float64(*d.FloorsClimbed)
			case model.QTDistanceWalkingRunning:
				require.NotNil(t, d.DistanceM, label)
				value = *d.DistanceM
			case model.QTActiveEnergyBurned:
				require.NotNil(t, d.ActiveKcal, label)
				value = *d.ActiveKcal
			case model.QTTotalEnergyBurned:
				require.NotNil(t, d.TotalKcal, label)
				value = *d.TotalKcal
			}
			require.True(t, math.Abs(value-expected[i]) < 1e-7, "%s: daily differs from timeline", label)
			require.True(t, value == b.Sum, "%s: stats differ from daily", label)
		}
	}
}

func TestWithingsConsecutiveDays(t *testing.T) {
	ctx := t.Context()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	raw, err := rawstore.Open("file://" + t.TempDir())
	require.NoError(t, err)
	store := tenant.New(pool)
	tn, _, err := store.CreateTenant(ctx, "activity")
	require.NoError(t, err)
	u, err := store.CreateUser(ctx, tn.ID, "tracker")
	require.NoError(t, err)
	_, err = store.SetUserTimezone(ctx, tn.ID, u.ID, "America/Santiago")
	require.NoError(t, err)
	start := time.Date(2026, 9, 5, 4, 0, 0, 0, time.UTC)
	file := []synth.Line{
		{DataType: "activity", Day: start, JSON: []byte(`{"date":"2026-09-05","timezone":"America/Santiago","deviceid":"a","steps":100}`)},
		{DataType: "activity", Day: start, JSON: []byte(`{"date":"2026-09-06","timezone":"America/Santiago","deviceid":"a","steps":200}`)},
	}
	check := func(ctx context.Context) {
		days, err := read.Daily(ctx, pool, tn.ID, u.ID, read.Query{})
		require.NoError(t, err)
		require.Len(t, days.Records, 2)
		stats, err := read.SampleStats(ctx, pool, tn.ID, u.ID, read.StatsQuery{Type: model.QTStepCount, Interval: read.IntervalDay, Start: start, End: start.Add(47 * time.Hour)})
		require.NoError(t, err)
		require.Len(t, stats.Buckets, 2)
		for i, date := range []string{"2026-09-05", "2026-09-06"} {
			require.Equal(t, date, days.Records[i].Date)
			require.NotNil(t, days.Records[i].StepCount)
			require.True(t, *days.Records[i].StepCount == 100*(i+1))
			b := stats.Buckets[i]
			require.True(t, b.Start.Equal(start.Add(time.Duration(i)*24*time.Hour)))
			require.True(t, b.Count == 1 && b.Sum == float64(*days.Records[i].StepCount))
		}
	}
	for range 2 {
		processFile(t, pool, raw, tn.ID, u.ID, "withings", file)
		check(ctx)
		slices.Reverse(file)
	}
	root, err := vault.OpenProvider(ctx, config.Vault{Provider: "local", RootKey: bytes.Repeat([]byte{7}, 32)})
	require.NoError(t, err)
	v := vault.New(pool, root, vault.Options{CanOpen: true})
	_, err = vault.Seal(ctx, v, pool, raw, vault.SealOptions{Rows: etl.Sealer{}})
	require.NoError(t, err)
	status, err := vault.Status(ctx, pool)
	require.NoError(t, err)
	require.True(t, status.Sealed())
	check(vault.NewContext(ctx, v))
}
