// SPDX-License-Identifier: AGPL-3.0-only

package export

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// NewReader converts an archive read through an io.ReaderAt exactly as Open
// converts the same file: same parts, same bytes, same batch.
func TestNewReaderMatchesOpen(t *testing.T) {
	name := fixtureZip(t)
	want, wantStats := convertFile(t, name, Options{})

	b, err := os.ReadFile(name)
	require.NoError(t, err)
	e, err := NewReader(bytes.NewReader(b), int64(len(b)))
	require.NoError(t, err)
	defer e.Close()
	var got []Part
	stats, err := Convert(context.Background(), e, Options{}, func(p Part) error {
		got = append(got, p)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, wantStats, stats)
	require.Len(t, got, len(want))
	for i := range want {
		assert.Equal(t, want[i].NDJSON, got[i].NDJSON, "part %d", i)
	}

	size, err := e.XMLSize()
	require.NoError(t, err)
	assert.Equal(t, size, e.XMLRead(), "the whole of export.xml was read")
}

func TestNewReaderErrors(t *testing.T) {
	_, err := NewReader(strings.NewReader("not a zip at all"), 16)
	require.ErrorIs(t, err, zip.ErrFormat)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("notes.txt")
	require.NoError(t, err)
	_, err = w.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	_, err = NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.ErrorIs(t, err, ErrNoExportXML)
}

func TestPartAddressAndGzip(t *testing.T) {
	b, n := PartAddress("ahx-1", 5)
	assert.Equal(t, "ahx-1", b)
	assert.Equal(t, 5, n)
	b, n = PartAddress("ahx-1", maxPartNumber+3)
	assert.Equal(t, "ahx-1-1", b)
	assert.Equal(t, 3, n)

	p := Part{NDJSON: []byte(`{"a":1}` + "\n")}
	one, err := GzipPart(p)
	require.NoError(t, err)
	two, err := GzipPart(p)
	require.NoError(t, err)
	assert.Equal(t, one, two)
}

// NewXMLReader converts a bare export.xml as Open converts the same file on
// disk with no sibling folders: the same records, routes and ECGs left out.
func TestNewXMLReaderMatchesBareXML(t *testing.T) {
	src, err := os.ReadFile("testdata/apple_health_export/export.xml")
	require.NoError(t, err)
	dir := t.TempDir()
	name := dir + "/export.xml"
	require.NoError(t, os.WriteFile(name, src, 0o600))
	want, wantStats := convertFile(t, name, Options{})

	e := NewXMLReader(bytes.NewReader(src), int64(len(src)))
	defer e.Close()
	var got []Part
	stats, err := Convert(context.Background(), e, Options{}, func(p Part) error {
		got = append(got, p)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, wantStats, stats)
	require.Len(t, got, len(want))
	for i := range want {
		assert.Equal(t, want[i].NDJSON, got[i].NDJSON, "part %d", i)
	}
	size, err := e.XMLSize()
	require.NoError(t, err)
	assert.Equal(t, int64(len(src)), size)
	date, err := e.ExportDate()
	require.NoError(t, err)
	assert.NotEmpty(t, date)
}
