// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type syntheticUser struct {
	ID        string `json:"id"`
	Synthetic bool   `json:"synthetic"`
}

// POST /v1/users takes "synthetic": true; the user says so on every read,
// and a user created without it is a real one.
func TestCreateSyntheticUser(t *testing.T) {
	e := newEnv(t)
	r := e.do("POST", "/v1/users", e.keyA, `{"external_ref":"fake-1","synthetic":true}`)
	require.Equal(t, http.StatusCreated, r.code, string(r.body))
	var fake syntheticUser
	r.json(t, &fake)
	assert.True(t, fake.Synthetic)

	r = e.do("POST", "/v1/users", e.keyA, `{"external_ref":"real-1"}`)
	require.Equal(t, http.StatusCreated, r.code, string(r.body))
	var real syntheticUser
	r.json(t, &real)
	assert.False(t, real.Synthetic)
	assert.Contains(t, string(r.body), `"synthetic":false`, "always present")

	var got syntheticUser
	e.do("GET", "/v1/users/"+fake.ID, e.keyA, nil).json(t, &got)
	assert.True(t, got.Synthetic)
	var list page[syntheticUser]
	e.do("GET", "/v1/users", e.keyA, nil).json(t, &list)
	byID := map[string]bool{}
	for _, u := range list.Data {
		byID[u.ID] = u.Synthetic
	}
	assert.Equal(t, map[string]bool{fake.ID: true, real.ID: false}, byID)

	r = e.do("POST", "/v1/users", e.keyA, `{"external_ref":"x","synthetic":"yes"}`)
	assert.Equal(t, http.StatusBadRequest, r.code, "a boolean only")
}

// The demo user is synthetic, its samples say so (field and metadata), its
// export is labeled, and the pipeline counts it apart from real usage.
func TestDemoUserIsSynthetic(t *testing.T) {
	e := newEnv(t)
	var demo struct {
		User syntheticUser `json:"user"`
	}
	r := e.do("POST", "/v1/admin/tenants/"+e.tenantA.String()+"/demo-user", e.keyA, `{"days":2}`)
	require.Equal(t, http.StatusCreated, r.code, string(r.body))
	r.json(t, &demo)
	assert.True(t, demo.User.Synthetic)

	var samples page[struct {
		Synthetic bool            `json:"synthetic"`
		Metadata  json.RawMessage `json:"metadata"`
	}]
	r = e.do("GET", "/v1/users/"+demo.User.ID+"/samples?type=heart_rate&limit=5", e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	r.json(t, &samples)
	require.NotEmpty(t, samples.Data)
	for _, s := range samples.Data {
		assert.True(t, s.Synthetic)
		var meta map[string]any
		require.NoError(t, json.Unmarshal(s.Metadata, &meta), string(s.Metadata))
		assert.Equal(t, true, meta["synthetic"], "stamped when written")
	}

	r = e.do("GET", "/v1/users/"+demo.User.ID+"/exports/samples?format=csv&type=heart_rate", e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	assert.Equal(t, "true", r.header.Get("OHS-Synthetic"))
	assert.Contains(t, r.header.Get("Content-Disposition"), `filename="synthetic-samples-`)
	head, _, _ := strings.Cut(string(r.body), "\n")
	assert.Contains(t, head, "synthetic")

	// A real user: no label, and counted.
	real := e.user(e.tenantA, "real-1")
	e.exec(`INSERT INTO ohs_sync.pull_coverage (tenant_id, user_id, provider, metric, date, records_count, last_synced_at)
		VALUES ($1, $2, 'apple_health', 'heart_rate', '2026-02-01', 7, now())`, e.tenantA, real)
	r = e.do("GET", "/v1/users/"+real.String()+"/exports/samples?format=csv&type=heart_rate", e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	assert.Empty(t, r.header.Get("OHS-Synthetic"))
	assert.NotContains(t, r.header.Get("Content-Disposition"), "synthetic-")

	var p struct {
		Users struct {
			Active, Synthetic int64
		}
		Data struct {
			Records, Users   int64
			SyntheticRecords int64 `json:"synthetic_records"`
		}
		Sources []struct {
			Slug    string
			Records int64
		}
	}
	r = e.do("GET", "/v1/pipeline", e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	r.json(t, &p)
	assert.Equal(t, int64(1), p.Users.Active, "the real user only")
	assert.Equal(t, int64(1), p.Users.Synthetic)
	assert.Equal(t, int64(7), p.Data.Records)
	assert.Equal(t, int64(1), p.Data.Users)
	assert.Positive(t, p.Data.SyntheticRecords)
	var sum int64
	for _, s := range p.Sources {
		sum += s.Records
	}
	assert.Equal(t, int64(7), sum, "no source counts generated records")
}
