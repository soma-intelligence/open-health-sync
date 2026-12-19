// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api"
)

type tenantDeletion struct {
	Tenant      adminTenant `json:"tenant"`
	Status      string      `json:"status"`
	Users       int         `json:"users"`
	Connections int         `json:"connections"`
	RawFiles    int         `json:"raw_files"`
	KeysRevoked int         `json:"keys_revoked"`
}

func deletePath(id uuid.UUID, q url.Values) string {
	p := "/v1/admin/tenants/" + id.String()
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	return p
}

// An empty tenant goes at once; one with users needs erase_users, answers
// 202 and stays listed as deleting until the worker is done.
func TestAdminDeleteTenant(t *testing.T) {
	e := newEnv(t)
	blue := e.newTenant("Team Blue")

	// A dry run counts and changes nothing, without a confirmation.
	r := e.do("DELETE", deletePath(blue.ID, url.Values{"dry_run": {"true"}}), e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	var plan tenantDeletion
	r.json(t, &plan)
	assert.Equal(t, "planned", plan.Status)
	assert.Equal(t, blue.ID, plan.Tenant.ID)
	assert.Equal(t, 1, plan.KeysRevoked)
	assert.ElementsMatch(t, []string{"tenant", "status", "users", "connections", "raw_files", "keys_revoked"}, keysOfAny(r.body))
	assert.Equal(t, http.StatusOK, e.do("GET", "/v1/tenant", blue.Key.Key, nil).code, "a dry run changes nothing")

	// The name typed again.
	for _, q := range []url.Values{nil, {"confirm": {"team blue"}}} {
		r = e.do("DELETE", deletePath(blue.ID, q), e.keyA, nil)
		assert.Equal(t, http.StatusBadRequest, r.code, string(r.body))
		assert.Contains(t, string(r.body), "confirm")
	}
	for _, q := range []url.Values{{"confirm": {"Team Blue"}, "dry_run": {"yes"}}, {"confirm": {"Team Blue"}, "erase_users": {"x"}}} {
		assert.Equal(t, http.StatusBadRequest, e.do("DELETE", deletePath(blue.ID, q), e.keyA, nil).code, q.Encode())
	}

	r = e.do("DELETE", deletePath(blue.ID, url.Values{"confirm": {"Team Blue"}}), e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	var done tenantDeletion
	r.json(t, &done)
	assert.Equal(t, "deleted", done.Status)
	assert.Equal(t, http.StatusNotFound, e.do("GET", "/v1/admin/tenants/"+blue.ID.String(), e.keyA, nil).code)
	assert.Equal(t, http.StatusUnauthorized, e.do("GET", "/v1/tenant", blue.Key.Key, nil).code)
	assert.Equal(t, http.StatusNotFound, e.do("DELETE", deletePath(blue.ID, url.Values{"confirm": {"Team Blue"}}), e.keyA, nil).code)

	// The admin's own log has every request, the dry run and the deletion
	// among them; the deleted tenant's log keeps the one deletion.
	var n int
	require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT count(*) FROM ohs_core.audit_events
		WHERE tenant_id = $1 AND action = 'tenant.delete' AND status = 200`, e.tenantA).Scan(&n))
	assert.Equal(t, 2, n)
	require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT count(*) FROM ohs_core.audit_events
		WHERE tenant_id = $1 AND action = 'tenant.delete' AND actor_type = 'admin'`, blue.ID).Scan(&n))
	assert.Equal(t, 1, n)
}

func TestAdminDeleteTenantWithUsers(t *testing.T) {
	e := newEnv(t)
	green := e.newTenant("Team Green")
	u := e.user(green.ID, "g-1")
	q := url.Values{"confirm": {"Team Green"}}

	r := e.do("DELETE", deletePath(green.ID, q), e.keyA, nil)
	require.Equal(t, http.StatusConflict, r.code, string(r.body))
	assert.Contains(t, string(r.body), "erase_users")

	q.Set("erase_users", "true")
	r = e.do("DELETE", deletePath(green.ID, q), e.keyA, nil)
	require.Equal(t, http.StatusAccepted, r.code, string(r.body))
	var got tenantDeletion
	r.json(t, &got)
	assert.Equal(t, "deleting", got.Status)
	assert.Equal(t, 1, got.Users)
	assert.Equal(t, "deleting", got.Tenant.Status)
	assert.Zero(t, got.Tenant.ActiveKeys)

	var listed adminTenant
	r = e.do("GET", "/v1/admin/tenants/"+green.ID.String(), e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code)
	r.json(t, &listed)
	assert.Equal(t, "deleting", listed.Status)

	// Asking again answers the same; nothing new is made in the tenant.
	assert.Equal(t, http.StatusAccepted, e.do("DELETE", deletePath(green.ID, q), e.keyA, nil).code)
	prefix := "/v1/admin/tenants/" + green.ID.String()
	for _, c := range []struct{ method, path string }{
		{"POST", prefix + "/keys"},
		{"POST", prefix + "/users"},
		{"POST", prefix + "/demo-user"},
	} {
		r = e.do(c.method, c.path, e.keyA, map[string]any{})
		assert.Equal(t, http.StatusConflict, r.code, "%s %s: %s", c.method, c.path, r.body)
		assert.Contains(t, string(r.body), "being deleted")
	}
	// Reading what is left still works.
	assert.Equal(t, http.StatusOK, e.do("GET", prefix+"/users", e.keyA, nil).code)
	assert.Equal(t, http.StatusNotFound, e.do("GET", prefix+"/users/"+u.String(), e.keyA, nil).code, "the user is being deleted")
}

// The guards: the admin key's own tenant, the bootstrap tenant and the last
// admin are refused with 409; an unknown tenant is 404.
func TestAdminDeleteTenantGuards(t *testing.T) {
	e := newEnv(t, func(d *api.Deps) { d.BootstrapTenant = "Other" })
	cases := []struct {
		id      uuid.UUID
		confirm string
		code    int
		detail  string
	}{
		{e.tenantA, "Acme", http.StatusConflict, "own tenant"},
		{e.tenantB, "Other", http.StatusConflict, "OHS_BOOTSTRAP_TENANT"},
		{uuid.New(), "x", http.StatusNotFound, "tenant"},
	}
	for _, c := range cases {
		r := e.do("DELETE", deletePath(c.id, url.Values{"confirm": {c.confirm}}), e.keyA, nil)
		assert.Equal(t, c.code, r.code, string(r.body))
		assert.Contains(t, string(r.body), c.detail)
	}
	assert.Equal(t, http.StatusNotFound, e.do("DELETE", "/v1/admin/tenants/not-a-tenant?confirm=x", e.keyA, nil).code)

	// A second admin may not delete the first while it is the only other one.
	green := e.newTenant("Team Green")
	require.NoError(t, e.store.SetAdmin(context.Background(), green.ID, true))
	r := e.do("DELETE", deletePath(e.tenantA, url.Values{"confirm": {"Acme"}}), green.Key.Key, nil)
	require.Equal(t, http.StatusOK, r.code, "another admin remains: %s", r.body)
	r = e.do("DELETE", deletePath(e.tenantB, url.Values{"dry_run": {"true"}}), green.Key.Key, nil)
	assert.Equal(t, http.StatusConflict, r.code, "still the bootstrap tenant: %s", r.body)
}
