// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type appRecordJSON struct {
	ID        uuid.UUID       `json:"id"`
	Revision  int64           `json:"revision"`
	Deleted   bool            `json:"deleted"`
	Payload   json.RawMessage `json:"payload"`
	UpdatedAt *time.Time      `json:"updated_at"`
}

type appOutcomesJSON struct {
	Outcomes []struct {
		ID       uuid.UUID      `json:"id"`
		Outcome  string         `json:"outcome"`
		Revision int64          `json:"revision"`
		Record   *appRecordJSON `json:"record"`
		Reason   string         `json:"reason"`
	} `json:"outcomes"`
}

type appPageJSON struct {
	Data      []appRecordJSON `json:"data"`
	NextAfter int64           `json:"next_after"`
	HasMore   bool            `json:"has_more"`
}

// An app syncs its journal with its user's own tokens: it writes with scope
// upload and reads with scope read, its own user only.
func TestAppRecordsWithAUserToken(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u, mate := e.user(e.tenantA, "writer"), e.user(e.tenantA, "mate")
	readTok, _, err := e.store.MintUserToken(ctx, e.tenantA, u, []string{"read"}, time.Hour)
	require.NoError(t, err)
	writeTok, _, err := e.store.MintUserToken(ctx, e.tenantA, u, []string{"upload"}, time.Hour)
	require.NoError(t, err)
	path := "/v1/users/" + u.String() + "/app-records/journal"

	a, b := uuid.New(), uuid.New()
	body := fmt.Sprintf(`{"changes":[{"id":"%s","payload":{"note":"slept well","score":7.5}},
		{"id":"%s","base_revision":null,"deleted":false,"payload":{"note":"private words\u0000"}}]}`,
		strings.ToUpper(a.String()), b)
	r := e.do("POST", path, writeTok, body)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	var out appOutcomesJSON
	r.json(t, &out)
	require.Len(t, out.Outcomes, 2)
	assert.Equal(t, a, out.Outcomes[0].ID)
	assert.Equal(t, "applied", out.Outcomes[0].Outcome)
	assert.EqualValues(t, 1, out.Outcomes[0].Revision)
	assert.Equal(t, "rejected", out.Outcomes[1].Outcome, "one document that cannot be stored is refused alone")
	assert.NotContains(t, string(r.body), "private words")

	r = e.do("GET", path, readTok, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	var pg appPageJSON
	r.json(t, &pg)
	require.Len(t, pg.Data, 1)
	assert.JSONEq(t, `{"note":"slept well","score":7.5}`, string(pg.Data[0].Payload))
	assert.NotNil(t, pg.Data[0].UpdatedAt)
	assert.EqualValues(t, 1, pg.NextAfter)
	assert.False(t, pg.HasMore)
	r = e.do("GET", path+"?after=1", readTok, nil)
	assert.JSONEq(t, `{"data":[],"next_after":1,"has_more":false}`, string(r.body))

	// A stale edit gets the current record back.
	r = e.do("POST", path, writeTok, fmt.Sprintf(`{"changes":[{"id":"%s","payload":{"note":"other"}}]}`, a))
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	out = appOutcomesJSON{}
	r.json(t, &out)
	assert.Equal(t, "conflict", out.Outcomes[0].Outcome)
	require.NotNil(t, out.Outcomes[0].Record)
	assert.EqualValues(t, 1, out.Outcomes[0].Record.Revision)

	// The scopes, and another user.
	assert.Equal(t, http.StatusForbidden, e.do("GET", path, writeTok, nil).code)
	assert.Equal(t, http.StatusForbidden, e.do("POST", path, readTok, body).code)
	matePath := "/v1/users/" + mate.String() + "/app-records/journal"
	assert.Equal(t, http.StatusNotFound, e.do("GET", matePath, readTok, nil).code)
	assert.Equal(t, http.StatusNotFound, e.do("POST", matePath, writeTok, body).code)
	assert.Equal(t, http.StatusNotFound, e.do("GET", path, e.keyB, nil).code, "another tenant")
	assert.Equal(t, http.StatusOK, e.do("GET", path, e.keyA, nil).code)

	// The records are in the user's archive.
	r = e.do("GET", "/v1/users/"+u.String()+"/archive", e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code)
	lines := ndjsonLines(t, openArchive(t, r.body)["canonical/app-records.ndjson"])
	require.Len(t, lines, 1)
	assert.Equal(t, "journal", lines[0]["collection"])
	assert.Equal(t, map[string]any{"note": "slept well", "score": 7.5}, lines[0]["payload"])
}

func TestAppRecordsRefusals(t *testing.T) {
	e := newEnv(t)
	u := e.user(e.tenantA, "writer")
	base := "/v1/users/" + u.String() + "/app-records/"
	id := uuid.NewString()
	for name, c := range map[string]struct{ path, body string }{
		"a name with a dash": {"mood-logs", `{"changes":[{"id":"` + id + `","payload":{}}]}`},
		"no changes":         {"journal", `{"changes":[]}`},
		"no body":            {"journal", `{}`},
		"no id":              {"journal", `{"changes":[{"payload":{}}]}`},
		"an id not a uuid":   {"journal", `{"changes":[{"id":"1","payload":{}}]}`},
		"an unknown member":  {"journal", `{"changes":[{"id":"` + id + `","payload":{},"when":1}]}`},
		"a negative base":    {"journal", `{"changes":[{"id":"` + id + `","base_revision":-1,"payload":{}}]}`},
	} {
		r := e.do("POST", base+c.path, e.keyA, c.body)
		assert.Equal(t, http.StatusBadRequest, r.code, "%s: %s", name, r.body)
	}
	for _, q := range []string{"journal?after=-1", "journal?after=x", "journal?after=5", "journal?limit=0", "journal?limit=1001", "journal?resync=maybe", "Journal"} {
		r := e.do("GET", base+q, e.keyA, nil)
		assert.Equal(t, http.StatusBadRequest, r.code, "%s: %s", q, r.body)
	}

	// A device that missed a purged deletion is told to start again.
	r := e.do("POST", base+"journal", e.keyA, `{"changes":[{"id":"`+id+`","payload":{}}]}`)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	_, err := e.pool.Exec(context.Background(), `UPDATE ohs_data.app_record_collections SET revision = 9, purged_revision = 8`)
	require.NoError(t, err)
	assert.Equal(t, http.StatusGone, e.do("GET", base+"journal?after=1", e.keyA, nil).code)
	assert.Equal(t, http.StatusOK, e.do("GET", base+"journal?after=1&resync=true", e.keyA, nil).code)
	assert.Equal(t, http.StatusOK, e.do("GET", base+"journal", e.keyA, nil).code)
}
