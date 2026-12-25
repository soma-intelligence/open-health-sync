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
	e.connect(t, e.keyA, e.userA, "pu-1")
	e.disconnect(t, e.keyA, e.userA)
	for _, change := range []string{"revoked", "paused", "resumed"} {
		e.notifyGrant(t, "pu-1", change)
		assert.Equal(t, collect.StatusDisconnected, e.connStatus(t, e.userA), change)
	}
	e.notifyGrant(t, "pu-unknown", "revoked")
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
