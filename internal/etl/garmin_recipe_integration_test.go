// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/garmin"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// rideRecipe is the SQL of the recipe "Distance of rides in older epochs" of
// docs/connectors/garmin.md, for one user.
func rideRecipe(t *testing.T, tenant, user uuid.UUID) string {
	t.Helper()
	doc, err := os.ReadFile("../../docs/connectors/garmin.md")
	require.NoError(t, err)
	_, after, ok := strings.Cut(string(doc), "**Distance of rides in older epochs.**")
	require.True(t, ok, "the recipe is in the doc")
	_, after, ok = strings.Cut(after, "```sql\n")
	require.True(t, ok)
	sql, _, ok := strings.Cut(after, "```")
	require.True(t, ok)
	return strings.NewReplacer("<tenant id>", tenant.String(), "<user id>", user.String()).Replace(sql)
}

// oldEpochs maps an epoch as the releases before the recipe did: its distance
// is walking and running, whatever the activity.
func oldEpochs(c connector.Connector) func(connector.RawRecord) (model.MapResult, error) {
	return func(r connector.RawRecord) (model.MapResult, error) {
		res, err := c.Map(r)
		for i := range res.QuantitySamples {
			s := &res.QuantitySamples[i]
			if !strings.HasPrefix(s.QuantityType, "distance_") {
				continue
			}
			activity, _ := s.Metadata["activity_type"].(string)
			s.ExternalID = strings.TrimSuffix(s.ExternalID, s.QuantityType) + model.QTDistanceWalkRunIntday
			s.QuantityType = model.QTDistanceWalkRunIntday
			s.ContentHash = model.ComputeContentHash(map[string]string{
				"user_id": r.UserID, "provider": garmin.Slug, "data_type": garmin.DataTypeEpochs,
				"quantity_type": s.QuantityType, "start_date": s.StartDate.Format(time.RFC3339), "activity_type": activity,
			})
		}
		return res, err
	}
}

// The recipe of the Garmin guide removes the rides stored as walking from
// sealed, compressed rows and from the hourly statistics, and keeps every
// walk: the replay rebuilds the hours whose raw file is there, `ohs vault
// seal` the others.
func TestGarminRideRecipe(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	at := time.Date(2026, 3, 2, 8, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return at.Add(24 * time.Hour) }
	epoch := func(activity string, start time.Time, metres int) string {
		return fmt.Sprintf(`{"userId":"u","summaryId":"s-%d-%s","activityType":%q,"startTimeInSeconds":%d,`+
			`"durationInSeconds":900,"distanceInMeters":%d}`, start.Unix(), activity, activity, start.Unix(), metres)
	}
	hour := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	lines := []string{
		epoch("CYCLING", hour(0), 5000),     // 08:00 a ride only
		epoch("lap_swimming", hour(1), 700), // 09:00 a swim and a walk
		epoch("WALKING", hour(1).Add(15*time.Minute), 300),
		epoch("WALKING", hour(2), 400),            // 10:00 a walk only
		epoch("BACKCOUNTRY_SKIING", hour(3), 900), // 11:00 names the mapper keeps on foot
		epoch("SKATEBOARDING", hour(3), 800),
	}
	gone := []string{ // 13:00 a ride and a walk whose raw file is gone
		epoch("CYCLING", hour(5), 6000), epoch("WALKING", hour(5).Add(15*time.Minute), 350),
	}

	current := garmin.New(garmin.Options{})
	e.register(garmin.Slug, oldEpochs(current))
	e.process(e.upload(e.tenant, e.user, garmin.Slug, garmin.DataTypeEpochs, lines...))
	lost := e.upload(e.tenant, e.user, garmin.Slug, garmin.DataTypeEpochs, gone...)
	e.process(lost)
	e.exec(`DELETE FROM ohs_sync.raw_objects WHERE key = $1`, lost.Key)
	// Another provider has a walk in that last hour.
	e.register("fitbit", hourMap)
	e.process(e.upload(e.tenant, e.user, "fitbit", "x",
		hs(model.QTDistanceWalkRunIntday, 120, "m", hour(5).Add(30*time.Minute), "source", "Fitbit")))
	other := e.newUser(e.tenant)
	e.process(e.upload(e.tenant, other, garmin.Slug, garmin.DataTypeEpochs, lines...))

	walked := func(user uuid.UUID) int {
		var n int
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM ohs_data.quantity_samples
			WHERE tenant_id = $1 AND user_id = $2 AND quantity_type = $3 AND provider = 'garmin' AND sealed IS NOT NULL AND metadata IS NULL`,
			e.tenant, user, model.QTDistanceWalkRunIntday).Scan(&n))
		return n
	}
	require.Equal(t, 8, walked(e.user), "every distance is a sealed walking row before the recipe")
	stats := func(at time.Time, qt string) bucketStats {
		return e.storedBuckets("Garmin", "Fitbit")[bucket{qt, garmin.Slug, "Garmin", garmin.Slug, false, "m", at}]
	}
	require.Equal(t, bucketStats{1, 5000, 5000, 5000}, stats(hour(0), model.QTDistanceWalkRunIntday))
	require.Equal(t, bucketStats{2, 1000, 300, 700}, stats(hour(1), model.QTDistanceWalkRunIntday))
	e.exec(`SELECT compress_chunk(c, true) FROM show_chunks('ohs_data.quantity_samples') c`)

	// The upgrade, then the recipe.
	e.reg = connector.NewRegistry()
	e.reg.Register(current)
	// A writer of this user holds the lock that the writers of samples and of
	// hourly statistics take (the code's own key): the recipe waits for it.
	writer, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Rollback(ctx) })
	require.NoError(t, lockUserTable(ctx, writer, tQuantity, scope{tenant: e.tenant, user: e.user}))
	finished := make(chan error, 1)
	go func() {
		_, err := e.pool.Exec(ctx, rideRecipe(t, e.tenant, e.user), pgx.QueryExecModeSimpleProtocol)
		finished <- err
	}()
	select {
	case err := <-finished:
		t.Fatalf("the recipe did not wait for the writers' lock (ended with %v): the key of the doc differs from the code's", err)
	case <-time.After(time.Second):
	}
	require.Equal(t, 8, walked(e.user), "nothing is deleted while a writer holds the lock")
	require.NoError(t, writer.Commit(ctx))
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the recipe did not end once the lock was released")
	}
	assert.Equal(t, 5, walked(e.user), "the ride, the swim and the ride without a raw file are gone")
	assert.Equal(t, 6, walked(other), "another user keeps their rows")

	rows, err := e.pool.Query(ctx, `SELECT key FROM ohs_sync.etl_jobs WHERE status = 'pending' AND user_id = $1`, e.user)
	require.NoError(t, err)
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Len(t, keys, 1)
	e.process(queue.ETLJob{TenantID: e.tenant, UserID: e.user, Provider: garmin.Slug, Key: keys[0], Tier: queue.TierStandard})

	assert.Zero(t, stats(hour(0), model.QTDistanceWalkRunIntday), "no walking in the hour of the ride")
	assert.Equal(t, bucketStats{1, 5000, 5000, 5000}, stats(hour(0), "distance_cycling"))
	assert.Equal(t, bucketStats{1, 300, 300, 300}, stats(hour(1), model.QTDistanceWalkRunIntday), "the walk of the mixed hour")
	assert.Equal(t, bucketStats{1, 700, 700, 700}, stats(hour(1), "distance_swimming"))
	assert.Equal(t, bucketStats{1, 400, 400, 400}, stats(hour(2), model.QTDistanceWalkRunIntday))
	assert.Equal(t, bucketStats{2, 1700, 800, 900}, stats(hour(3), model.QTDistanceWalkRunIntday))
	assert.Zero(t, stats(hour(5), model.QTDistanceWalkRunIntday), "no replay: no bucket, so the samples are read")

	_, err = e.seal(ctx, vault.SealOptions{})
	require.NoError(t, err)
	assert.Equal(t, bucketStats{1, 350, 350, 350}, stats(hour(5), model.QTDistanceWalkRunIntday), "the walk without a raw file")
	assert.Equal(t, e.expectedBuckets(), e.storedBuckets("Garmin", "Fitbit"), "the statistics are those of the samples")
}
