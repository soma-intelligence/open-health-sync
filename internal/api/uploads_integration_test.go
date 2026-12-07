// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/applehealth"
	"github.com/soma-intelligence/open-health-sync/internal/api"
	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/uploads"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

const uploadChunk = 1024

// exportZip is the invented export of the export package's tests, zipped
// as the Health app names its entries.
func exportZip(t *testing.T) []byte {
	t.Helper()
	const dir = "../../connectors/applehealth/export/testdata/apple_health_export"
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(filepath.Dir(dir), p)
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

type uploadEnv struct {
	*env
	worker *uploads.Worker
	v      *vault.Vault
}

func newUploadEnv(t *testing.T) *uploadEnv {
	t.Helper()
	ue := &uploadEnv{}
	ue.env = newEnv(t, func(d *api.Deps) {
		p, err := vault.OpenProvider(context.Background(), config.Vault{Provider: "local", RootKey: bytes.Repeat([]byte{5}, 32)})
		require.NoError(t, err)
		ue.v = vault.New(d.Pool, p, vault.Options{CanOpen: true})
		d.Vault = ue.v
		d.Uploads = &uploads.Store{Pool: d.Pool, Raw: d.Raw, Vault: ue.v, ChunkSize: uploadChunk, MaxBytes: 1 << 20}
		ue.worker = &uploads.Worker{Store: d.Uploads, Device: applehealth.New(), Allowed: d.TenantProviders.Allowed}
	})
	return ue
}

// newUser creates a user of tenant A with keys and a token of the scopes.
func (e *uploadEnv) newUser(ref string, scopes ...string) (uuid.UUID, string) {
	e.t.Helper()
	ctx := context.Background()
	u := e.user(e.tenantA, ref)
	tx, err := e.pool.Begin(ctx)
	require.NoError(e.t, err)
	require.NoError(e.t, e.v.EnsureUser(ctx, tx, e.tenantA, u))
	require.NoError(e.t, tx.Commit(ctx))
	tok, _, err := e.store.MintUserToken(ctx, e.tenantA, u, scopes, time.Hour)
	require.NoError(e.t, err)
	return u, tok
}

type uploadJSON struct {
	UploadID      uuid.UUID  `json:"upload_id"`
	UserID        uuid.UUID  `json:"user_id"`
	Source        string     `json:"source"`
	Size          int64      `json:"size"`
	SHA256        string     `json:"sha256"`
	ChunkSize     int64      `json:"chunk_size"`
	ReceivedBytes int64      `json:"received_bytes"`
	Status        string     `json:"status"`
	ImportID      *uuid.UUID `json:"import_id"`
	ExpiresAt     time.Time  `json:"expires_at"`
}

type importJSON struct {
	ImportID       uuid.UUID      `json:"import_id"`
	UploadID       uuid.UUID      `json:"upload_id"`
	State          string         `json:"state"`
	Progress       float64        `json:"progress"`
	PartsStored    int            `json:"parts_stored"`
	PartsDuplicate int            `json:"parts_duplicate"`
	Lines          int            `json:"lines"`
	Counts         map[string]int `json:"counts"`
	ErrorCode      *string        `json:"error_code"`
	Error          *string        `json:"error"`
}

func sumHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (e *uploadEnv) create(user uuid.UUID, secret string, data []byte, sum string) resp {
	e.t.Helper()
	return e.do(http.MethodPost, "/v1/users/"+user.String()+"/uploads", secret,
		map[string]any{"source": "apple_health_export", "size": len(data), "sha256": sum})
}

// put sends data[first:first+n] as one chunk; n defaults to the span.
func (e *uploadEnv) put(id uuid.UUID, secret string, data []byte, first int64, n int64) resp {
	e.t.Helper()
	last := first + n - 1
	return e.do(http.MethodPut, "/v1/uploads/"+id.String(), secret, data[first:first+n],
		"Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, len(data)),
		"Content-Type", "application/octet-stream")
}

func span(size, first int64) int64 { return min(uploadChunk, size-first) }

func (e *uploadEnv) sendAll(id uuid.UUID, secret string, data []byte, from int64) {
	e.t.Helper()
	for off := from; off < int64(len(data)); off += uploadChunk {
		r := e.put(id, secret, data, off, span(int64(len(data)), off))
		require.Equal(e.t, http.StatusOK, r.code, string(r.body))
	}
}

func (e *uploadEnv) runImports() {
	e.t.Helper()
	for {
		ran, err := e.worker.RunOnce(context.Background())
		require.NoError(e.t, err)
		if !ran {
			return
		}
	}
}

// A person's browser, with a user token of scope upload: create, send the
// chunks, resume after a chunk cut short, complete, follow the import.
func TestUploadRoutesImportAnExport(t *testing.T) {
	e := newUploadEnv(t)
	user, tok := e.newUser("person", "upload")
	data := exportZip(t)
	size := int64(len(data))

	r := e.create(user, tok, data, sumHex(data))
	require.Equal(t, http.StatusCreated, r.code, string(r.body))
	var up uploadJSON
	r.json(t, &up)
	assert.Equal(t, user, up.UserID)
	assert.EqualValues(t, uploadChunk, up.ChunkSize)
	assert.Equal(t, "open", up.Status)
	assert.Equal(t, "/v1/uploads/"+up.UploadID.String(), r.header.Get("Location"))
	assert.Equal(t, "0", r.header.Get(api.HeaderUploadOffset))
	assert.True(t, up.ExpiresAt.After(time.Now()))

	// One upload at a time.
	r = e.create(user, tok, data, sumHex(data))
	assert.Equal(t, http.StatusConflict, r.code)

	r = e.put(up.UploadID, tok, data, 0, uploadChunk)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	assert.Equal(t, strconv.Itoa(uploadChunk), r.header.Get(api.HeaderUploadOffset))

	// The second chunk is cut short: the body ends before Content-Length.
	req := httptest.NewRequest(http.MethodPut, "/v1/uploads/"+up.UploadID.String(), bytes.NewReader(data[uploadChunk:uploadChunk+100]))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", uploadChunk, 2*uploadChunk-1, size))
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// A chunk ahead of where the upload stands: 409 says where to go on.
	r = e.put(up.UploadID, tok, data, 2*uploadChunk, span(size, 2*uploadChunk))
	assert.Equal(t, http.StatusConflict, r.code)
	assert.Equal(t, strconv.Itoa(uploadChunk), r.header.Get(api.HeaderUploadOffset))

	// Resume: HEAD tells the offset.
	r = e.do(http.MethodHead, "/v1/uploads/"+up.UploadID.String(), tok, nil)
	require.Equal(t, http.StatusOK, r.code)
	offset, err := strconv.ParseInt(r.header.Get(api.HeaderUploadOffset), 10, 64)
	require.NoError(t, err)
	assert.EqualValues(t, uploadChunk, offset)
	assert.Equal(t, strconv.FormatInt(size, 10), r.header.Get(api.HeaderUploadLength))
	assert.Empty(t, r.body)

	// A chunk sent again is accepted; with other bytes it is not.
	r = e.put(up.UploadID, tok, data, 0, uploadChunk)
	assert.Equal(t, http.StatusOK, r.code)
	other := bytes.Repeat([]byte{1}, len(data))
	r = e.put(up.UploadID, tok, other, 0, uploadChunk)
	assert.Equal(t, http.StatusConflict, r.code)
	// A chunk off the grid.
	r = e.put(up.UploadID, tok, data, 10, 100)
	assert.Equal(t, http.StatusBadRequest, r.code)

	// Complete too early.
	r = e.do(http.MethodPost, "/v1/uploads/"+up.UploadID.String()+"/complete", tok, nil)
	assert.Equal(t, http.StatusConflict, r.code)

	e.sendAll(up.UploadID, tok, data, offset)
	r = e.do(http.MethodPost, "/v1/uploads/"+up.UploadID.String()+"/complete", tok, nil)
	require.Equal(t, http.StatusAccepted, r.code, string(r.body))
	var imp importJSON
	r.json(t, &imp)
	assert.Equal(t, "queued", imp.State)
	assert.Equal(t, "/v1/imports/"+imp.ImportID.String(), r.header.Get("Location"))
	// Completing again answers the same import.
	r = e.do(http.MethodPost, "/v1/uploads/"+up.UploadID.String()+"/complete", tok, nil)
	require.Equal(t, http.StatusAccepted, r.code)
	var again importJSON
	r.json(t, &again)
	assert.Equal(t, imp.ImportID, again.ImportID)

	e.runImports()
	r = e.do(http.MethodGet, "/v1/imports/"+imp.ImportID.String(), tok, nil)
	require.Equal(t, http.StatusOK, r.code)
	r.json(t, &imp)
	assert.Equal(t, "done", imp.State)
	assert.InDelta(t, 1, imp.Progress, 0)
	assert.Positive(t, imp.PartsStored)
	assert.NotEmpty(t, imp.Counts)
	assert.Nil(t, imp.ErrorCode)

	// The tenant key reads the same import and the upload.
	r = e.do(http.MethodGet, "/v1/imports/"+imp.ImportID.String(), e.keyA, nil)
	assert.Equal(t, http.StatusOK, r.code)
	r = e.do(http.MethodGet, "/v1/uploads/"+up.UploadID.String(), e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code)
	r.json(t, &up)
	assert.Equal(t, "completed", up.Status)
	require.NotNil(t, up.ImportID)
	assert.Equal(t, imp.ImportID, *up.ImportID)

	// The data is there to read, as from the iOS app.
	var objects int
	require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT count(*) FROM ohs_sync.raw_objects
		WHERE tenant_id = $1 AND user_id = $2 AND provider = 'apple_health'`, e.tenantA, user).Scan(&objects))
	assert.Equal(t, imp.PartsStored, objects)
}

// Another user's token, another tenant's key and a token without the
// upload scope reach nothing.
func TestUploadRoutesRefuseOtherCallers(t *testing.T) {
	e := newUploadEnv(t)
	owner, ownerTok := e.newUser("owner", "upload")
	_, otherTok := e.newUser("other", "upload")
	_, readTok := e.newUser("reader", "read")
	data := exportZip(t)

	// A token creates uploads for its own user only.
	r := e.create(owner, otherTok, data, sumHex(data))
	assert.Equal(t, http.StatusNotFound, r.code)
	r = e.create(owner, readTok, data, sumHex(data))
	assert.Equal(t, http.StatusForbidden, r.code)
	r = e.create(owner, e.keyB, data, sumHex(data))
	assert.Equal(t, http.StatusNotFound, r.code)
	r = e.create(owner, "", data, sumHex(data))
	assert.Equal(t, http.StatusUnauthorized, r.code)

	// The tenant key creates one for the user; the owner's token sends it.
	r = e.create(owner, e.keyA, data, sumHex(data))
	require.Equal(t, http.StatusCreated, r.code, string(r.body))
	var up uploadJSON
	r.json(t, &up)
	path := "/v1/uploads/" + up.UploadID.String()

	for _, secret := range []string{otherTok, e.keyB} {
		assert.Equal(t, http.StatusNotFound, e.put(up.UploadID, secret, data, 0, uploadChunk).code)
		assert.Equal(t, http.StatusNotFound, e.do(http.MethodHead, path, secret, nil).code)
		assert.Equal(t, http.StatusNotFound, e.do(http.MethodPost, path+"/complete", secret, nil).code)
		assert.Equal(t, http.StatusNotFound, e.do(http.MethodDelete, path, secret, nil).code)
	}
	assert.Equal(t, http.StatusForbidden, e.put(up.UploadID, readTok, data, 0, uploadChunk).code)

	e.sendAll(up.UploadID, ownerTok, data, 0)
	r = e.do(http.MethodPost, path+"/complete", ownerTok, nil)
	require.Equal(t, http.StatusAccepted, r.code)
	var imp importJSON
	r.json(t, &imp)
	assert.Equal(t, http.StatusNotFound, e.do(http.MethodGet, "/v1/imports/"+imp.ImportID.String(), otherTok, nil).code)
	assert.Equal(t, http.StatusNotFound, e.do(http.MethodGet, "/v1/imports/"+imp.ImportID.String(), e.keyB, nil).code)
	assert.Equal(t, http.StatusNotFound, e.do(http.MethodGet, "/v1/imports/not-a-uuid", ownerTok, nil).code)
}

func TestUploadBadHashAndCancel(t *testing.T) {
	e := newUploadEnv(t)
	user, tok := e.newUser("person", "upload")
	data := exportZip(t)

	// Declared with another hash: complete answers 422 and the upload is
	// rejected, its chunks gone.
	r := e.create(user, tok, data, sumHex([]byte("something else")))
	require.Equal(t, http.StatusCreated, r.code)
	var up uploadJSON
	r.json(t, &up)
	e.sendAll(up.UploadID, tok, data, 0)
	r = e.do(http.MethodPost, "/v1/uploads/"+up.UploadID.String()+"/complete", tok, nil)
	assert.Equal(t, http.StatusUnprocessableEntity, r.code, string(r.body))
	r = e.do(http.MethodGet, "/v1/uploads/"+up.UploadID.String(), tok, nil)
	r.json(t, &up)
	assert.Equal(t, "rejected", up.Status)
	assert.Equal(t, http.StatusGone, e.put(up.UploadID, tok, data, 0, uploadChunk).code)

	// Cancel an open upload: 204, then it takes no chunk.
	r = e.create(user, tok, data, sumHex(data))
	require.Equal(t, http.StatusCreated, r.code)
	r.json(t, &up)
	require.Equal(t, http.StatusOK, e.put(up.UploadID, tok, data, 0, uploadChunk).code)
	r = e.do(http.MethodDelete, "/v1/uploads/"+up.UploadID.String(), tok, nil)
	assert.Equal(t, http.StatusNoContent, r.code)
	assert.Equal(t, http.StatusNoContent, e.do(http.MethodDelete, "/v1/uploads/"+up.UploadID.String(), tok, nil).code)
	assert.Equal(t, http.StatusGone, e.put(up.UploadID, tok, data, uploadChunk, span(int64(len(data)), uploadChunk)).code)
	r = e.do(http.MethodGet, "/v1/uploads/"+up.UploadID.String(), tok, nil)
	r.json(t, &up)
	assert.Equal(t, "cancelled", up.Status)

	// Cancel a completed upload: its import fails with the code cancelled.
	r = e.create(user, tok, data, sumHex(data))
	require.Equal(t, http.StatusCreated, r.code)
	r.json(t, &up)
	e.sendAll(up.UploadID, tok, data, 0)
	r = e.do(http.MethodPost, "/v1/uploads/"+up.UploadID.String()+"/complete", tok, nil)
	require.Equal(t, http.StatusAccepted, r.code)
	var imp importJSON
	r.json(t, &imp)
	assert.Equal(t, http.StatusNoContent, e.do(http.MethodDelete, "/v1/uploads/"+up.UploadID.String(), tok, nil).code)
	r = e.do(http.MethodGet, "/v1/imports/"+imp.ImportID.String(), tok, nil)
	r.json(t, &imp)
	assert.Equal(t, "failed", imp.State)
	require.NotNil(t, imp.ErrorCode)
	assert.Equal(t, "cancelled", *imp.ErrorCode)
	require.NotNil(t, imp.Error)
	assert.NotEmpty(t, *imp.Error)
}

func TestUploadCreateValidates(t *testing.T) {
	e := newUploadEnv(t)
	user, tok := e.newUser("person", "upload")
	path := "/v1/users/" + user.String() + "/uploads"
	sum := sumHex([]byte("x"))
	for _, body := range []any{
		map[string]any{"source": "fitbit", "size": 10, "sha256": sum},
		map[string]any{"source": "apple_health_export", "size": 0, "sha256": sum},
		map[string]any{"source": "apple_health_export", "size": 10, "sha256": "zz"},
		map[string]any{"source": "apple_health_export", "size": 10, "sha256": sum, "extra": 1},
	} {
		assert.Equal(t, http.StatusBadRequest, e.do(http.MethodPost, path, tok, body).code, "%v", body)
	}
	r := e.do(http.MethodPost, path, tok, map[string]any{"source": "apple_health_export", "size": 2 << 20, "sha256": sum})
	assert.Equal(t, http.StatusRequestEntityTooLarge, r.code)
	r = e.do(http.MethodPost, "/v1/users/"+uuid.NewString()+"/uploads", e.keyA,
		map[string]any{"source": "apple_health_export", "size": 10, "sha256": sum})
	assert.Equal(t, http.StatusNotFound, r.code)

	// Apple Health turned off for the tenant: 403.
	e.exec(`INSERT INTO ohs_core.tenant_providers (tenant_id, provider, enabled) VALUES ($1, 'apple_health', false)`, e.tenantA)
	require.NoError(t, e.switches.Reload(context.Background()))
	r = e.do(http.MethodPost, path, tok, map[string]any{"source": "apple_health_export", "size": 10, "sha256": sum})
	assert.Equal(t, http.StatusForbidden, r.code)
}
