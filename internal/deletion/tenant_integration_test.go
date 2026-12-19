// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package deletion_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/audit"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
)

// A tenant deleted with its users: the worker erases each user as for
// DELETE /v1/users/{id}, then removes the tenant, its raw files and its
// webhooks, and records it. Another tenant is untouched.
func TestWorkerFinishesATenantDeletion(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	other, _, err := e.store.CreateTenant(ctx, "Team Blue")
	require.NoError(t, err)
	require.NoError(t, e.store.SetAdmin(ctx, other.ID, true), "Acme, the first tenant, is the admin until another is")

	a, b := e.newUser(t, "a"), e.newUser(t, "b")
	e.ingest(t, a)
	e.ingest(t, b)
	require.NotEmpty(t, e.rawFiles(t, a.id))
	_, err = e.pool.Exec(ctx, `INSERT INTO ohs_core.webhook_endpoints (tenant_id, url, secret_sealed)
		VALUES ($1, 'https://example.invalid/hook', '\x01')`, e.tenant.ID)
	require.NoError(t, err)
	keep, err := e.store.CreateUser(ctx, other.ID, "keep")
	require.NoError(t, err)

	got, err := e.store.DeleteTenant(ctx, e.tenant.ID, tenant.DeleteTenantOptions{Confirm: "Acme", EraseUsers: true,
		Event: audit.Event{ActorType: audit.Admin, ActorID: "ohs admin"}})
	require.NoError(t, err)
	require.Equal(t, tenant.TenantDeleting, got.Status)
	require.Equal(t, 2, got.Users)
	require.Positive(t, got.RawFiles)

	rev := &fakeRevoker{}
	n, err := e.worker(rev).Pass(ctx)
	require.NoError(t, err)
	assert.Equal(t, 3, n, "two users, then the tenant")
	assert.ElementsMatch(t, []uuid.UUID{a.id, b.id}, rev.calls)

	_, err = e.store.GetTenant(ctx, e.tenant.ID)
	require.ErrorIs(t, err, tenant.ErrNotFound)
	assert.Empty(t, e.rowsFor(t, a.id))
	assert.Empty(t, e.rowsFor(t, b.id))
	files, err := e.raw.List(ctx, "raw/"+e.tenant.ID.String()+"/")
	require.NoError(t, err)
	assert.Empty(t, files)
	var n2 int
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM ohs_core.webhook_endpoints WHERE tenant_id = $1`,
		e.tenant.ID).Scan(&n2))
	assert.Zero(t, n2, "the tenant's webhooks go with it")
	var actions []string
	rows, err := e.pool.Query(ctx, `SELECT action FROM ohs_core.audit_events
		WHERE tenant_id = $1 AND action IN ('tenant.delete', 'tenant.erased', 'user.erased') ORDER BY id`, e.tenant.ID)
	require.NoError(t, err)
	for rows.Next() {
		var a string
		require.NoError(t, rows.Scan(&a))
		actions = append(actions, a)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"tenant.delete", "user.erased", "user.erased", "tenant.erased"}, actions,
		"the log of the tenant outlives it")

	_, err = e.store.GetActiveUser(ctx, other.ID, keep.ID)
	require.NoError(t, err, "another tenant keeps its users")

	n, err = e.worker(rev).Pass(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
}

// A tenant in use that happens to have no user is never removed by the
// worker.
func TestWorkerLeavesTenantsInUse(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	n, err := e.worker(nil).Pass(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	_, err = e.store.GetTenant(ctx, e.tenant.ID)
	require.NoError(t, err)
}
