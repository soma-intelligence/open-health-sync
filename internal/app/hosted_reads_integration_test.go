// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package app

import (
	"bytes"
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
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
		events = `SELECT count(*) FROM ohs_core.hosted_events`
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

// project is a tenant with one user, and the user's upload token.
type project struct {
	id    uuid.UUID
	token string
}

// hosted is an instance whose api role listens on addr.
type hosted struct {
	*testing.T
	pool *pgxpool.Pool
	addr string
}

func (h hosted) project() project {
	h.Helper()
	st := tenant.New(h.pool)
	created, key, err := st.CreateTenant(h.Context(), "synthetic")
	require.NoError(h, err)
	api := apiClient{t: h.T, base: "http://" + h.addr, key: key, c: http.DefaultClient}
	code, body := api.call("POST", "/v1/users", `{}`)
	require.Equal(h, http.StatusCreated, code, string(body))
	var user uuid.UUID
	require.NoError(h, h.pool.QueryRow(h.Context(), `SELECT id FROM ohs_core.end_users WHERE tenant_id = $1`, created.ID).Scan(&user))
	token, _, err := st.MintUserToken(h.Context(), created.ID, user, []string{"upload"}, 0)
	require.NoError(h, err)
	return project{created.ID, token}
}

func (h hosted) upload(p project, batch string) {
	h.Helper()
	var body bytes.Buffer
	zw := gzip.NewWriter(&body)
	_, err := io.WriteString(zw, `{"recordType":"Steps","metadata":{"id":"synthetic-`+batch+`","dataOrigin":"com.example.band"},`+
		`"startTime":"2026-02-04T08:00:00Z","endTime":"2026-02-04T08:01:00Z","count":7}`+"\n")
	require.NoError(h, err)
	require.NoError(h, zw.Close())
	req, err := http.NewRequest("POST", "http://"+h.addr+"/v1/ingest/health-connect", &body)
	require.NoError(h, err)
	for k, v := range map[string]string{"Authorization": "Bearer " + p.token, "Content-Type": "application/gzip",
		"X-OHS-Type": "Steps", "X-OHS-Day": "2026-02-04", "X-OHS-Batch": batch, "X-OHS-Part": "0"} {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(h, err)
	require.NoError(h, res.Body.Close())
	require.Equal(h, http.StatusOK, res.StatusCode)
}

// eventually waits until sql, about one tenant, is true.
func (h hosted) eventually(sql string, id uuid.UUID) {
	h.Helper()
	require.Eventually(h, func() bool {
		var ok bool
		return h.pool.QueryRow(h.Context(), sql, id).Scan(&ok) == nil && ok
	}, 60*time.Second, 100*time.Millisecond, sql)
}

const (
	processed = `SELECT count(*) > 0 AND bool_and(status = 'done') FROM ohs_sync.etl_jobs WHERE tenant_id = $1`
	published = `SELECT count(*) = 1 FROM ohs_core.hosted_events WHERE kind = 'first_live_sync' AND tenant_id = $1`
)

// The api role and the etl role run in two processes, each with the setting of
// its own: the worker notes the first live sync, the api process publishes it.
// A project that a worker without the setting has served before has none.
func TestRunLiveSync(t *testing.T) {
	url := db.TestDB(t)
	pool, err := db.Open(t.Context(), url)
	require.NoError(t, err)
	defer pool.Close()
	apiCfg := testConfig(t, url)
	apiCfg.Roles = map[string]bool{"api": true}
	apiCfg.HostedReadMetrics = true
	start(t, apiCfg, &syncBuffer{})
	etlCfg := apiCfg
	etlCfg.Roles = map[string]bool{"etl": true}
	etlCfg.BootstrapTenant = ""
	h := hosted{t, pool, apiCfg.Listen}

	old, fresh := h.project(), h.project()
	etlCfg.HostedReadMetrics = false
	stop := runUntil(t, etlCfg, &syncBuffer{})
	h.upload(old, "one")
	h.eventually(processed, old.id)
	stop()
	var noted int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM ohs_core.hosted_live_syncs`).Scan(&noted))
	require.Zero(t, noted, "off by default")

	etlCfg.HostedReadMetrics = true
	stop = runUntil(t, etlCfg, &syncBuffer{})
	h.upload(old, "two")
	h.upload(fresh, "one")
	h.eventually(processed, old.id)
	h.eventually(published, fresh.id)
	stop()
	h.eventually(`SELECT synced_at IS NULL FROM ohs_core.hosted_live_syncs WHERE tenant_id = $1`, old.id)
	h.eventually(`SELECT count(*) = 0 FROM ohs_core.hosted_events WHERE tenant_id = $1`, old.id)
}

// An instance that cannot note live syncs, here for want of a table, starts,
// takes uploads and processes them as any other. What it stored meanwhile is
// noted once it can.
func TestRunLiveSyncNeverInTheWay(t *testing.T) {
	url := db.TestDB(t)
	pool, err := db.Open(t.Context(), url)
	require.NoError(t, err)
	defer pool.Close()
	rename := func(from, to string) {
		t.Helper()
		_, err := pool.Exec(t.Context(), `ALTER TABLE ohs_core.`+from+` RENAME TO `+to)
		require.NoError(t, err)
	}
	rename("hosted_live_syncs", "kept")
	cfg := testConfig(t, url)
	cfg.HostedReadMetrics = true
	logs := &syncBuffer{}
	stop := start(t, cfg, logs)
	h := hosted{t, pool, cfg.Listen}
	p := h.project()
	h.upload(p, "one")
	h.eventually(processed, p.id)
	require.Contains(t, logs.String(), "SQLSTATE 42P01")
	rename("kept", "hosted_live_syncs")
	h.eventually(published, p.id)
	require.NoError(t, stop())
}
