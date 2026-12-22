// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package app

import (
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/auth"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
)

// OHS_HOSTED_READ_METRICS turns the counts on, nothing else does. A stop
// writes the audit events first and closes the run after them: an outage of
// one table does not hold up the audit log.
func TestRunHostedReadMetrics(t *testing.T) {
	url := db.TestDB(t)
	pool, err := db.Open(t.Context(), url)
	require.NoError(t, err)
	defer pool.Close()
	cfg := testConfig(t, url)
	cfg.Roles = map[string]bool{"api": true}
	get := func(key string) {
		t.Helper()
		st := tenant.New(pool)
		k, err := st.LookupKey(t.Context(), auth.Hash(key))
		require.NoError(t, err)
		u, err := st.CreateUser(t.Context(), k.TenantID, "")
		require.NoError(t, err)
		req, err := http.NewRequest("GET", "http://"+cfg.Listen+"/v1/users/"+u.ID.String()+"/samples?type=body_mass", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, http.StatusOK, res.StatusCode)
	}
	count := func(sql string) (n int) {
		t.Helper()
		require.NoError(t, pool.QueryRow(t.Context(), sql).Scan(&n))
		return n
	}
	const (
		runs   = `SELECT count(*) FROM ohs_core.hosted_runs`
		open   = `SELECT count(*) FROM ohs_core.hosted_runs WHERE closed_at IS NULL`
		events = `SELECT count(*) FROM ohs_core.hosted_read_events`
	)

	stop := start(t, cfg, &syncBuffer{})
	_, key, err := tenant.New(pool).CreateTenant(t.Context(), "synthetic") // the bootstrap tenant is the instance admin
	require.NoError(t, err)
	get(key)
	require.NoError(t, stop())
	require.Zero(t, count(runs), "off by default")

	cfg.HostedReadMetrics = true
	cfg.Listen = freeAddr(t)
	stop = start(t, cfg, &syncBuffer{})
	require.Equal(t, 1, count(open))
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), `LOCK TABLE ohs_core.audit_events IN SHARE MODE`)
	require.NoError(t, err)
	get(key)
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()
	require.Eventually(t, func() bool {
		c, err := net.Dial("tcp", cfg.Listen)
		if err == nil {
			_ = c.Close()
		}
		return err != nil
	}, 10*time.Second, 10*time.Millisecond, "the server stops")
	require.Never(t, func() bool { return count(open) == 0 }, 500*time.Millisecond, 50*time.Millisecond,
		"the audit events are written before the run is closed")
	require.NoError(t, tx.Commit(t.Context()))
	require.NoError(t, <-stopped)
	require.Zero(t, count(open))
	require.Equal(t, 1, count(events))
	require.Zero(t, count(`SELECT count(*) FROM ohs_core.hosted_gaps`))
}
