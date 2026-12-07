// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package tenant_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// A stored response is sealed under the tenant key: the table holds no
// clear byte of it, and a replay opens it.
func TestIdempotentResponseSealed(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	s = s.WithVault(newVault(t, s, true))
	ten, _, err := s.CreateTenant(ctx, "A")
	require.NoError(t, err)
	body := `{"label":"migraine","note":"canary-idem-1"}`
	calls := 0
	do := func() (int, []byte, error) { calls++; return 201, []byte(body), nil }

	for range 2 {
		st, b, err := s.Idempotent(ctx, ten.ID, "k1", "h1", do)
		require.NoError(t, err)
		require.Equal(t, 201, st)
		require.Equal(t, body, string(b))
	}
	require.Equal(t, 1, calls, "the second call is a replay")

	var stored []byte
	require.NoError(t, s.Pool().QueryRow(ctx, `SELECT response_body FROM ohs_core.idempotency_keys
		WHERE tenant_id = $1 AND key = 'k1'`, ten.ID).Scan(&stored))
	require.True(t, vault.IsSealedValue(stored))
	require.NotContains(t, string(stored), "canary-idem-1")

	// The sealed body is bound to its key and request: moved to another
	// row it does not open, and the replay fails rather than answering.
	_, _, err = s.Idempotent(ctx, ten.ID, "k2", "h2", func() (int, []byte, error) { return 201, []byte(`{}`), nil })
	require.NoError(t, err)
	_, err = s.Pool().Exec(ctx, `UPDATE ohs_core.idempotency_keys SET response_body = $2 WHERE tenant_id = $1 AND key = 'k2'`,
		ten.ID, stored)
	require.NoError(t, err)
	_, _, err = s.Idempotent(ctx, ten.ID, "k2", "h2", do)
	require.ErrorIs(t, err, vault.ErrOpen)
}

// A response stored clear before the vault sealed them is replayed as it
// is, and a store without a vault keeps writing clear ones.
func TestIdempotentClearResponseStillReplayed(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ten, _, err := s.CreateTenant(ctx, "A")
	require.NoError(t, err)
	for _, tc := range []struct{ key, body string }{{"k-json", `{"a":1}`}, {"k-empty", ``}} {
		_, err := s.Pool().Exec(ctx, `INSERT INTO ohs_core.idempotency_keys (tenant_id, key, request_hash, status_code, response_body)
			VALUES ($1, $2, 'h', 200, $3::bytea)`, ten.ID, tc.key, []byte(tc.body))
		require.NoError(t, err)
	}
	sealedStore := s.WithVault(newVault(t, s, true))
	for _, st := range []*tenant.Store{s, sealedStore} {
		for _, tc := range []struct{ key, body string }{{"k-json", `{"a":1}`}, {"k-empty", ``}} {
			code, b, err := st.Idempotent(ctx, ten.ID, tc.key, "h", func() (int, []byte, error) {
				t.Fatal("a stored response must be replayed")
				return 0, nil, nil
			})
			require.NoError(t, err)
			require.Equal(t, 200, code)
			require.Equal(t, tc.body, string(b))
		}
	}

	_, _, err = s.Idempotent(ctx, ten.ID, "k-clear", "h", func() (int, []byte, error) { return 201, []byte(`{"x":1}`), nil })
	require.NoError(t, err)
	var stored []byte
	require.NoError(t, s.Pool().QueryRow(ctx, `SELECT response_body FROM ohs_core.idempotency_keys
		WHERE tenant_id = $1 AND key = 'k-clear'`, ten.ID).Scan(&stored))
	require.Equal(t, `{"x":1}`, string(stored), "no vault: stored as it was")
}
