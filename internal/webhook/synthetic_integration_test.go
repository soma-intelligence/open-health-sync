// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package webhook_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/webhook"
)

// An event about a synthetic (demo) user carries "synthetic": true in its
// data; an event about a real user has no such key.
func TestSyntheticUserEventIsLabeled(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, _, err := e.store.Create(ctx, e.tenant, "https://receiver.example/hook", "app", []string{webhook.DataWritten})
	require.NoError(t, err)

	data := func() map[string]any {
		t.Helper()
		var raw []byte
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT payload -> 'data' FROM ohs_core.webhook_deliveries
			WHERE tenant_id = $1 ORDER BY id DESC LIMIT 1`, e.tenant).Scan(&raw))
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		return m
	}

	e.enqueue(webhook.DataWritten)
	real := data()
	assert.NotContains(t, real, "synthetic")
	assert.Equal(t, "u-1", real["external_ref"])

	_, err = e.pool.Exec(ctx, `UPDATE ohs_core.end_users SET synthetic = true WHERE id = $1`, e.user)
	require.NoError(t, err)
	e.enqueue(webhook.DataWritten)
	fake := data()
	assert.Equal(t, true, fake["synthetic"])
	assert.Equal(t, "oura", fake["provider"])
}
