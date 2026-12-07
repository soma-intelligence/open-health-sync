// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package uploads_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/applehealth"
	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/uploads"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

const fixtureDir = "../../connectors/applehealth/export/testdata/apple_health_export"

// FixtureZip builds the invented export.zip of the export package's tests,
// with the entry names the Health app writes.
func fixtureZip(t testing.TB) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	err := filepath.WalkDir(fixtureDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(filepath.Dir(fixtureDir), p)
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
	})
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type env struct {
	pool         *pgxpool.Pool
	raw          rawstore.Store
	store        *uploads.Store
	worker       *uploads.Worker
	tenants      *tenant.Store
	tenant, user uuid.UUID
}

const chunk = 1024

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	raw, err := rawstore.Open("file://" + t.TempDir())
	require.NoError(t, err)
	p, err := vault.OpenProvider(ctx, config.Vault{Provider: "local", RootKey: bytes.Repeat([]byte{7}, 32)})
	require.NoError(t, err)
	v := vault.New(pool, p, vault.Options{CanOpen: true})
	st := tenant.New(pool).WithVault(v)
	ten, _, err := st.CreateTenant(ctx, "A")
	require.NoError(t, err)
	u, err := st.CreateUser(ctx, ten.ID, "u")
	require.NoError(t, err)
	s := &uploads.Store{Pool: pool, Raw: raw, Vault: v, ChunkSize: chunk, MaxBytes: 1 << 20}
	w := &uploads.Worker{Store: s, Device: applehealth.New(), Heartbeat: 50 * time.Millisecond,
		RetryAfter: func(int) time.Duration { return 0 }}
	return &env{pool: pool, raw: raw, store: s, worker: w, tenants: st, tenant: ten.ID, user: u.ID}
}

// upload sends data in order and completes it.
func (e *env) upload(t *testing.T, data []byte) (uploads.Upload, uploads.Import) {
	t.Helper()
	ctx := context.Background()
	u, err := e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, int64(len(data)), hexSum(data))
	require.NoError(t, err)
	for off := int64(0); off < u.Size; off += int64(u.ChunkSize) {
		n, ok := u.ChunkSpan(off)
		require.True(t, ok)
		u, err = e.store.PutChunk(ctx, u, off, data[off:off+n])
		require.NoError(t, err)
	}
	require.Equal(t, u.Size, u.Received)
	imp, err := e.store.Complete(ctx, u)
	require.NoError(t, err)
	return u, imp
}

func (e *env) runImport(t *testing.T, id uuid.UUID) uploads.Import {
	t.Helper()
	ran, err := e.worker.RunOnce(context.Background())
	require.NoError(t, err)
	require.True(t, ran)
	imp, err := e.store.GetImport(context.Background(), e.tenant, &e.user, id)
	require.NoError(t, err)
	return imp
}

func (e *env) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM ohs_sync.`+table+` WHERE tenant_id = $1 AND user_id = $2`, e.tenant, e.user).Scan(&n))
	return n
}

func (e *env) chunkObjects(t *testing.T) []string {
	t.Helper()
	keys, err := e.raw.List(context.Background(), "uploads/")
	require.NoError(t, err)
	return keys
}

// The whole path: chunks sealed at rest, the import stores the parts as
// raw objects with ETL jobs, the chunks are deleted, and the same export
// imported again stores nothing new.
func TestUploadAndImportAppleHealthExport(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	data := fixtureZip(t)
	require.Greater(t, len(data), 2*chunk, "the fixture must span several chunks")

	u, err := e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, int64(len(data)), hexSum(data))
	require.NoError(t, err)
	n, _ := u.ChunkSpan(0)
	u, err = e.store.PutChunk(ctx, u, 0, data[:n])
	require.NoError(t, err)

	// Every chunk is sealed: the plain zip bytes are nowhere in the store.
	objs := e.chunkObjects(t)
	require.Len(t, objs, 1)
	rc, err := e.raw.Get(ctx, objs[0])
	require.NoError(t, err)
	stored, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	_, sealed, err := vault.ReadObjectHeader(bytes.NewReader(stored))
	require.NoError(t, err)
	assert.True(t, sealed)
	assert.False(t, bytes.Contains(stored, data[:64]))

	for off := int64(chunk); off < u.Size; off += chunk {
		n, _ := u.ChunkSpan(off)
		u, err = e.store.PutChunk(ctx, u, off, data[off:off+n])
		require.NoError(t, err)
	}
	imp, err := e.store.Complete(ctx, u)
	require.NoError(t, err)
	assert.Equal(t, uploads.StateQueued, imp.State)
	again, err := e.store.Complete(ctx, mustGet(t, e, u.ID))
	require.NoError(t, err)
	assert.Equal(t, imp.ID, again.ID, "complete is idempotent")

	done := e.runImport(t, imp.ID)
	require.Equal(t, uploads.StateDone, done.State, "error code %v", done.ErrorCode)
	assert.Nil(t, done.ErrorCode)
	assert.InDelta(t, 1, done.Progress(), 0)
	assert.Positive(t, done.PartsStored)
	assert.Zero(t, done.PartsDuplicate)
	assert.Positive(t, done.Lines)
	assert.NotEmpty(t, done.LinesByType)
	require.NotNil(t, done.Batch)
	assert.Contains(t, *done.Batch, "ahx-")
	sum := 0
	for _, n := range done.LinesByType {
		sum += n
	}
	assert.EqualValues(t, done.Lines, sum)

	stored1 := e.count(t, "raw_objects")
	assert.Equal(t, done.PartsStored, stored1)
	assert.Equal(t, stored1, e.count(t, "etl_jobs"))
	assert.Empty(t, e.chunkObjects(t), "the chunks are deleted once imported")
	assert.Zero(t, e.count(t, "upload_chunks"))

	// The same export again: every part is a duplicate.
	_, imp2 := e.upload(t, data)
	done2 := e.runImport(t, imp2.ID)
	require.Equal(t, uploads.StateDone, done2.State)
	assert.Equal(t, done.PartsStored, done2.PartsDuplicate)
	assert.Equal(t, stored1, e.count(t, "raw_objects"))
}

func mustGet(t *testing.T, e *env, id uuid.UUID) uploads.Upload {
	t.Helper()
	u, err := e.store.Get(context.Background(), e.tenant, &e.user, id)
	require.NoError(t, err)
	return u
}

// A chunk cut short is never stored; the client asks where the upload
// stands and resumes from there. A chunk sent twice is accepted; with
// other bytes it is refused.
func TestResumeAfterAnInterruptedChunk(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	data := fixtureZip(t)
	u, err := e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, int64(len(data)), hexSum(data))
	require.NoError(t, err)
	u, err = e.store.PutChunk(ctx, u, 0, data[:chunk])
	require.NoError(t, err)

	// The second chunk is cut short: the length does not match its span.
	_, err = e.store.PutChunk(ctx, u, chunk, data[chunk:chunk+100])
	require.ErrorIs(t, err, uploads.ErrInvalid)
	// A chunk past where the upload stands.
	n, ok := u.ChunkSpan(2 * chunk)
	require.True(t, ok)
	_, err = e.store.PutChunk(ctx, u, 2*chunk, data[2*chunk:2*chunk+n])
	var off *uploads.OffsetError
	require.ErrorAs(t, err, &off)
	assert.EqualValues(t, chunk, off.Expected)

	// Resume: ask, then go on from there.
	cur := mustGet(t, e, u.ID)
	assert.EqualValues(t, chunk, cur.Received)
	// The first chunk again (a retry whose answer was lost): accepted.
	_, err = e.store.PutChunk(ctx, cur, 0, data[:chunk])
	require.NoError(t, err)
	// With other bytes: refused.
	other := bytes.Repeat([]byte{1}, chunk)
	_, err = e.store.PutChunk(ctx, cur, 0, other)
	require.ErrorIs(t, err, uploads.ErrChunkMismatch)

	for o := cur.Received; o < cur.Size; o += chunk {
		n, _ := cur.ChunkSpan(o)
		cur, err = e.store.PutChunk(ctx, cur, o, data[o:o+n])
		require.NoError(t, err)
	}
	imp, err := e.store.Complete(ctx, cur)
	require.NoError(t, err)
	assert.Equal(t, uploads.StateDone, e.runImport(t, imp.ID).State)
}

func TestCompleteChecksTheHash(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	data := fixtureZip(t)
	u, err := e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, int64(len(data)), hexSum([]byte("other")))
	require.NoError(t, err)
	_, err = e.store.Complete(ctx, u)
	require.ErrorIs(t, err, uploads.ErrIncomplete)
	for o := int64(0); o < u.Size; o += chunk {
		n, _ := u.ChunkSpan(o)
		u, err = e.store.PutChunk(ctx, u, o, data[o:o+n])
		require.NoError(t, err)
	}
	require.NotEmpty(t, e.chunkObjects(t))
	_, err = e.store.Complete(ctx, u)
	require.ErrorIs(t, err, uploads.ErrHashMismatch)
	cur := mustGet(t, e, u.ID)
	assert.Equal(t, uploads.StatusRejected, cur.Status)
	assert.Empty(t, e.chunkObjects(t))
	assert.Zero(t, e.count(t, "upload_chunks"))
	_, err = e.store.PutChunk(ctx, cur, 0, data[:chunk])
	require.ErrorIs(t, err, uploads.ErrClosed)
	assert.Zero(t, e.count(t, "imports"))
}

// One upload or import at a time per user; cancel frees the user.
func TestOneAtATimeAndCancel(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	data := fixtureZip(t)
	u, err := e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, int64(len(data)), hexSum(data))
	require.NoError(t, err)
	_, err = e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, 10, hexSum(data))
	require.ErrorIs(t, err, uploads.ErrBusy)

	u, err = e.store.PutChunk(ctx, u, 0, data[:chunk])
	require.NoError(t, err)
	require.NoError(t, e.store.Cancel(ctx, u))
	cur := mustGet(t, e, u.ID)
	assert.Equal(t, uploads.StatusCancelled, cur.Status)
	assert.Empty(t, e.chunkObjects(t))
	require.NoError(t, e.store.Cancel(ctx, cur), "cancelling twice is a no-op")
	_, err = e.store.PutChunk(ctx, cur, chunk, data[chunk:2*chunk])
	require.ErrorIs(t, err, uploads.ErrClosed)

	// A completed upload: cancel fails its queued import.
	u2, imp := e.upload(t, data)
	_, err = e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, 10, hexSum(data))
	require.ErrorIs(t, err, uploads.ErrBusy, "an import in progress counts")
	require.NoError(t, e.store.Cancel(ctx, mustGet(t, e, u2.ID)))
	got, err := e.store.GetImport(ctx, e.tenant, &e.user, imp.ID)
	require.NoError(t, err)
	assert.Equal(t, uploads.StateFailed, got.State)
	require.NotNil(t, got.ErrorCode)
	assert.Equal(t, uploads.ErrorCancelled, *got.ErrorCode)
	ran, err := e.worker.RunOnce(ctx)
	require.NoError(t, err)
	assert.False(t, ran, "a cancelled import is not run")
	require.ErrorIs(t, e.store.Cancel(ctx, mustGet(t, e, u2.ID)), uploads.ErrImportFinished)

	_, err = e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, 10, hexSum(data))
	require.NoError(t, err)
}

func TestCreateValidates(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sum := hexSum([]byte("x"))
	_, err := e.store.Create(ctx, e.tenant, e.user, "fitbit_export", 10, sum)
	require.ErrorIs(t, err, uploads.ErrInvalid)
	_, err = e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, 0, sum)
	require.ErrorIs(t, err, uploads.ErrInvalid)
	_, err = e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, 10, "abc")
	require.ErrorIs(t, err, uploads.ErrInvalid)
	_, err = e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, 2<<20, sum)
	require.ErrorIs(t, err, uploads.ErrTooLarge)
	_, err = e.store.Create(ctx, e.tenant, uuid.New(), uploads.SourceAppleHealthExport, 10, sum)
	require.ErrorIs(t, err, uploads.ErrUserGone)
	// Another user's upload is not found through this user.
	u, err := e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, 10, sum)
	require.NoError(t, err)
	other := uuid.New()
	_, err = e.store.Get(ctx, e.tenant, &other, u.ID)
	require.ErrorIs(t, err, uploads.ErrNotFound)
	_, err = e.store.Get(ctx, uuid.New(), nil, u.ID)
	require.ErrorIs(t, err, uploads.ErrNotFound)
}

func TestImportOfAFileThatIsNotAnExport(t *testing.T) {
	e := newEnv(t)
	_, imp := e.upload(t, bytes.Repeat([]byte("not a zip "), 300))
	done := e.runImport(t, imp.ID)
	assert.Equal(t, uploads.StateFailed, done.State)
	require.NotNil(t, done.ErrorCode)
	assert.Equal(t, uploads.ErrorNotAZip, *done.ErrorCode)
	assert.Empty(t, e.chunkObjects(t))

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("notes.txt")
	require.NoError(t, err)
	_, err = w.Write(bytes.Repeat([]byte("hello "), 400))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	_, imp = e.upload(t, buf.Bytes())
	done = e.runImport(t, imp.ID)
	require.NotNil(t, done.ErrorCode)
	assert.Equal(t, uploads.ErrorNoExportXML, *done.ErrorCode)
}

// A chunk object gone from the store fails the attempt, which is retried
// and then fails for good with internal_error.
func TestImportRetriesThenFails(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, imp := e.upload(t, fixtureZip(t))
	objs := e.chunkObjects(t)
	require.NotEmpty(t, objs)
	// Remove the last chunk (the zip directory) behind the store's back.
	last := objs[len(objs)-1]
	require.NoError(t, e.raw.DeletePrefix(ctx, last))

	for range uploads.DefaultMaxAttempts - 1 {
		got := e.runImport(t, imp.ID)
		assert.Equal(t, uploads.StateQueued, got.State)
	}
	got := e.runImport(t, imp.ID)
	assert.Equal(t, uploads.StateFailed, got.State)
	require.NotNil(t, got.ErrorCode)
	assert.Equal(t, uploads.ErrorInternal, *got.ErrorCode)
}

func TestSweepExpiresStaleUploads(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	data := fixtureZip(t)
	u, err := e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, int64(len(data)), hexSum(data))
	require.NoError(t, err)
	u, err = e.store.PutChunk(ctx, u, 0, data[:chunk])
	require.NoError(t, err)
	_, err = e.pool.Exec(ctx, `UPDATE ohs_sync.uploads SET expires_at = now() - interval '1 minute'
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3`, e.tenant, e.user, u.ID)
	require.NoError(t, err)

	cur := mustGet(t, e, u.ID)
	assert.Equal(t, uploads.StatusExpired, cur.Status, "an upload past its expiry reads as expired at once")
	_, err = e.store.PutChunk(ctx, cur, chunk, data[chunk:2*chunk])
	require.ErrorIs(t, err, uploads.ErrClosed)

	require.NoError(t, e.worker.Sweep(ctx))
	var status string
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT status FROM ohs_sync.uploads WHERE tenant_id = $1 AND user_id = $2 AND id = $3`,
		e.tenant, e.user, u.ID).Scan(&status))
	assert.Equal(t, uploads.StatusExpired, status)
	assert.Empty(t, e.chunkObjects(t))
	assert.Zero(t, e.count(t, "upload_chunks"))

	// The user may start again.
	_, err = e.store.Create(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, int64(len(data)), hexSum(data))
	require.NoError(t, err)

	// Past the retention, closed uploads and finished imports go.
	e.worker.Retention = time.Millisecond
	_, err = e.pool.Exec(ctx, `UPDATE ohs_sync.uploads SET updated_at = now() - interval '1 hour' WHERE status <> 'open'`)
	require.NoError(t, err)
	require.NoError(t, e.worker.Sweep(ctx))
	_, err = e.store.Get(ctx, e.tenant, &e.user, u.ID)
	require.True(t, errors.Is(err, uploads.ErrNotFound))
}

// Erasing the user takes their uploads with them (tables and chunk objects).
func TestUserPrefixIsUnderUploads(t *testing.T) {
	ten, user := uuid.New(), uuid.New()
	assert.Equal(t, "uploads/"+ten.String()+"/"+user.String()+"/", uploads.UserPrefix(ten, user))
}
