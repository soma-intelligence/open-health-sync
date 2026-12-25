// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
)

// Every active user is asked a new pass for, those who are up to date included.
func TestAdminRestate(t *testing.T) {
	ctx := context.Background()
	url := db.TestDB(t)
	t.Setenv("OHS_DATABASE_URL", url)
	pool, err := db.Open(ctx, url)
	require.NoError(t, err)
	defer pool.Close()
	var tenant uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ohs_core.tenants (name) VALUES ('t') RETURNING id`).Scan(&tenant))
	_, err = pool.Exec(ctx, `INSERT INTO ohs_core.end_users (tenant_id, external_ref, status)
		VALUES ($1, 'new', 'active'), ($1, 'done', 'active'), ($1, 'gone', 'deleting')`, tenant)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO ohs_sync.restates (tenant_id, user_id, rules)
		SELECT tenant_id, id, 1 FROM ohs_core.end_users WHERE external_ref = 'done'`)
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, run([]string{"admin", "restate", "--all"}, &out))
	assert.Contains(t, out.String(), "2 user(s)")
	var asked string
	require.NoError(t, pool.QueryRow(ctx, `SELECT string_agg(u.external_ref || r.rules, ' ' ORDER BY u.external_ref) FROM ohs_sync.restates r
		JOIN ohs_core.end_users u ON u.id = r.user_id WHERE r.requested_at IS NOT NULL`).Scan(&asked))
	assert.Equal(t, "done1 new0", asked)
}
