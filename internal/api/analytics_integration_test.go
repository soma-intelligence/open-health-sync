// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api"
	"github.com/soma-intelligence/open-health-sync/internal/hostedmetrics"
)

func TestHostedReadQueueOutage(t *testing.T) {
	e := newEnv(t)
	u := e.user(e.tenantB, "synthetic")
	path := "/v1/users/" + u.String() + "/samples?type=body_mass"
	before := e.do("GET", path, e.keyB, nil)
	require.Equal(t, 200, before.code)
	e.exec("UPDATE ohs_core.api_keys SET hosted_external=true WHERE tenant_id=$1", e.tenantB)
	e.exec("ALTER TABLE ohs_core.hosted_counters RENAME TO unavailable")
	q := hostedmetrics.New(e.pool, true)
	e.handler = api.NewRouter(api.Deps{Pool: e.pool, Store: e.store, HostedReads: q})
	after := e.do("GET", path, e.keyB, nil)
	q.Close()
	require.Equal(t, before.code, after.code)
	require.Equal(t, before.body, after.body)
	var loss bool
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM ohs_core.hosted_gaps WHERE reason='loss')").Scan(&loss))
	require.True(t, loss)
}

func TestHostedReadProvisionedKey(t *testing.T) {
	var q *hostedmetrics.Queue
	e := newEnv(t, withConsole, func(d *api.Deps) {
		q = hostedmetrics.New(d.Pool, true)
		d.HostedReads = q
	})
	defer q.Close()
	u := e.user(e.tenantB, "synthetic")
	path := "/v1/users/" + u.String() + "/samples?type=body_mass"
	e.exec("UPDATE ohs_core.api_keys SET hosted_external=true WHERE tenant_id=$1", e.tenantB)
	cookie, _ := e.session(e.keyB)
	require.Equal(t, 200, e.do("GET", path, "", nil, "Cookie", ck(cookie)).code)
	require.Equal(t, 403, e.do("GET", path, "", nil, "Cookie", ck(cookie), "Origin", "null").code)
	require.Equal(t, 200, e.do("GET", path, e.keyB, nil).code)
	q.Close()
	var events, requests, empty int
	require.NoError(t, e.pool.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM ohs_core.hosted_read_events WHERE tenant_id=$1),
		(SELECT sum(value) FROM ohs_core.hosted_counters WHERE metric='api_requests'),
		(SELECT value FROM ohs_core.hosted_counters WHERE dimension='empty')`, e.tenantB).Scan(&events, &requests, &empty))
	require.Equal(t, 1, events)
	require.Equal(t, 1, requests)
	require.Equal(t, 1, empty)
}
