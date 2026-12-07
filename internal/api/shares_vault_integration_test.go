// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api"
	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// A share's label is sealed under the user's key: the table holds no clear
// byte of it, and the share list and detail read it back. A label stored
// clear before is read as it is.
func TestShareLabelSealed(t *testing.T) {
	ctx := context.Background()
	var v *vault.Vault
	e := newEnv(t, func(d *api.Deps) {
		p, err := vault.OpenProvider(ctx, config.Vault{Provider: "local", RootKey: bytes.Repeat([]byte{9}, 32)})
		require.NoError(t, err)
		v = vault.New(d.Pool, p, vault.Options{CanOpen: true})
		d.Vault = v
	})
	u := e.user(e.tenantA, "invented-label-1")
	tx, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, v.EnsureUser(ctx, tx, e.tenantA, u))
	require.NoError(t, tx.Commit(ctx))
	e.seedShare(e.tenantA, u)

	const label = "for Dr Invented, canary-label-1"
	c, p := e.createShare(u, map[string]any{"categories": []string{"heart"}, "label": label})
	assert.Equal(t, label, c.Label)
	assert.Equal(t, label, p.Label, "the link payload carries the label in clear, inside the link")
	unlabelled, _ := e.createShare(u, map[string]any{"categories": []string{"heart"}})

	var stored, empty string
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT label FROM ohs_sync.shares WHERE tenant_id = $1 AND user_id = $2 AND id = $3`,
		e.tenantA, u, c.ID).Scan(&stored))
	require.NotContains(t, stored, "canary-label-1")
	require.True(t, strings.HasPrefix(stored, "\x01ohs.vault.v1:"), "%q", stored)
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT label FROM ohs_sync.shares WHERE id = $1`, unlabelled.ID).Scan(&empty))
	assert.Empty(t, empty, "no label: nothing sealed")

	// A share made before labels were sealed keeps its clear label.
	_, err = e.pool.Exec(ctx, `UPDATE ohs_sync.shares SET label = 'old clear label' WHERE id = $1`, unlabelled.ID)
	require.NoError(t, err)

	base := "/v1/users/" + u.String() + "/shares"
	r := e.do("GET", base, e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	var page struct {
		Data []struct {
			ID    uuid.UUID `json:"id"`
			Label string    `json:"label"`
		} `json:"data"`
	}
	r.json(t, &page)
	labels := map[uuid.UUID]string{}
	for _, s := range page.Data {
		labels[s.ID] = s.Label
	}
	assert.Equal(t, map[uuid.UUID]string{c.ID: label, unlabelled.ID: "old clear label"}, labels)

	r = e.do("GET", base+"/"+c.ID.String(), e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	var d shareDetailJSON
	r.json(t, &d)
	assert.Equal(t, label, d.Label)

	// Bound to its share: moved to another one it does not open, and the
	// read fails rather than answering without it.
	_, err = e.pool.Exec(ctx, `UPDATE ohs_sync.shares SET label = $2 WHERE id = $1`, unlabelled.ID, stored)
	require.NoError(t, err)
	r = e.do("GET", base+"/"+unlabelled.ID.String(), e.keyA, nil)
	assert.Equal(t, http.StatusInternalServerError, r.code, string(r.body))
	assert.NotContains(t, string(r.body), "canary-label-1")
}
