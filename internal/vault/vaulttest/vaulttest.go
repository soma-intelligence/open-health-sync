// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

// Package vaulttest builds sealed fixtures for the integration suites.
//
// Since migration 0061 the ohs_data tables hold no clear value column: a row
// is its identity columns and its sealed value. A suite that wrote its
// fixtures with a plain INSERT keeps doing so on the schema before 0061
// (DB), then calls Seal, which runs `ohs vault seal` and migrates to the
// latest schema: what an instance upgraded from a release without the vault
// goes through. Rows reads sealed rows back for an assertion.
package vaulttest

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// RootKey is the root key of the local key provider New uses.
var RootKey = bytes.Repeat([]byte{7}, 32)

// New is a vault over pool that opens keys, with the local key provider.
func New(t testing.TB, pool *pgxpool.Pool) *vault.Vault {
	t.Helper()
	p, err := vault.OpenProvider(context.Background(), config.Vault{Provider: "local", RootKey: RootKey})
	require.NoError(t, err)
	return vault.New(pool, p, vault.Options{CanOpen: true})
}

// BeforeDrop is the schema version before migration 0061: the last one with
// the clear value columns.
func BeforeDrop(t testing.TB) uint {
	t.Helper()
	v, err := db.VersionBefore(db.VaultDropClear)
	require.NoError(t, err)
	return v
}

// DB is a test database on the schema before migration 0061, where a fixture
// can still be written clear. Seal takes it to the latest schema.
func DB(t *testing.T) string {
	t.Helper()
	return db.TestDBAt(t, BeforeDrop(t))
}

// Seal seals what is stored clear, users given keys on the way, as `ohs
// vault seal` does, then migrates url to the latest schema, which drops the
// clear columns. raw may be nil when no raw object was stored. The pool's
// prepared statements are reset: they were planned on the old schema.
func Seal(t testing.TB, url string, pool *pgxpool.Pool, v *vault.Vault, raw rawstore.Store) {
	t.Helper()
	SealOnly(t, pool, v, raw)
	require.NoError(t, db.Migrate(url, "up"))
	pool.Reset()
}

// SealOnly is Seal without the migration, for a fixture written after it on
// the schema before 0061.
func SealOnly(t testing.TB, pool *pgxpool.Pool, v *vault.Vault, raw rawstore.Store) {
	t.Helper()
	_, err := vault.Seal(context.Background(), v, pool, raw, vault.SealOptions{Rows: etl.Sealer{}})
	require.NoError(t, err)
}

// Rows reads cols (a comma separated list, sealed columns included) of the
// rows of table for the user that match where (an SQL condition on the row,
// with $3 on for args), opened. A row that does not open fails the test.
func Rows(t testing.TB, pool *pgxpool.Pool, v *vault.Vault, tenant, user uuid.UUID, table, cols, where string, args ...any) []map[string]any {
	t.Helper()
	ctx := context.Background()
	sel := vault.Select(table, cols)
	sql := `SELECT ` + sel.List("r") + ` FROM ohs_data.` + table + ` r WHERE r.tenant_id = $1 AND r.user_id = $2`
	if where != "" {
		sql += ` AND (` + where + `)`
	}
	rows, err := pool.Query(ctx, sql, append([]any{tenant, user}, args...)...)
	require.NoError(t, err)
	defer rows.Close()
	names := strings.Split(cols, ",")
	rd := vault.NewReader(v, tenant, user)
	var out []map[string]any
	for rows.Next() {
		dest := make([]any, len(names))
		vals := make([]any, len(names))
		for i := range dest {
			dest[i] = &vals[i]
		}
		require.NoError(t, sel.Scan(ctx, rd, rows, dest))
		m := make(map[string]any, len(names))
		for i, n := range names {
			m[strings.TrimSpace(n)] = vals[i]
		}
		out = append(out, m)
	}
	require.NoError(t, rows.Err())
	return out
}
