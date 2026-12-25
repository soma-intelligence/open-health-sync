// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package collect_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/collect"
)

// sharedAccount links user A and a user of tenant B to one provider account.
func sharedAccount(t *testing.T, e *connEnv) uuid.UUID {
	t.Helper()
	b, err := e.store.CreateUser(context.Background(), e.tenantB, "b-1")
	require.NoError(t, err)
	e.connect(t, e.keyA, e.userA, "shared")
	e.connect(t, e.keyB, b.ID, "shared")
	_, err = e.sched.SubscribePending(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, e.fake.subscriptionCalls(), 2)
	return b.ID
}

func (e *connEnv) disconnect(t *testing.T, key string, user uuid.UUID) {
	t.Helper()
	rec := e.do(t, http.MethodDelete, "/v1/users/"+user.String()+"/connections/"+fakeSlug, key, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
}

func TestDisconnectKeepsAGrantSomeoneElseUses(t *testing.T) {
	e := newConnEnv(t)
	userB := sharedAccount(t, e)

	e.disconnect(t, e.keyA, e.userA)
	assert.Empty(t, e.fake.revokedTokens(), "user B still syncs with this account")
	assert.Len(t, e.fake.subscriptionCalls(), 2, "nothing unsubscribed at the provider")
	assert.Equal(t, collect.StatusDisconnected, e.connStatus(t, e.userA))
	assert.Equal(t, "removed", e.subStatus(t))
	assert.Equal(t, 1, e.scalar(t, `SELECT count(*) FROM ohs_sync.connections
		WHERE user_id = $1 AND access_token_enc IS NULL AND refresh_token_enc IS NULL`, e.userA))
	assert.Equal(t, collect.StatusActive, e.connStatus(t, userB))

	// The last one to leave ends the grant.
	e.disconnect(t, e.keyB, userB)
	assert.Len(t, e.fake.revokedTokens(), 1)
	calls := e.fake.subscriptionCalls()
	require.Len(t, calls, 3)
	assert.Equal(t, "unsubscribe", calls[2].action)
}

// Two disconnections of one provider account wait for each other: the second
// sees what the first did, so the grant is revoked once, by the last one.
func TestTwoDisconnectsAtOnceRevokeOnce(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	userB := sharedAccount(t, e)

	// Hold the account lock of grantShared: both disconnections must queue
	// behind it. Without the lock they would not wait.
	hold, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hold.Rollback(ctx) }) // so a failure does not hang the pool
	_, err = hold.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ohs_sync.grant:`+fakeSlug+`::shared', 0))`)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for user, key := range map[uuid.UUID]string{e.userA: e.keyA, userB: e.keyB} {
		wg.Go(func() {
			rec := e.do(t, http.MethodDelete, "/v1/users/"+user.String()+"/connections/"+fakeSlug, key, nil)
			assert.Equal(t, http.StatusNoContent, rec.Code)
		})
	}
	require.Eventually(t, func() bool {
		return e.scalar(t, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`) == 2
	}, 10*time.Second, 50*time.Millisecond, "both disconnections wait for the account lock")
	require.NoError(t, hold.Commit(ctx))
	wg.Wait()
	assert.Len(t, e.fake.revokedTokens(), 1)
}

func TestErasureAndSharedGrants(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	userB := sharedAccount(t, e)

	require.NoError(t, e.deps.RevokeAll(ctx, e.tenantA, e.userA))
	assert.Empty(t, e.fake.revokedTokens(), "user B stays")
	// RevokeAll leaves the row active: only the user's status says who is
	// being erased.
	require.Equal(t, collect.StatusActive, e.connStatus(t, e.userA))

	// Both people being erased: neither keeps the grant alive for the other.
	_, err := e.pool.Exec(ctx, `UPDATE ohs_core.end_users SET status = 'deleting'`)
	require.NoError(t, err)
	require.NoError(t, e.deps.RevokeAll(ctx, e.tenantB, userB))
	assert.Len(t, e.fake.revokedTokens(), 1)
}

func TestFreshGrantOfADeletedUserKeepsTheOther(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	b, err := e.store.CreateUser(ctx, e.tenantB, "b-1")
	require.NoError(t, err)
	e.connect(t, e.keyB, b.ID, "shared")
	state := e.start(t, e.keyA, e.userA, "https://app.example.test/done")
	e.fake.grant("code-late", "shared")
	hook := func() {
		_, err := e.pool.Exec(ctx, `UPDATE ohs_core.end_users SET status = 'deleting' WHERE id = $1`, e.userA)
		assert.NoError(t, err)
	}
	e.fake.afterExchange.Store(&hook)
	rec := e.callback(t, state, "code-late")
	require.Equal(t, http.StatusFound, rec.Code)
	assert.Empty(t, e.fake.revokedTokens())
}

// A tenant's own application holds its own grant, apart from the instance's.
func TestGrantsOfTwoApplicationsAreNotShared(t *testing.T) {
	e, log := newKeyedEnv(t, true)
	e.setTenantKeys(t, e.tenantA, "tenant-a-app", "tenant-a-secret")
	b, err := e.store.CreateUser(context.Background(), e.tenantB, "b-1")
	require.NoError(t, err)
	e.connect(t, e.keyA, e.userA, "shared")
	e.connect(t, e.keyB, b.ID, "shared")
	e.disconnect(t, e.keyA, e.userA)
	assert.True(t, log.has("revoke:tenant-a-app"))
	assert.Equal(t, collect.StatusActive, e.connStatus(t, b.ID))
}

// A subscribe that a disconnection raced is undone at the provider, unless
// another connection on the same provider account holds the registration.
func TestRacedSubscribeUndoKeepsASharedAccount(t *testing.T) {
	e := newConnEnv(t)
	ctx := context.Background()
	b, err := e.store.CreateUser(ctx, e.tenantB, "b-1")
	require.NoError(t, err)
	e.connect(t, e.keyB, b.ID, "shared")
	_, err = e.sched.SubscribePending(ctx, 10)
	require.NoError(t, err)
	e.connect(t, e.keyA, e.userA, "shared")

	hook := func() { e.disconnect(t, e.keyA, e.userA) }
	e.fake.onSubscribe.Store(&hook)
	_, err = e.sched.SubscribePending(ctx, 10)
	require.NoError(t, err)

	calls := e.fake.subscriptionCalls()
	require.Len(t, calls, 2, "B's subscribe and A's, no undo: %v", calls)
	assert.Equal(t, "subscribe", calls[1].action)
	assert.Equal(t, collect.StatusActive, e.connStatus(t, b.ID))
}
