// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package vault

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// noRows is a RowSealer with no table: the test is about the values outside
// ohs_data.
type noRows struct{}

func (noRows) Tables() []string { return nil }

func (noRows) SealClear(context.Context, pgx.Tx, *UserVault, uuid.UUID, uuid.UUID, string, Cursor, int) (SealCount, error) {
	return SealCount{}, nil
}

func (noRows) Reseal(context.Context, pgx.Tx, *UserVault, uuid.UUID, uuid.UUID, string, Cursor, int) (SealCount, error) {
	return SealCount{}, nil
}

func (noRows) RebuildHours(context.Context, pgx.Tx, *UserVault, uuid.UUID, uuid.UUID, Cursor, int) (SealCount, error) {
	return SealCount{}, nil
}

// Share labels and stored Idempotency-Key responses written clear before
// they were sealed: status counts them, seal converts them so they open to
// what they were, and a second run finds nothing.
func TestSealValuesOutsideData(t *testing.T) {
	ctx := context.Background()
	e := newStoreEnv(t)
	v := e.vault(newCountingProvider(t), Options{CanOpen: true})
	u := e.user("u-1")
	require.NoError(t, e.ensure(v, u))

	share := func(label string) uuid.UUID {
		id := uuid.New()
		_, err := e.pool.Exec(ctx, `INSERT INTO ohs_sync.shares (id, tenant_id, user_id, manifest_hash, label, categories,
			data_start, data_end, expires_at, file_bytes, observations)
			VALUES ($1, $2, $3, $4, $5, '{}', now() - interval '1 day', now(), now() + interval '1 day', 1, 1)`,
			id, e.tenant, u, id.String(), label)
		require.NoError(t, err)
		return id
	}
	response := func(key string, status int, body []byte) {
		_, err := e.pool.Exec(ctx, `INSERT INTO ohs_core.idempotency_keys (tenant_id, key, request_hash, status_code, response_body)
			VALUES ($1, $2, 'h', $3, $4)`, e.tenant, key, status, body)
		require.NoError(t, err)
	}
	clearShare := share("for my GP")
	emptyShare := share("")
	response("clear", 201, []byte(`{"note":"knee"}`))
	response("pending", 0, []byte{})
	sealedBody, err := v.SealTenantValue(ctx, e.tenant, PurposeIdempotency, IdempotencyIdentity("sealed", "h"), []byte(`{"id":1}`))
	require.NoError(t, err)
	response("sealed", 201, sealedBody)

	st, err := Status(ctx, e.pool)
	require.NoError(t, err)
	require.Equal(t, int64(1), st.ShareLabels, "the empty label and none other")
	require.Equal(t, int64(1), st.IdempotentResponses, "neither the pending request nor the sealed response")
	require.False(t, st.Sealed())

	dry, err := Seal(ctx, v, e.pool, nil, SealOptions{DryRun: true})
	require.NoError(t, err)
	require.Equal(t, 1, dry.ShareLabels)
	require.Equal(t, 1, dry.IdempotentResponses)

	r, err := Seal(ctx, v, e.pool, nil, SealOptions{Rows: noRows{}, Batch: 1})
	require.NoError(t, err)
	require.Equal(t, 1, r.ShareLabels)
	require.Equal(t, 1, r.IdempotentResponses)
	st, err = Status(ctx, e.pool)
	require.NoError(t, err)
	require.True(t, st.Sealed())

	uv, err := v.ForUser(ctx, e.tenant, u)
	require.NoError(t, err)
	var label string
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT label FROM ohs_sync.shares WHERE id = $1`, clearShare).Scan(&label))
	require.True(t, IsSealedLabel(label))
	got, err := uv.OpenLabel(clearShare, label)
	require.NoError(t, err)
	require.Equal(t, "for my GP", got)
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT label FROM ohs_sync.shares WHERE id = $1`, emptyShare).Scan(&label))
	require.Empty(t, label)

	bodies := map[string][]byte{}
	rows, err := e.pool.Query(ctx, `SELECT key, response_body FROM ohs_core.idempotency_keys WHERE tenant_id = $1`, e.tenant)
	require.NoError(t, err)
	for rows.Next() {
		var k string
		var b []byte
		require.NoError(t, rows.Scan(&k, &b))
		bodies[k] = b
	}
	require.NoError(t, rows.Err())
	require.Empty(t, bodies["pending"])
	require.Equal(t, sealedBody, bodies["sealed"], "a sealed response is left as it is")
	plain, err := v.OpenTenantValue(ctx, e.tenant, PurposeIdempotency, IdempotencyIdentity("clear", "h"), bodies["clear"])
	require.NoError(t, err)
	require.JSONEq(t, `{"note":"knee"}`, string(plain))

	again, err := Seal(ctx, v, e.pool, nil, SealOptions{Rows: noRows{}})
	require.NoError(t, err)
	require.Zero(t, again.ShareLabels)
	require.Zero(t, again.IdempotentResponses)
}
