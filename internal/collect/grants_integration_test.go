// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package collect_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/collect"
)

func (e *connEnv) notifyGrant(t *testing.T, providerUser, change string) {
	t.Helper()
	body := []byte(fmt.Sprintf(`{"userid":%q,"grant":%q}`, providerUser, change))
	req := httptest.NewRequest(http.MethodPost, "/inbound/"+fakeSlug, bytes.NewReader(body))
	req.Header.Set("X-Fake-Signature", sign(body))
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestGrantRevokedNoticeAsksForReconnect(t *testing.T) {
	e := newConnEnv(t)
	e.addEndpoint(t)
	userB, err := e.store.CreateUser(context.Background(), e.tenantB, "b-1")
	require.NoError(t, err)
	e.connect(t, e.keyA, e.userA, "shared")
	e.connect(t, e.keyB, userB.ID, "shared")

	e.notifyGrant(t, "shared", "revoked")
	for _, u := range []uuid.UUID{e.userA, userB.ID} {
		assert.Equal(t, collect.StatusNeedsReauth, e.connStatus(t, u))
		assert.Zero(t, e.jobs(t, u, "pending"))
	}
	assert.Equal(t, collect.BrokenNeedsReauth, *e.health(t).Health.Reason)
	require.Len(t, e.events(t, "connection.broken"), 1)

	// Told twice, announced once. A permission notice does not revive it.
	e.notifyGrant(t, "shared", "revoked")
	e.notifyGrant(t, "shared", "resumed")
	assert.Len(t, e.events(t, "connection.broken"), 1)
	assert.Equal(t, collect.StatusNeedsReauth, e.connStatus(t, e.userA))
}

func TestGrantPausedThenResumedCatchesUp(t *testing.T) {
	e := newConnEnv(t)
	e.addEndpoint(t)
	e.connect(t, e.keyA, e.userA, "pu-1")
	e.drain(t)
	t0 := time.Now().Truncate(time.Second)
	e.setNow(t0)
	e.notifyGrant(t, "pu-1", "paused")
	assert.Equal(t, collect.StatusNeedsReauth, e.connStatus(t, e.userA))
	assert.Equal(t, collect.BrokenMissingScope, *e.health(t).Health.Reason)

	e.setNow(t0.Add(2 * time.Hour))
	e.notifyGrant(t, "pu-1", "resumed")
	assert.Equal(t, collect.StatusActive, e.connStatus(t, e.userA))
	assert.Len(t, e.events(t, "connection.restored"), 1)
	assert.Equal(t, 1, e.jobs(t, e.userA, "pending"))
	assert.Equal(t, 1, e.scalar(t, `SELECT count(*) FROM ohs_sync.pull_jobs
		WHERE status = 'pending' AND from_time = $1 AND to_time = $2`, t0, t0.Add(2*time.Hour)))

	// Nothing to resume: nothing happens.
	e.notifyGrant(t, "pu-1", "resumed")
	assert.Equal(t, 1, e.jobs(t, e.userA, "pending"))
}

func TestGrantPausedThenRevoked(t *testing.T) {
	e := newConnEnv(t)
	e.connect(t, e.keyA, e.userA, "pu-1")
	e.notifyGrant(t, "pu-1", "paused")
	e.notifyGrant(t, "pu-1", "revoked")
	assert.Equal(t, collect.BrokenNeedsReauth, *e.health(t).Health.Reason)
}

func TestGrantNoticeLeavesADisconnectedUserAlone(t *testing.T) {
	e := newConnEnv(t)
	e.addEndpoint(t)
	e.connect(t, e.keyA, e.userA, "pu-1")
	e.disconnect(t, e.keyA, e.userA)
	for _, change := range []string{"revoked", "paused", "resumed"} {
		e.notifyGrant(t, "pu-1", change)
		assert.Equal(t, collect.StatusDisconnected, e.connStatus(t, e.userA), change)
	}
	e.notifyGrant(t, "pu-unknown", "revoked")
	assert.Empty(t, e.events(t, "connection.broken"))
	assert.Zero(t, e.scalar(t, `SELECT count(*) FROM ohs_sync.connections WHERE broken_reason IS NOT NULL`))
}

// A notice that waited for the connection's row while the user disconnected
// does not break the connection it finds changed afterwards.
func TestGrantNoticeWaitingForARowRechecksTheConnection(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	e.addEndpoint(t)
	e.connect(t, e.keyA, e.userA, "pu-1")

	tx, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT 1 FROM ohs_sync.connections WHERE user_id = $1 FOR UPDATE`, e.userA)
	require.NoError(t, err)
	done := make(chan int, 1)
	go func() {
		body := []byte(`{"userid":"pu-1","grant":"revoked"}`)
		req := httptest.NewRequest(http.MethodPost, "/inbound/"+fakeSlug, bytes.NewReader(body))
		req.Header.Set("X-Fake-Signature", sign(body))
		rec := httptest.NewRecorder()
		e.mux.ServeHTTP(rec, req)
		done <- rec.Code
	}()
	require.Eventually(t, func() bool {
		return e.scalar(t, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND state = 'active'`) >= 1
	}, 10*time.Second, 50*time.Millisecond, "the notice waits for the row")
	_, err = tx.Exec(ctx, `UPDATE ohs_sync.connections SET status = 'disconnected',
		access_token_enc = NULL, refresh_token_enc = NULL WHERE user_id = $1`, e.userA)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	require.Equal(t, http.StatusOK, <-done)

	assert.Equal(t, collect.StatusDisconnected, e.connStatus(t, e.userA))
	assert.Zero(t, e.scalar(t, `SELECT count(*) FROM ohs_sync.connections WHERE broken_reason IS NOT NULL`))
	assert.Empty(t, e.events(t, "connection.broken"))
}

// A first backfill that the pause parked is asked for again on resume.
func TestGrantResumedQueuesAParkedFirstBackfillAgain(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	t0 := time.Now().Truncate(time.Second)
	e.setNow(t0)
	e.connect(t, e.keyA, e.userA, "pu-1")
	e.notifyGrant(t, "pu-1", "paused")
	require.Equal(t, 5, e.jobs(t, e.userA, "parked"))

	e.setNow(t0.Add(2 * time.Hour))
	e.notifyGrant(t, "pu-1", "resumed")
	_, err := e.sched.Schedule(ctx)
	require.NoError(t, err)
	assert.Equal(t, 5, e.scalar(t, `SELECT count(*) FROM ohs_sync.pull_jobs
		WHERE user_id = $1 AND trigger = 'backfill' AND status = 'pending'`, e.userA), "the backfill windows are pending again")
}

// A finished backfill is not queued again by a later pause and resume: only the
// parked jobs of the current backfill count.
func TestGrantResumedKeepsAFinishedBackfillFinished(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	t0 := time.Now().Truncate(time.Second)
	e.setNow(t0)
	e.connect(t, e.keyA, e.userA, "pu-1")
	e.notifyGrant(t, "pu-1", "paused")
	e.setNow(t0.Add(2 * time.Hour))
	e.notifyGrant(t, "pu-1", "resumed")
	_, err := e.sched.Schedule(ctx)
	require.NoError(t, err)
	e.exec(t, `UPDATE ohs_sync.pull_jobs SET status = 'done' WHERE user_id = $1 AND trigger = 'backfill' AND status = 'pending'`, e.userA)

	e.notifyGrant(t, "pu-1", "paused")
	e.setNow(t0.Add(4 * time.Hour))
	e.notifyGrant(t, "pu-1", "resumed")
	_, err = e.sched.Schedule(ctx)
	require.NoError(t, err)
	assert.Zero(t, e.scalar(t, `SELECT count(*) FROM ohs_sync.pull_jobs
		WHERE user_id = $1 AND trigger = 'backfill' AND status = 'pending'`, e.userA), "a finished backfill stays finished")
}

// The server's clock may run ahead of the database's: a pause right after
// the connection was made still resumes its first backfill.
func TestGrantResumedWithAServerClockAheadOfTheDatabase(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	e.setNow(time.Now().Add(20 * time.Second))
	e.connect(t, e.keyA, e.userA, "pu-1")
	e.notifyGrant(t, "pu-1", "paused")
	require.Equal(t, 5, e.jobs(t, e.userA, "parked"))

	e.notifyGrant(t, "pu-1", "resumed")
	_, err := e.sched.Schedule(ctx)
	require.NoError(t, err)
	assert.Equal(t, 5, e.scalar(t, `SELECT count(*) FROM ohs_sync.pull_jobs
		WHERE user_id = $1 AND trigger = 'backfill' AND status = 'pending'`, e.userA), "the backfill is queued again")
}

// A window that failed for good is not a window the pause parked: pausing and
// resuming does not queue the whole history again.
func TestGrantResumedIgnoresAFailedBackfillWindow(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	e.setNow(time.Now())
	e.connect(t, e.keyA, e.userA, "pu-1")
	e.exec(t, `UPDATE ohs_sync.pull_jobs SET status = 'done', outcome = 'completed', finished_at = now()
		WHERE user_id = $1 AND trigger = 'backfill' AND id <> (SELECT min(id) FROM ohs_sync.pull_jobs WHERE user_id = $1)`, e.userA)
	e.exec(t, `UPDATE ohs_sync.pull_jobs SET status = 'parked', outcome = 'failed', last_error = 'x', finished_at = now()
		WHERE user_id = $1 AND trigger = 'backfill' AND status = 'pending'`, e.userA)
	require.Equal(t, 1, e.jobs(t, e.userA, "parked"))

	e.notifyGrant(t, "pu-1", "paused")
	e.setNow(time.Now())
	e.notifyGrant(t, "pu-1", "resumed")
	_, err := e.sched.Schedule(ctx)
	require.NoError(t, err)
	assert.Zero(t, e.scalar(t, `SELECT count(*) FROM ohs_sync.pull_jobs
		WHERE user_id = $1 AND trigger = 'backfill' AND status = 'pending'`, e.userA), "the failed window alone does not requeue the history")
}

// A second pause during the resumed backfill parks it again, and the next
// resume queues it again.
func TestGrantPausedAgainDuringTheResumedBackfillResumes(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	e.setNow(time.Now())
	e.connect(t, e.keyA, e.userA, "pu-1")
	e.notifyGrant(t, "pu-1", "paused")
	e.setNow(time.Now())
	e.notifyGrant(t, "pu-1", "resumed")
	_, err := e.sched.Schedule(ctx)
	require.NoError(t, err)
	require.Equal(t, 5, e.scalar(t, `SELECT count(*) FROM ohs_sync.pull_jobs
		WHERE user_id = $1 AND trigger = 'backfill' AND status = 'pending'`, e.userA))

	e.notifyGrant(t, "pu-1", "paused")
	e.setNow(time.Now())
	e.notifyGrant(t, "pu-1", "resumed")
	_, err = e.sched.Schedule(ctx)
	require.NoError(t, err)
	assert.Equal(t, 5, e.scalar(t, `SELECT count(*) FROM ohs_sync.pull_jobs
		WHERE user_id = $1 AND trigger = 'backfill' AND status = 'pending'`, e.userA), "the second pause is resumed too")
}

// A subscription dropped while the connection was paused is queued again.
func TestGrantResumedQueuesTheSubscriptionAgain(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	e.connect(t, e.keyA, e.userA, "pu-1")
	_, err := e.sched.SubscribePending(ctx, 10)
	require.NoError(t, err)
	e.notifyGrant(t, "pu-1", "paused")
	e.exec(t, `UPDATE ohs_sync.inbound_subscriptions SET status = 'removed' WHERE user_id = $1`, e.userA)

	e.notifyGrant(t, "pu-1", "resumed")
	assert.Equal(t, "pending", e.subStatus(t))
}

// A paused connection still holds a live grant: another person's disconnection
// must not end it.
func TestPausedConnectionKeepsTheSharedGrant(t *testing.T) {
	e := newConnEnv(t)
	userB := sharedAccount(t, e)
	_, err := e.pool.Exec(context.Background(), `UPDATE ohs_sync.connections
		SET status = 'needs_reauth', broken_reason = 'missing_scope', broken_since = now() WHERE user_id = $1`, userB)
	require.NoError(t, err)
	e.disconnect(t, e.keyA, e.userA)
	assert.Empty(t, e.fake.revokedTokens())
}
