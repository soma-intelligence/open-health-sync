// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package consent_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/consent"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
	"github.com/soma-intelligence/open-health-sync/internal/vault/vaulttest"
)

func set(t *testing.T, pool *pgxpool.Pool, ten, user uuid.UUID, provider string, granted ...string) []consent.Change {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	ch, err := consent.Set(ctx, tx, ten, user, provider, granted, "key-1", "form v2")
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	return ch
}

// beforeSeal is a test database on the schema before migration 0061, where
// a fixture can still be written clear, its vault, and a tenant and a user
// with keys. A test writes its clear rows, then calls vaulttest.Seal, which
// seals them and migrates to the latest schema, as an upgraded instance
// does; rows written after that are sealed. url is for vaulttest.Seal.
func beforeSeal(t *testing.T) (url string, pool *pgxpool.Pool, v *vault.Vault, ten, user uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	url = vaulttest.DB(t)
	pool, err := db.Open(ctx, url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	v = vaulttest.New(t, pool)
	st := tenant.New(pool).WithVault(v)
	tn, _, err := st.CreateTenant(ctx, "purge")
	require.NoError(t, err)
	u, err := st.CreateUser(ctx, tn.ID, "purge-1")
	require.NoError(t, err)
	return url, pool, v, tn.ID, u.ID
}

// drain runs the purger until no purge is queued.
func drain(t *testing.T, purger *consent.Purger) {
	t.Helper()
	for {
		did, err := purger.Once(context.Background())
		require.NoError(t, err)
		if !did {
			return
		}
	}
}

func count(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func TestSetListHistory(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	defer pool.Close()
	ten, user := uuid.New(), uuid.New()

	p, err := consent.Load(ctx, pool, ten, user, "oura", false)
	require.NoError(t, err)
	assert.False(t, p.Recorded)
	assert.True(t, p.Allows(consent.Heart))

	ch := set(t, pool, ten, user, "oura", consent.Heart, consent.Sleep)
	assert.Equal(t, []consent.Change{{Category: consent.Heart, Granted: true}, {Category: consent.Sleep, Granted: true}}, ch,
		"a first consent reports grants only")
	assert.Equal(t, len(consent.Categories)-2, count(t, pool,
		`SELECT count(*) FROM ohs_sync.consent_purges WHERE user_id = $1`, user),
		"each category left out of a first consent queues a purge of what may be stored")

	p, err = consent.Load(ctx, pool, ten, user, "oura", false)
	require.NoError(t, err)
	assert.True(t, p.Recorded)
	assert.True(t, p.Allows(consent.Heart))
	assert.False(t, p.Allows(consent.Location))

	assert.Empty(t, set(t, pool, ten, user, "oura", consent.Sleep, consent.Heart), "the same consent changes nothing")
	ch = set(t, pool, ten, user, "oura", consent.Heart, consent.Glucose)
	assert.ElementsMatch(t, []consent.Change{{Category: consent.Glucose, Granted: true}, {Category: consent.Sleep, Granted: false}}, ch)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = consent.Set(ctx, tx, ten, user, "oura", []string{"genome"}, "", "")
	require.ErrorIs(t, err, consent.ErrUnknownCategory)
	require.NoError(t, tx.Rollback(ctx))

	set(t, pool, ten, user, "withings", consent.Body)
	srcs, err := consent.List(ctx, pool, ten, user)
	require.NoError(t, err)
	require.Len(t, srcs, 2)
	assert.Equal(t, "oura", srcs[0].Provider)
	require.Len(t, srcs[0].Categories, len(consent.Categories))
	assert.Equal(t, consent.Activity, srcs[0].Categories[0].Category, "categories in documentation order")
	byCat := map[string]consent.Category{}
	for _, c := range srcs[0].Categories {
		byCat[c.Category] = c
	}
	assert.True(t, byCat[consent.Heart].Granted)
	assert.NotNil(t, byCat[consent.Heart].GrantedAt)
	assert.False(t, byCat[consent.Sleep].Granted)
	assert.NotNil(t, byCat[consent.Sleep].RevokedAt)
	assert.NotNil(t, byCat[consent.Sleep].GrantedAt, "a revoked category keeps when it was granted")
	assert.Nil(t, byCat[consent.Location].GrantedAt)

	other, err := consent.List(ctx, pool, uuid.New(), user)
	require.NoError(t, err)
	assert.Empty(t, other, "another tenant sees nothing")

	evs, next, err := consent.History(ctx, pool, ten, user, 0, 0)
	require.NoError(t, err)
	assert.Zero(t, next)
	require.Len(t, evs, 5, "2 grants, 1 grant and 1 revocation, 1 grant")
	assert.Equal(t, "withings", evs[0].Provider, "newest first")
	assert.Equal(t, "key-1", evs[0].ActorID)
	assert.Equal(t, "form v2", evs[0].Evidence)

	page, next, err := consent.History(ctx, pool, ten, user, 0, 2)
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.NotZero(t, next)
	rest, last, err := consent.History(ctx, pool, ten, user, next, 10)
	require.NoError(t, err)
	assert.Len(t, rest, 3)
	assert.Zero(t, last)
}

func TestPurge(t *testing.T) {
	ctx := context.Background()
	url, pool, v, ten, user := beforeSeal(t)
	at := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	id := func(sql string, args ...any) int64 {
		t.Helper()
		var n int64
		require.NoError(t, pool.QueryRow(ctx, sql, args...).Scan(&n))
		return n
	}
	// The records are written clear, then sealed with the rest (see
	// beforeSeal). The workout id of each source is kept for the rows below.
	workouts := map[string]int64{}
	seed := func(provider string) {
		h := func(s string) string { return fmt.Sprintf("%s-%s", provider, s) }
		exec(`INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, value, start_date, content_hash)
			VALUES ($1, $2, $3, 'heart_rate', 61, $4, $5)`, ten, user, provider, at, h("hr"))
		exec(`INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, value, start_date, content_hash)
			VALUES ($1, $2, $3, 'step_count', 100, $4, $5)`, ten, user, provider, at, h("steps"))
		for _, qt := range []string{"heart_rate", "step_count"} {
			exec(`INSERT INTO ohs_data.quantity_hourly_sealed (tenant_id, user_id, quantity_type, provider, source_key, slug, worn, unit, bucket, sealed)
				VALUES ($1, $2, $3, $4, '\x01', $4, false, '', $5, '\x02')`, ten, user, qt, provider, at)
		}
		s := id(`INSERT INTO ohs_data.sleep_sessions (tenant_id, user_id, provider, bedtime_start, content_hash)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`, ten, user, provider, at, h("sleep"))
		exec(`INSERT INTO ohs_data.sleep_phases (tenant_id, user_id, session_id, phase, start_date, duration_s, content_hash)
			VALUES ($1, $2, $3, 'deep', $4, 600, $5)`, ten, user, s, at, h("phase"))
		workouts[provider] = id(`INSERT INTO ohs_data.workouts (tenant_id, user_id, provider, activity_type, start_date, content_hash)
			VALUES ($1, $2, $3, 'running', $4, $5) RETURNING id`, ten, user, provider, at, h("workout"))
	}
	// The per-point rows and the series blobs are written after the seal,
	// which would move per-point rows into blobs of their own. The purge
	// never opens them: a placeholder stands for their sealed value.
	points := func(provider string) {
		h := func(s string) string { return fmt.Sprintf("%s-%s", provider, s) }
		w := workouts[provider]
		exec(`INSERT INTO ohs_data.heartbeat_samples (tenant_id, user_id, provider, series_id, "timestamp", content_hash, sealed)
			VALUES ($1, $2, $3, 'series', $4, $5, '\x02')`, ten, user, provider, at, h("beat"))
		exec(`INSERT INTO ohs_data.route_points (tenant_id, user_id, workout_id, "timestamp", content_hash, sealed)
			VALUES ($1, $2, $3, $4, $5, '\x02')`, ten, user, w, at, h("route"))
		// A heartbeat series of 3 beats and the workout's route of 4 points,
		// stored as series blobs.
		exec(`INSERT INTO ohs_data.series_blobs (tenant_id, user_id, kind, provider, parent, format, start_at, end_at, point_count, sealed)
			VALUES ($1, $2, 3, $3, 'blob-series', 1, $4, $4, 3, '\x02'), ($1, $2, 2, $3, $5::bigint::text, 1, $4, $4, 4, '\x02')`,
			ten, user, provider, at, w)
	}
	seed("oura")
	seed("withings")
	vaulttest.Seal(t, url, pool, v, nil)
	points("oura")
	points("withings")
	rows := func(provider, sql string) int {
		return count(t, pool, sql+` WHERE tenant_id = $1 AND user_id = $2 AND provider = $3`, ten, user, provider)
	}

	set(t, pool, ten, user, "oura", consent.Heart, consent.Sleep, consent.Activity, consent.Location)
	purger := consent.NewPurger(pool).WithVault(v)
	drain(t, purger)
	assert.Equal(t, 2, rows("oura", `SELECT count(*) FROM ohs_data.quantity_samples`), "nothing granted was purged")

	set(t, pool, ten, user, "oura", consent.Sleep, consent.Activity)
	drain(t, purger)
	assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM ohs_data.quantity_samples
		WHERE user_id = $1 AND provider = 'oura' AND quantity_type = 'step_count'`, user))
	assert.Zero(t, count(t, pool, `SELECT count(*) FROM ohs_data.quantity_samples
		WHERE user_id = $1 AND provider = 'oura' AND quantity_type = 'heart_rate'`, user), "heart revoked")
	assert.Zero(t, count(t, pool, `SELECT count(*) FROM ohs_data.quantity_hourly_sealed
		WHERE user_id = $1 AND provider = 'oura' AND quantity_type = 'heart_rate'`, user), "the hourly buckets go with the samples")
	assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM ohs_data.quantity_hourly_sealed
		WHERE user_id = $1 AND provider = 'oura' AND quantity_type = 'step_count'`, user))
	assert.Zero(t, rows("oura", `SELECT count(*) FROM ohs_data.heartbeat_samples`))
	assert.Zero(t, rows("oura", `SELECT count(*) FROM ohs_data.series_blobs`), "the heartbeat and route blobs go")
	assert.Zero(t, count(t, pool, `SELECT count(*) FROM ohs_data.route_points WHERE user_id = $1 AND workout_id IN
		(SELECT id FROM ohs_data.workouts WHERE provider = 'oura')`, user), "location revoked")
	assert.Equal(t, 1, rows("oura", `SELECT count(*) FROM ohs_data.workouts`), "the workout stays")
	assert.Equal(t, 1, rows("oura", `SELECT count(*) FROM ohs_data.sleep_sessions`))

	assert.Equal(t, 2, rows("withings", `SELECT count(*) FROM ohs_data.quantity_samples`), "another source is untouched")
	assert.Equal(t, 2, rows("withings", `SELECT count(*) FROM ohs_data.quantity_hourly_sealed`))
	assert.Equal(t, 1, rows("withings", `SELECT count(*) FROM ohs_data.heartbeat_samples`))
	assert.Equal(t, 2, rows("withings", `SELECT count(*) FROM ohs_data.series_blobs`))
	assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM ohs_data.route_points WHERE user_id = $1 AND workout_id IN
		(SELECT id FROM ohs_data.workouts WHERE provider = 'withings')`, user))

	var deleted int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT rows_deleted FROM ohs_sync.consent_purges
		WHERE user_id = $1 AND provider = 'oura' AND category = 'heart' AND rows_deleted > 0`, user).Scan(&deleted))
	assert.Equal(t, int64(5), deleted, "the heart rate sample, the heartbeat row and the 3 beats of the blob, not the derived bucket")

	// A purge queued then overtaken by a new grant keeps the data.
	set(t, pool, ten, user, "oura", consent.Activity)
	set(t, pool, ten, user, "oura", consent.Activity, consent.Sleep)
	drain(t, purger)
	assert.Equal(t, 1, rows("oura", `SELECT count(*) FROM ohs_data.sleep_sessions`))
	assert.Zero(t, count(t, pool, `SELECT count(*) FROM ohs_sync.consent_purges WHERE finished_at IS NULL`))
}

// TestPurgeFigures: revoking heart (or sleep, or respiratory) takes the
// figures of that category out of the sleep sessions, workouts and daily
// summaries that stay, from that source only. The rows are written clear and
// sealed by the seal command, as on an upgraded instance.
func TestPurgeFigures(t *testing.T) {
	ctx := context.Background()
	url, pool, v, ten, user := beforeSeal(t)
	at := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	for _, provider := range []string{"oura", "withings"} {
		_, err := pool.Exec(ctx, `INSERT INTO ohs_data.sleep_sessions (tenant_id, user_id, provider, bedtime_start,
				sleep_score, hrv_avg_ms, resting_hr, respiratory_rate, spo2_avg, content_hash)
			VALUES ($1, $2, $3, $4, 80, 50, 52, 14, 96, $3)`, ten, user, provider, at)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO ohs_data.workouts (tenant_id, user_id, provider, activity_type, start_date,
				avg_heart_rate, max_heart_rate, vo2_max, content_hash)
			VALUES ($1, $2, $3, 'running', $4, 140, 170, 48, $3)`, ten, user, provider, at)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO ohs_data.daily_summaries (tenant_id, user_id, provider, summary_date,
				step_count, sleep_score, resting_hr, hrv_avg_ms, content_hash)
			VALUES ($1, $2, $3, '2026-09-01', 9000, 80, 52, 50, $3)`, ten, user, provider)
		require.NoError(t, err)
	}
	vaulttest.Seal(t, url, pool, v, nil)
	set(t, pool, ten, user, "oura", consent.Activity)
	drain(t, consent.NewPurger(pool).WithVault(v))

	// The figures of the source's workout and day, opened.
	figures := func(provider string) []any {
		w := vaulttest.Rows(t, pool, v, ten, user, "workouts", "avg_heart_rate, max_heart_rate, vo2_max", "r.provider = $3", provider)
		d := vaulttest.Rows(t, pool, v, ten, user, "daily_summaries", "resting_hr, hrv_avg_ms, sleep_score", "r.provider = $3", provider)
		require.Len(t, w, 1)
		require.Len(t, d, 1)
		return []any{w[0]["avg_heart_rate"], w[0]["max_heart_rate"], w[0]["vo2_max"],
			d[0]["resting_hr"], d[0]["hrv_avg_ms"], d[0]["sleep_score"]}
	}
	for _, f := range figures("oura") {
		assert.Nil(t, f, "the heart, respiratory and sleep figures of oura are gone")
	}
	day := vaulttest.Rows(t, pool, v, ten, user, "daily_summaries", "step_count", "r.provider = 'oura'")
	require.Len(t, day, 1, "the day stays")
	assert.EqualValues(t, 9000, day[0]["step_count"], "with its steps")
	for _, f := range figures("withings") {
		assert.NotNil(t, f, "another source is untouched")
	}
	assert.Zero(t, count(t, pool, `SELECT count(*) FROM ohs_data.sleep_sessions
		WHERE tenant_id = $1 AND user_id = $2 AND provider = 'oura'`, ten, user), "sleep revoked: the session goes")
}

// TestPurgeAliases: the record aliases of purged rows go with them. An alias
// keeps the row's content hash and start, enough to brute-force the value.
// An alias whose row is already gone goes too. The aliases of rows that stay,
// and of another source, stay.
func TestPurgeAliases(t *testing.T) {
	ctx := context.Background()
	url, pool, v, ten, user := beforeSeal(t)
	at := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	for _, provider := range []string{"apple_health", "withings"} {
		h := func(s string) string { return fmt.Sprintf("%s-%s", provider, s) }
		exec(`INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, value, start_date, content_hash)
			VALUES ($1, $2, $3, 'heart_rate', 61, $4, $5)`, ten, user, provider, at, h("hr"))
		exec(`INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, value, start_date, content_hash)
			VALUES ($1, $2, $3, 'step_count', 100, $4, $5)`, ten, user, provider, at, h("steps"))
		exec(`INSERT INTO ohs_data.nutrition_logs (tenant_id, user_id, provider, start_date, content_hash)
			VALUES ($1, $2, $3, $4, $5)`, ten, user, provider, at, h("meal"))
		for _, a := range []struct{ id, table, hash string }{
			{"UUID-HR", "quantity_samples", h("hr")},
			{"UUID-HR-COPY", "quantity_samples", h("hr")},
			{"UUID-STEPS", "quantity_samples", h("steps")},
			{"UUID-MEAL", "nutrition_logs", h("meal")},
			{"UUID-MEAL-GONE", "nutrition_logs", h("meal-gone")},
		} {
			exec(`INSERT INTO ohs_data.record_aliases (tenant_id, user_id, provider, external_id, record_table, content_hash, start_time)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`, ten, user, provider, a.id, a.table, a.hash, at)
		}
	}
	vaulttest.Seal(t, url, pool, v, nil)
	set(t, pool, ten, user, "apple_health", consent.Activity)
	drain(t, consent.NewPurger(pool).WithVault(v))
	aliases := func(provider string) []string {
		rows, err := pool.Query(ctx, `SELECT external_id FROM ohs_data.record_aliases
			WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 ORDER BY external_id`, ten, user, provider)
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return ids
	}
	assert.Equal(t, []string{"UUID-STEPS"}, aliases("apple_health"), "heart and nutrition revoked: their aliases go")
	assert.Equal(t, []string{"UUID-HR", "UUID-HR-COPY", "UUID-MEAL", "UUID-MEAL-GONE", "UUID-STEPS"}, aliases("withings"),
		"another source is untouched")
}

// An ETL job holds its user FOR SHARE until it commits, and recomputes the
// hourly buckets of what it writes. A purge queued meanwhile waits for it: once
// both commit, the revoked category has no bucket left, whatever the job wrote.
func TestPurgeWaitsForEtlJob(t *testing.T) {
	ctx := context.Background()
	url, pool, v, ten, user := beforeSeal(t)
	at := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	bucket := `INSERT INTO ohs_data.quantity_hourly_sealed (tenant_id, user_id, quantity_type, provider, source_key, slug, worn, unit, bucket, sealed)
		VALUES ($1, $2, 'heart_rate', 'oura', '\x01', 'oura', false, '', $3, '\x02')`
	_, err := pool.Exec(ctx, `INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, value, start_date, content_hash)
		VALUES ($1, $2, 'oura', 'heart_rate', 61, $3, 'hr')`, ten, user, at)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, bucket, ten, user, at)
	require.NoError(t, err)
	vaulttest.Seal(t, url, pool, v, nil)

	// The job's write transaction, as the ETL takes it: the user FOR SHARE,
	// then a bucket of the next hour.
	job, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = job.Rollback(ctx) }()
	var status string
	require.NoError(t, job.QueryRow(ctx, `SELECT status FROM ohs_core.end_users WHERE tenant_id = $1 AND id = $2 FOR SHARE`,
		ten, user).Scan(&status))
	_, err = job.Exec(ctx, bucket, ten, user, at.Add(time.Hour))
	require.NoError(t, err)

	set(t, pool, ten, user, "oura", consent.Sleep)
	done := make(chan error, 1)
	go func() {
		purger := consent.NewPurger(pool).WithVault(v)
		for {
			did, err := purger.Once(ctx)
			if err != nil || !did {
				done <- err
				return
			}
		}
	}()
	select {
	case err := <-done:
		t.Fatalf("the purge ran while the job held the user (err %v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, job.Commit(ctx))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the purge did not finish after the job committed")
	}
	assert.Zero(t, count(t, pool, `SELECT count(*) FROM ohs_data.quantity_hourly_sealed
		WHERE user_id = $1 AND quantity_type = 'heart_rate'`, user), "no bucket of the revoked category is left")
	assert.Zero(t, count(t, pool, `SELECT count(*) FROM ohs_data.quantity_samples WHERE user_id = $1`, user))
}
