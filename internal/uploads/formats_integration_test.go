// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package uploads_test

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/activityfiles"
	"github.com/soma-intelligence/open-health-sync/connectors/fileimport"
	"github.com/soma-intelligence/open-health-sync/connectors/healthconnect"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/intake"
	"github.com/soma-intelligence/open-health-sync/internal/uploads"
)

// fileEnv is newEnv with the connectors of the other formats.
func fileEnv(t *testing.T) *env {
	e := newEnv(t)
	e.worker.Connectors = map[string]connector.DeviceConnector{
		fileimport.Slug: fileimport.New(), activityfiles.Slug: activityfiles.New(), healthconnect.Slug: healthconnect.New(),
	}
	return e
}

// uploadFile sends data as an upload of format ("" to have it recognized)
// and runs its import.
func (e *env) uploadFile(t *testing.T, format string, data []byte) (uploads.Upload, uploads.Import) {
	t.Helper()
	ctx := context.Background()
	u, err := e.store.CreateFormat(ctx, e.tenant, e.user, "", format, int64(len(data)), hexSum(data))
	require.NoError(t, err)
	for off := int64(0); off < u.Size; off += int64(u.ChunkSize) {
		n, _ := u.ChunkSpan(off)
		u, err = e.store.PutChunk(ctx, u, off, data[off:off+n])
		require.NoError(t, err)
	}
	imp, err := e.store.Complete(ctx, u)
	require.NoError(t, err)
	return u, e.runImport(t, imp.ID)
}

func (e *env) providers(t *testing.T) map[string]int {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT provider, count(*) FROM ohs_sync.raw_objects
		WHERE tenant_id = $1 AND user_id = $2 GROUP BY provider`, e.tenant, e.user)
	require.NoError(t, err)
	out := map[string]int{}
	for rows.Next() {
		var p string
		var n int
		require.NoError(t, rows.Scan(&p, &n))
		out[p] = n
	}
	require.NoError(t, rows.Err())
	return out
}

const csvFile = "timestamp,type,value,unit\n" +
	"2026-03-02T08:00:00Z,heart_rate,61,bpm\n" +
	"2026-03-02T08:05:00Z,heart_rate,64,bpm\n" +
	"2026-03-03T08:00:00Z,steps,1200,count\n" +
	"2026-03-03T08:00:00Z,mystery,1,\n"

// A CSV file, recognized from its header: readings stored as file_import
// parts, one per type and day, sealed like every part; the same file again
// stores nothing new.
func TestImportCSVRecognized(t *testing.T) {
	e := fileEnv(t)
	u, done := e.uploadFile(t, "", []byte(csvFile))
	assert.Equal(t, uploads.SourceFile, u.Source)
	assert.Empty(t, u.Format)
	require.Equal(t, uploads.StateDone, done.State, "error code %v", done.ErrorCode)
	assert.Equal(t, intake.FormatCSV, done.Format)
	assert.Equal(t, 2, done.PartsStored)
	assert.EqualValues(t, 3, done.Lines)
	assert.Equal(t, map[string]int{"heart_rate": 2, "step_count": 1}, done.LinesByType)
	assert.Equal(t, map[string]int{"mystery": 1}, done.SkippedByType)
	assert.Equal(t, map[string]int{fileimport.Slug: 2}, e.providers(t))
	assert.Equal(t, 2, e.count(t, "etl_jobs"))
	assert.InDelta(t, 1, done.Progress(), 0)
	require.NotNil(t, done.Batch)
	assert.Contains(t, *done.Batch, "file-csv-")

	_, again := e.uploadFile(t, intake.FormatCSV, []byte(csvFile))
	require.Equal(t, uploads.StateDone, again.State)
	assert.Equal(t, 2, again.PartsDuplicate)
	assert.Equal(t, 2, e.count(t, "raw_objects"))
}

// A Garmin export: the activity of a nested archive goes to activity_files,
// the readings of a monitoring file to file_import.
func TestImportGarminExport(t *testing.T) {
	e := fileEnv(t)
	e.store.MaxBytes = 4 << 20
	ride, err := os.ReadFile("../../connectors/activityfiles/testdata/garmin_ride.fit")
	require.NoError(t, err)
	inner := zipBytes(t, map[string][]byte{"ride.fit": ride})
	z := zipBytes(t, map[string][]byte{
		"DI_CONNECT/DI-Connect-Uploaded-Files/UploadedFiles_0-_Part1.zip": inner,
		"DI_CONNECT/DI-Connect-Fitness/x_summarizedActivities.json":       []byte("[]"),
	})
	_, done := e.uploadFile(t, "", z)
	require.Equal(t, uploads.StateDone, done.State, "error code %v", done.ErrorCode)
	assert.Equal(t, intake.FormatGarmin, done.Format)
	assert.Equal(t, map[string]int{activityfiles.Slug: 1}, e.providers(t))
	assert.Equal(t, 1, done.SkippedByType["garmin_json"])
}

// A bare export.xml is an Apple Health export too.
func TestImportBareExportXML(t *testing.T) {
	e := fileEnv(t)
	e.store.MaxBytes = 4 << 20
	xml, err := os.ReadFile(fixtureDir + "/export.xml")
	require.NoError(t, err)
	u, done := e.uploadFile(t, intake.FormatAppleHealth, xml)
	assert.Equal(t, uploads.SourceAppleHealthExport, u.Source)
	require.Equal(t, uploads.StateDone, done.State, "error code %v", done.ErrorCode)
	assert.Equal(t, intake.FormatAppleHealth, done.Format)
	assert.Positive(t, done.PartsStored)
}

// A file of no known format, a file that does not match the format named,
// an archive with an unsafe path: the import fails with a code and a one
// line message, and nothing is stored.
func TestImportFailsWithACode(t *testing.T) {
	cases := []struct {
		name, format string
		data         []byte
		code         string
	}{
		{"unknown", "", []byte("%PDF-1.7 not a health file"), intake.CodeUnknownFormat},
		{"mismatch", intake.FormatSamsungHealth, []byte(csvFile), intake.CodeFormatMismatch},
		{"traversal", "", zipBytes(t, map[string][]byte{"../../x.fit": []byte("x")}), intake.CodeUnsafePath},
		{"empty csv", intake.FormatCSV, []byte("timestamp,type,value\n"), intake.CodeNoRecords},
		{"hc database", "", zipBytes(t, map[string][]byte{"health_connect_export.db": []byte("SQLite format 3")}),
			intake.CodeHealthConnectDB},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := fileEnv(t)
			_, done := e.uploadFile(t, c.format, c.data)
			require.Equal(t, uploads.StateFailed, done.State)
			require.NotNil(t, done.ErrorCode)
			assert.Equal(t, c.code, *done.ErrorCode)
			assert.NotEmpty(t, uploads.ErrorMessages[c.code])
			assert.Zero(t, e.count(t, "raw_objects"))
			assert.Zero(t, e.count(t, "upload_chunks"), "the chunks are deleted")
		})
	}
}

func TestCreateFormatChecks(t *testing.T) {
	e := fileEnv(t)
	ctx := context.Background()
	sum := hexSum([]byte("x"))
	_, err := e.store.CreateFormat(ctx, e.tenant, e.user, "", "pdf", 1, sum)
	assert.ErrorIs(t, err, uploads.ErrInvalid)
	_, err = e.store.CreateFormat(ctx, e.tenant, e.user, uploads.SourceAppleHealthExport, intake.FormatCSV, 1, sum)
	assert.ErrorIs(t, err, uploads.ErrInvalid)
	u, err := e.store.CreateFormat(ctx, e.tenant, e.user, "", intake.FormatGarmin, 1, sum)
	require.NoError(t, err)
	assert.Equal(t, uploads.SourceFile, u.Source)
	assert.Equal(t, intake.FormatGarmin, u.Format)
}

func zipBytes(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}
