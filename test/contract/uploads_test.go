// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package contract

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
)

const exportFixtureDir = "../../connectors/applehealth/export/testdata/apple_health_export"

// exportFixture zips the invented export of the export package's tests as
// the Health app names its entries.
func exportFixture(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	require.NoError(t, filepath.WalkDir(exportFixtureDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(filepath.Dir(exportFixtureDir), p)
		w, err := zw.Create(filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		return err
	}))
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// TestUploadsMatchOpenAPI runs a resumable upload of an Apple Health export
// and its import on the server, then a few refusals, and checks every call
// against api/openapi.yaml.
func TestUploadsMatchOpenAPI(t *testing.T) {
	base, url := startServer(t)
	rec, err := NewRecorder(context.Background(), "../../api/openapi.yaml", base)
	require.NoError(t, err)
	c := &client{t: t, base: base, http: &http.Client{Transport: rec, Timeout: 30 * time.Second}}

	pool, err := db.Open(context.Background(), url)
	require.NoError(t, err)
	_, key, err := tenant.New(pool).CreateTenant(context.Background(), "contract-uploads")
	pool.Close()
	require.NoError(t, err)
	newUser := func(ref string) (string, string) {
		r := c.json("POST", "/v1/users", key, `{"external_ref":"`+ref+`"}`)
		require.Equal(t, 201, r.status, "%s", r.body)
		var user struct{ ID string }
		r.json(t, &user)
		r = c.json("POST", "/v1/users/"+user.ID+"/tokens", key, `{"scopes":["upload"]}`)
		require.Equal(t, 201, r.status, "%s", r.body)
		var tok struct{ Token string }
		r.json(t, &tok)
		return user.ID, tok.Token
	}
	userID, token := newUser("contract-uploads-user")
	otherID, otherToken := newUser("contract-uploads-other")

	data := exportFixture(t)
	sum := sha256.Sum256(data)
	create := func(secret, user string, size int, sha string) reply {
		return c.json("POST", "/v1/users/"+user+"/uploads", secret,
			fmt.Sprintf(`{"source":"apple_health_export","size":%d,"sha256":"%s"}`, size, sha))
	}
	type upload struct {
		UploadID      string `json:"upload_id"`
		ChunkSize     int    `json:"chunk_size"`
		ReceivedBytes int64  `json:"received_bytes"`
		Status        string `json:"status"`
	}
	put := func(secret, id string, first, last int, body []byte) reply {
		return c.do("PUT", "/v1/uploads/"+id, secret, bytes.NewReader(body), map[string]string{
			"Content-Type":  "application/octet-stream",
			"Content-Range": fmt.Sprintf("bytes %d-%d/%d", first, last, len(data)),
		})
	}

	// Refusals before anything is open.
	assert.Equal(t, 400, create(token, userID, len(data), "nothex").status)
	assert.Equal(t, 401, create("", userID, len(data), hex.EncodeToString(sum[:])).status)
	assert.Equal(t, 404, create(otherToken, userID, len(data), hex.EncodeToString(sum[:])).status,
		"a user token for another user")

	// Open, send, read the offset, complete.
	r := create(token, userID, len(data), hex.EncodeToString(sum[:]))
	require.Equal(t, 201, r.status, "%s", r.body)
	var up upload
	r.json(t, &up)
	require.Equal(t, "open", up.Status)
	require.Greater(t, up.ChunkSize, len(data), "the fixture fits one chunk")
	assert.Equal(t, 409, create(token, userID, len(data), hex.EncodeToString(sum[:])).status,
		"one upload at a time per user")

	assert.Equal(t, 409, c.json("POST", "/v1/uploads/"+up.UploadID+"/complete", token, "").status,
		"no byte yet")
	assert.Equal(t, 400, put(token, up.UploadID, 0, 9, data[:10]).status, "not a whole chunk")
	assert.Equal(t, 404, put(otherToken, up.UploadID, 0, len(data)-1, data).status, "not the caller's")
	r = put(token, up.UploadID, 0, len(data)-1, data)
	require.Equal(t, 200, r.status, "%s", r.body)
	r = put(token, up.UploadID, 0, len(data)-1, data)
	require.Equal(t, 200, r.status, "the same chunk again: %s", r.body)

	r = c.do("HEAD", "/v1/uploads/"+up.UploadID, token, nil, nil)
	require.Equal(t, 200, r.status)
	r = c.json("GET", "/v1/uploads/"+up.UploadID, token, "")
	require.Equal(t, 200, r.status, "%s", r.body)
	r.json(t, &up)
	assert.Equal(t, int64(len(data)), up.ReceivedBytes)

	r = c.json("POST", "/v1/uploads/"+up.UploadID+"/complete", token, "")
	require.Equal(t, 202, r.status, "%s", r.body)
	var imp struct {
		ImportID string         `json:"import_id"`
		State    string         `json:"state"`
		Counts   map[string]int `json:"counts"`
	}
	r.json(t, &imp)
	deadline := time.Now().Add(60 * time.Second)
	for imp.State != "done" {
		require.NotEqual(t, "failed", imp.State, "%s", r.body)
		require.True(t, time.Now().Before(deadline), "import still %s", imp.State)
		time.Sleep(200 * time.Millisecond)
		r = c.json("GET", "/v1/imports/"+imp.ImportID, token, "")
		require.Equal(t, 200, r.status, "%s", r.body)
		r.json(t, &imp)
	}
	assert.NotEmpty(t, imp.Counts)
	assert.Equal(t, 404, c.json("GET", "/v1/imports/"+imp.ImportID, otherToken, "").status)
	assert.Equal(t, 409, c.json("DELETE", "/v1/uploads/"+up.UploadID, token, "").status,
		"the import has finished")

	// A bad hash, then a cancel.
	wrong := sha256.Sum256([]byte("other"))
	r = create(key, otherID, len(data), hex.EncodeToString(wrong[:]))
	require.Equal(t, 201, r.status, "%s", r.body)
	r.json(t, &up)
	require.Equal(t, 200, put(key, up.UploadID, 0, len(data)-1, data).status)
	assert.Equal(t, 422, c.json("POST", "/v1/uploads/"+up.UploadID+"/complete", key, "").status)
	assert.Equal(t, 410, put(key, up.UploadID, 0, len(data)-1, data).status, "rejected")

	r = create(otherToken, otherID, len(data), hex.EncodeToString(sum[:]))
	require.Equal(t, 201, r.status, "%s", r.body)
	r.json(t, &up)
	assert.Equal(t, 204, c.json("DELETE", "/v1/uploads/"+up.UploadID, otherToken, "").status)
	assert.Equal(t, 410, put(otherToken, up.UploadID, 0, len(data)-1, data).status, "cancelled")

	calls := rec.Calls()
	require.NotEmpty(t, calls)
	for _, call := range calls {
		if len(call.Problems) > 0 {
			t.Errorf("%s %s -> %d (%s):\n  %s", call.Method, call.Path, call.Status, call.Operation,
				strings.Join(call.Problems, "\n  "))
		}
	}
}
