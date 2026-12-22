// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api"
	"github.com/soma-intelligence/open-health-sync/internal/hostedmetrics"
)

// The answers are the same with the recorder on, off, and on without its
// tables: status, every header and body.
func TestHostedReadsChangeNoAnswer(t *testing.T) {
	e := newEnv(t)
	u := e.user(e.tenantB, "synthetic")
	samples := "/v1/users/" + u.String() + "/samples"
	answers := func(on bool) []resp {
		q := hostedmetrics.New(e.pool, on)
		defer q.Close()
		d := api.Deps{Pool: e.pool, Store: e.store}
		if q != nil {
			d.HostedReads = q
		}
		e.handler = api.NewRouter(d)
		var out []resp
		for _, c := range []struct{ method, path, key string }{
			{"GET", samples + "?type=body_mass", e.keyB},
			{"HEAD", samples + "?type=body_mass", e.keyB},
			{"GET", samples, e.keyB}, // 400
			{"GET", samples + "?type=body_mass", e.keyA},
			{"GET", samples + "?type=body_mass", ""},
			{"GET", samples + "?type=body_mass", "ohs_sk_synthetic-unknown"},
		} {
			out = append(out, e.do(c.method, c.path, c.key, nil, "X-Request-Id", "synthetic-request", "Accept-Encoding", "gzip"))
		}
		return out
	}
	off := answers(false)
	var codes []int
	for _, r := range off {
		codes = append(codes, r.code)
	}
	require.Equal(t, []int{200, 200, 400, 404, 401, 401}, codes)
	require.Equal(t, off, answers(true))
	var counted int
	require.NoError(t, e.pool.QueryRow(t.Context(), `SELECT sum(value) FROM ohs_core.hosted_counters WHERE metric = 'api_requests'`).Scan(&counted))
	require.Equal(t, 4, counted, "all but the HEAD and the instance admin's")
	e.exec(`DROP TABLE ohs_core.hosted_runs, ohs_core.hosted_counters, ohs_core.hosted_events, ohs_core.hosted_gaps CASCADE`)
	require.Equal(t, off, answers(true))
}

// A key and a user token count from the moment they are issued, the instance
// admin and the console never do, and only a request whose credential belongs
// to nobody is anonymous.
func TestHostedReadCallers(t *testing.T) {
	var q *hostedmetrics.Recorder
	e := newEnv(t, withConsole, func(d *api.Deps) {
		q = hostedmetrics.New(d.Pool, true)
		d.HostedReads = q
	})
	defer q.Close()
	u := e.user(e.tenantB, "synthetic")
	path := "/v1/users/" + u.String() + "/samples?type=body_mass"

	// The instance admin reads through the tenant routes and with its own key.
	require.Equal(t, http.StatusOK, e.do("GET", "/v1/admin/tenants/"+e.tenantB.String()+path[len("/v1"):], e.keyA, nil).code)
	own := e.user(e.tenantA, "synthetic")
	require.Equal(t, http.StatusOK, e.do("GET", "/v1/users/"+own.String()+"/samples?type=body_mass", e.keyA, nil).code)
	// The console: live, from another origin, ended.
	cookie, _ := e.session(e.keyB)
	require.Equal(t, http.StatusOK, e.do("GET", path, "", nil, "Cookie", ck(cookie)).code)
	require.Equal(t, http.StatusForbidden, e.do("GET", path, "", nil, "Cookie", ck(cookie), "Origin", "null").code)
	e.exec(`UPDATE ohs_core.console_sessions SET created_at = now() - interval '30 days'`)
	require.Equal(t, http.StatusUnauthorized, e.do("GET", path, "", nil, "Cookie", ck(cookie)).code)
	// An app's user token: of the instance admin, then of a project.
	token, _, err := e.store.MintUserToken(t.Context(), e.tenantA, own, []string{"read"}, 0)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, e.do("GET", "/v1/users/"+own.String()+"/samples?type=body_mass", token, nil).code)
	token, _, err = e.store.MintUserToken(t.Context(), e.tenantB, u, []string{"read"}, 0)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, e.do("GET", path, token, nil).code)

	require.Equal(t, http.StatusOK, e.do("GET", path, e.keyB, nil).code)
	require.Equal(t, http.StatusUnauthorized, e.do("GET", path, "", nil).code)
	q.Close()

	type counter struct {
		tenant            uuid.UUID
		metric, dimension string
		value             int
	}
	rows, err := e.pool.Query(t.Context(), `SELECT tenant_id, metric, dimension, value FROM ohs_core.hosted_counters`)
	require.NoError(t, err)
	defer rows.Close()
	var got []counter
	for rows.Next() {
		var c counter
		require.NoError(t, rows.Scan(&c.tenant, &c.metric, &c.dimension, &c.value))
		got = append(got, c)
	}
	require.NoError(t, rows.Err())
	require.ElementsMatch(t, []counter{
		{e.tenantB, "api_requests", "2xx", 2},
		{e.tenantB, "api_sample_results", "empty", 2},
		{uuid.Nil, "api_requests", "4xx", 1},
	}, got)
	var events int
	require.NoError(t, e.pool.QueryRow(t.Context(), `SELECT count(*) FROM ohs_core.hosted_events WHERE tenant_id = $1`, e.tenantB).Scan(&events))
	require.Equal(t, 1, events)
}
