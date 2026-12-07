// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package vault

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTenantValueSealOpen(t *testing.T) {
	ctx := context.Background()
	e := newStoreEnv(t)
	p := newCountingProvider(t)
	v := e.vault(p, Options{CanOpen: true})

	// A tenant with no key yet gets one on its first seal.
	require.Equal(t, 0, e.count(`SELECT count(*) FROM ohs_core.vault_keys WHERE tenant_id = $1`, e.tenant))
	sealed, err := v.SealTenantValue(ctx, e.tenant, PurposeIdempotency, []byte("k\x00h"), []byte(`{"note":"x"}`))
	require.NoError(t, err)
	require.True(t, IsSealedValue(sealed))
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ohs_core.vault_keys WHERE tenant_id = $1 AND user_id IS NULL`, e.tenant))
	require.NotContains(t, string(sealed), "note")

	got, err := v.OpenTenantValue(ctx, e.tenant, PurposeIdempotency, []byte("k\x00h"), sealed)
	require.NoError(t, err)
	require.Equal(t, `{"note":"x"}`, string(got))

	var otherTenant uuid.UUID
	require.NoError(t, e.pool.QueryRow(ctx, `INSERT INTO ohs_core.tenants (name) VALUES ('other') RETURNING id`).Scan(&otherTenant))
	for name, open := range map[string]func() ([]byte, error){
		"another identity": func() ([]byte, error) {
			return v.OpenTenantValue(ctx, e.tenant, PurposeIdempotency, []byte("k\x00other"), sealed)
		},
		"another purpose": func() ([]byte, error) {
			return v.OpenTenantValue(ctx, e.tenant, PurposeShareLabel, []byte("k\x00h"), sealed)
		},
		"clear bytes": func() ([]byte, error) {
			return v.OpenTenantValue(ctx, e.tenant, PurposeIdempotency, []byte("k\x00h"), []byte(`{"note":"x"}`))
		},
	} {
		_, err := open()
		require.ErrorIs(t, err, ErrOpen, name)
	}
	// Another tenant: its own key (version 1 too) does not open it.
	_, err = v.SealTenantValue(ctx, otherTenant, PurposeIdempotency, nil, nil)
	require.NoError(t, err)
	_, err = New(e.pool, p, Options{CanOpen: true}).OpenTenantValue(ctx, otherTenant, PurposeIdempotency, []byte("k\x00h"), sealed)
	require.ErrorIs(t, err, ErrOpen, "another tenant")

	// After a tenant key rotation the value sealed under version 1 opens,
	// and new values carry version 2.
	_, err = RotateTenant(ctx, v, e.pool, e.tenant)
	require.NoError(t, err)
	got, err = v.OpenTenantValue(ctx, e.tenant, PurposeIdempotency, []byte("k\x00h"), sealed)
	require.NoError(t, err)
	require.Equal(t, `{"note":"x"}`, string(got))
	again, err := v.SealTenantValue(ctx, e.tenant, PurposeIdempotency, []byte("k\x00h"), []byte("y"))
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0, 0, 2}, again[1:5])

	// A process that cannot open keys refuses both ways.
	ro := New(e.pool, p, Options{})
	_, err = ro.SealTenantValue(ctx, e.tenant, PurposeIdempotency, nil, nil)
	require.ErrorIs(t, err, ErrCannotOpen)
	_, err = ro.OpenTenantValue(ctx, e.tenant, PurposeIdempotency, nil, sealed)
	require.ErrorIs(t, err, ErrCannotOpen)
}
