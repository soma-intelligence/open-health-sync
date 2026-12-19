// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package tenant_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/audit"
	"github.com/soma-intelligence/open-health-sync/internal/auth"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
)

// deleteEvent is the event a shell deletion records.
var deleteEvent = audit.Event{ActorType: audit.Admin, ActorID: "ohs admin"}

// twoTenants returns the instance's first tenant (its admin) and a second
// one to delete, with its key.
func twoTenants(t *testing.T, s *tenant.Store) (admin, other tenant.Tenant, otherKey string) {
	t.Helper()
	ctx := context.Background()
	admin, _, err := s.CreateTenant(ctx, "Operator")
	require.NoError(t, err)
	require.True(t, admin.Admin)
	other, otherKey, err = s.CreateTenant(ctx, "Team Blue")
	require.NoError(t, err)
	return admin, other, otherKey
}

func countRows(t *testing.T, s *tenant.Store, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, s.Pool().QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

// A tenant with no user goes at once: its row, its keys, and one audit event
// that outlives it.
func TestDeleteEmptyTenant(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	_, other, key := twoTenants(t, s)

	got, err := s.DeleteTenant(ctx, other.ID, tenant.DeleteTenantOptions{Confirm: "Team Blue", Event: deleteEvent})
	require.NoError(t, err)
	assert.Equal(t, tenant.TenantDeleted, got.Status)
	assert.Equal(t, other.ID, got.Tenant.ID)
	assert.Zero(t, got.Users)
	assert.Equal(t, 1, got.KeysRevoked)

	_, err = s.GetTenant(ctx, other.ID)
	require.ErrorIs(t, err, tenant.ErrNotFound)
	_, err = s.LookupKey(ctx, auth.Hash(key))
	require.ErrorIs(t, err, auth.ErrUnauthenticated)
	assert.Zero(t, countRows(t, s, `SELECT count(*) FROM ohs_core.api_keys WHERE tenant_id = $1`, other.ID))

	var detail []byte
	require.NoError(t, s.Pool().QueryRow(ctx, `SELECT detail FROM ohs_core.audit_events
		WHERE tenant_id = $1 AND action = 'tenant.delete' AND actor_type = 'admin'`, other.ID).Scan(&detail))
	var d map[string]any
	require.NoError(t, json.Unmarshal(detail, &d))
	assert.Equal(t, "Team Blue", d["name"])
	assert.Equal(t, "deleted", d["status"])
	assert.EqualValues(t, 0, d["users"])

	// Asking again finds nothing.
	_, err = s.DeleteTenant(ctx, other.ID, tenant.DeleteTenantOptions{Confirm: "Team Blue", Event: deleteEvent})
	require.ErrorIs(t, err, tenant.ErrNotFound)
}

// A dry run counts what would go and changes nothing, and needs no
// confirmation.
func TestDeleteTenantDryRun(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	_, other, key := twoTenants(t, s)
	u, err := s.CreateUser(ctx, other.ID, "u-1")
	require.NoError(t, err)
	_, err = s.Pool().Exec(ctx, `INSERT INTO ohs_sync.connections (tenant_id, user_id, provider) VALUES ($1, $2, 'oura')`,
		other.ID, u.ID)
	require.NoError(t, err)
	_, err = s.Pool().Exec(ctx, `INSERT INTO ohs_sync.raw_objects (tenant_id, user_id, provider, key, content_hash, size_bytes, batch, part)
		VALUES ($1, $2, 'oura', 'raw/x/1', 'h1', 10, 'b', 0), ($1, $2, 'oura', 'raw/x/2', 'h2', 10, 'b', 1)`, other.ID, u.ID)
	require.NoError(t, err)

	got, err := s.DeleteTenant(ctx, other.ID, tenant.DeleteTenantOptions{DryRun: true, Event: deleteEvent})
	require.NoError(t, err)
	assert.Equal(t, tenant.TenantPlanned, got.Status)
	assert.Equal(t, 1, got.Users)
	assert.Equal(t, 1, got.Connections)
	assert.Equal(t, 2, got.RawFiles)
	assert.Equal(t, 1, got.KeysRevoked)

	sum, err := s.GetTenantSummary(ctx, other.ID)
	require.NoError(t, err)
	assert.Nil(t, sum.DeletingAt)
	_, err = s.LookupKey(ctx, auth.Hash(key))
	require.NoError(t, err)
	still, err := s.GetActiveUser(ctx, other.ID, u.ID)
	require.NoError(t, err)
	assert.Equal(t, "active", still.Status)
	assert.Zero(t, countRows(t, s, `SELECT count(*) FROM ohs_core.audit_events WHERE tenant_id = $1 AND action = 'tenant.delete'`, other.ID))
}

// A tenant with users is refused unless its users are to be erased; then it
// is marked deleting, its keys revoked and one deletion job queued per user.
// Asking again queues nothing more.
func TestDeleteTenantWithUsers(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	_, other, key := twoTenants(t, s)
	u1, err := s.CreateUser(ctx, other.ID, "u-1")
	require.NoError(t, err)
	u2, err := s.CreateUser(ctx, other.ID, "u-2")
	require.NoError(t, err)
	tok, _, err := s.MintUserToken(ctx, other.ID, u1.ID, []string{"read"}, 0)
	require.NoError(t, err)

	_, err = s.DeleteTenant(ctx, other.ID, tenant.DeleteTenantOptions{Confirm: "Team Blue", Event: deleteEvent})
	require.ErrorIs(t, err, tenant.ErrTenantHasUsers)
	_, err = s.LookupKey(ctx, auth.Hash(key))
	require.NoError(t, err, "a refused deletion changes nothing")

	opts := tenant.DeleteTenantOptions{Confirm: "Team Blue", EraseUsers: true, Event: deleteEvent}
	got, err := s.DeleteTenant(ctx, other.ID, opts)
	require.NoError(t, err)
	assert.Equal(t, tenant.TenantDeleting, got.Status)
	assert.Equal(t, 2, got.Users)
	assert.Equal(t, 1, got.KeysRevoked)

	sum, err := s.GetTenantSummary(ctx, other.ID)
	require.NoError(t, err)
	require.NotNil(t, sum.DeletingAt)
	assert.Zero(t, sum.ActiveKeys)
	_, err = s.LookupKey(ctx, auth.Hash(key))
	require.ErrorIs(t, err, auth.ErrUnauthenticated)
	_, err = s.LookupKey(ctx, auth.Hash(tok))
	require.ErrorIs(t, err, auth.ErrUnauthenticated)
	for _, u := range []uuid.UUID{u1.ID, u2.ID} {
		_, err = s.GetActiveUser(ctx, other.ID, u)
		require.ErrorIs(t, err, tenant.ErrNotFound)
	}
	jobs := `SELECT count(*) FROM ohs_core.deletion_jobs WHERE tenant_id = $1 AND provider IS NULL AND status = 'pending'`
	assert.Equal(t, 2, countRows(t, s, jobs, other.ID))

	// Nothing new can be made in a tenant being deleted.
	_, err = s.CreateUser(ctx, other.ID, "u-3")
	require.ErrorIs(t, err, tenant.ErrTenantDeleting)
	_, _, err = s.CreateKeyInfo(ctx, other.ID)
	require.ErrorIs(t, err, tenant.ErrTenantDeleting)

	again, err := s.DeleteTenant(ctx, other.ID, opts)
	require.NoError(t, err)
	assert.Equal(t, tenant.TenantDeleting, again.Status)
	assert.Zero(t, again.KeysRevoked)
	assert.Equal(t, 2, countRows(t, s, jobs, other.ID))
	assert.Equal(t, 1, countRows(t, s, `SELECT count(*) FROM ohs_core.audit_events WHERE tenant_id = $1 AND action = 'tenant.delete'`, other.ID))
}

// The guards: the name typed again, the caller's own tenant, the bootstrap
// tenant, the instance's last tenant and its last admin.
func TestDeleteTenantGuards(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	admin, other, _ := twoTenants(t, s)

	cases := []struct {
		name string
		id   uuid.UUID
		opts tenant.DeleteTenantOptions
		want error
	}{
		{"no confirmation", other.ID, tenant.DeleteTenantOptions{}, tenant.ErrConfirmName},
		{"wrong name", other.ID, tenant.DeleteTenantOptions{Confirm: "team blue"}, tenant.ErrConfirmName},
		{"own tenant", other.ID, tenant.DeleteTenantOptions{Confirm: "Team Blue", Caller: other.ID}, tenant.ErrOwnTenant},
		{"bootstrap tenant", other.ID, tenant.DeleteTenantOptions{Confirm: "Team Blue", Protected: "Team Blue"}, tenant.ErrProtectedTenant},
		{"bootstrap tenant, dry run", other.ID, tenant.DeleteTenantOptions{DryRun: true, Protected: "Team Blue"}, tenant.ErrProtectedTenant},
		{"last admin", admin.ID, tenant.DeleteTenantOptions{Confirm: "Operator"}, tenant.ErrLastAdmin},
		{"unknown tenant", uuid.New(), tenant.DeleteTenantOptions{Confirm: "x"}, tenant.ErrNotFound},
	}
	for _, c := range cases {
		c.opts.Event = deleteEvent
		_, err := s.DeleteTenant(ctx, c.id, c.opts)
		assert.ErrorIs(t, err, c.want, c.name)
	}

	// With a second admin, the first one may go; the last tenant may not.
	require.NoError(t, s.SetAdmin(ctx, other.ID, true))
	_, err := s.DeleteTenant(ctx, admin.ID, tenant.DeleteTenantOptions{Confirm: "Operator", Event: deleteEvent})
	require.NoError(t, err)
	_, err = s.DeleteTenant(ctx, other.ID, tenant.DeleteTenantOptions{Confirm: "Team Blue", Event: deleteEvent})
	require.ErrorIs(t, err, tenant.ErrLastTenant)
}

// A tenant being deleted counts neither as another tenant nor as another
// admin: two deletions cannot each leave the other as the last one.
func TestDeleteTenantIgnoresTenantsBeingDeleted(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	admin, other, _ := twoTenants(t, s)
	require.NoError(t, s.SetAdmin(ctx, other.ID, true))
	_, err := s.CreateUser(ctx, other.ID, "u-1")
	require.NoError(t, err)
	_, err = s.DeleteTenant(ctx, other.ID, tenant.DeleteTenantOptions{Confirm: "Team Blue", EraseUsers: true, Event: deleteEvent})
	require.NoError(t, err)

	_, err = s.DeleteTenant(ctx, admin.ID, tenant.DeleteTenantOptions{Confirm: "Operator", Event: deleteEvent})
	require.ErrorIs(t, err, tenant.ErrLastTenant)
}
