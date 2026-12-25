// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
)

// sessionReads counts the reads of sleep_sessions.
type sessionReads struct {
	read.Querier
	n int
}

func (c *sessionReads) count(sql string) {
	if strings.Contains(sql, "ohs_data.sleep_sessions") {
		c.n++
	}
}

func (c *sessionReads) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.count(sql)
	return c.Querier.Query(ctx, sql, args...)
}

func (c *sessionReads) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.count(sql)
	return c.Querier.QueryRow(ctx, sql, args...)
}

// The archive lists the phases of every night with the nights of one page: it does not read each session
// again.
func TestArchivePhasesReadNoSessionAgain(t *testing.T) {
	ctx := context.Background()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	st := tenant.New(pool)
	ten, _, err := st.CreateTenant(ctx, "Acme")
	require.NoError(t, err)
	u, err := st.CreateUser(ctx, ten.ID, "nights-1")
	require.NoError(t, err)
	at := time.Date(2026, 9, 2, 22, 0, 0, 0, time.UTC)
	for i, hash := range []string{"n-1", "n-2", "n-3"} {
		start := at.AddDate(0, 0, i)
		var id int64
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ohs_data.sleep_sessions
			(tenant_id, user_id, provider, source_slug, bedtime_start, bedtime_end, total_sleep_seconds, deep_sleep_seconds, content_hash)
			VALUES ($1, $2, 'oura', 'oura', $3, $4, 3600, 3600, $5) RETURNING id`,
			ten.ID, u.ID, start, start.Add(8*time.Hour), hash).Scan(&id))
		_, err := pool.Exec(ctx, `INSERT INTO ohs_data.sleep_phases
			(tenant_id, user_id, session_id, phase, start_date, end_date, duration_s, content_hash)
			VALUES ($1, $2, $3, 'deep', $4, $5, 3600, $6)`, ten.ID, u.ID, id, start, start.Add(time.Hour), "p-"+hash)
		require.NoError(t, err)
	}

	records, reads := map[string]int{}, map[string]int{}
	for _, l := range archiveLists {
		if l.name != "sleep" && l.name != "sleep-phases" {
			continue
		}
		c := &sessionReads{Querier: pool}
		require.NoError(t, l.write(ctx, c, ten.ID, u.ID, func(any) error { records[l.name]++; return nil }))
		reads[l.name] = c.n
	}
	assert.Equal(t, map[string]int{"sleep": 3, "sleep-phases": 3}, records)
	assert.Equal(t, reads["sleep"], reads["sleep-phases"], "the reads of the list of nights, and no other")
}
