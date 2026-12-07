// SPDX-License-Identifier: AGPL-3.0-only

package uploads

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/intake"
)

// split cuts data into chunks of size n and returns the refs and an open
// function counting the opens.
func split(data []byte, n int) ([]chunkRef, func(context.Context, chunkRef) ([]byte, error), *int) {
	var refs []chunkRef
	byKey := map[string][]byte{}
	for i := 0; i*n < len(data); i++ {
		part := data[i*n : min((i+1)*n, len(data))]
		key := string(rune('a' + i))
		refs = append(refs, chunkRef{idx: i, key: key, size: len(part)})
		byKey[key] = part
	}
	opens := 0
	return refs, func(_ context.Context, c chunkRef) ([]byte, error) {
		opens++
		return byKey[c.key], nil
	}, &opens
}

func TestChunkReaderReadsAcrossChunks(t *testing.T) {
	data := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	refs, open, opens := split(data, 5)
	r := newChunkReader(context.Background(), refs, 5, int64(len(data)), open)

	got := make([]byte, 12)
	n, err := r.ReadAt(got, 3)
	require.NoError(t, err)
	assert.Equal(t, 12, n)
	assert.Equal(t, data[3:15], got)

	// The whole file through a SectionReader, as zip reads it.
	all, err := io.ReadAll(io.NewSectionReader(r, 0, int64(len(data))))
	require.NoError(t, err)
	assert.Equal(t, data, all)

	// Past the end: what is left, then io.EOF.
	tail := make([]byte, 10)
	n, err = r.ReadAt(tail, int64(len(data))-4)
	assert.Equal(t, 4, n)
	require.ErrorIs(t, err, io.EOF)
	_, err = r.ReadAt(tail, int64(len(data)))
	require.ErrorIs(t, err, io.EOF)
	_, err = r.ReadAt(tail, -1)
	require.Error(t, err)
	assert.Positive(t, *opens)
}

// A sequential read opens each chunk once; the cache bounds what is held.
func TestChunkReaderCachesFewChunks(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 100)
	refs, open, opens := split(data, 10)
	r := newChunkReader(context.Background(), refs, 10, int64(len(data)), open)
	r.max = 2
	buf := make([]byte, 3)
	for off := int64(0); off < 100; off += 3 {
		_, _ = r.ReadAt(buf, off)
	}
	assert.Equal(t, 10, *opens)
	assert.LessOrEqual(t, len(r.cache), 2)
	// Back to the first chunk: evicted, opened again.
	_, err := r.ReadAt(buf, 0)
	require.NoError(t, err)
	assert.Equal(t, 11, *opens)
}

func TestChunkReaderErrors(t *testing.T) {
	data := []byte("0123456789")
	refs, _, _ := split(data, 5)
	boom := errors.New("store down")
	r := newChunkReader(context.Background(), refs, 5, 10, func(context.Context, chunkRef) ([]byte, error) { return nil, boom })
	_, err := r.ReadAt(make([]byte, 2), 0)
	require.ErrorIs(t, err, boom)
	require.ErrorIs(t, r.failure(), boom)

	// A chunk row missing.
	r = newChunkReader(context.Background(), refs[:1], 5, 10, func(context.Context, chunkRef) ([]byte, error) {
		return data[:5], nil
	})
	_, err = r.ReadAt(make([]byte, 2), 6)
	require.ErrorIs(t, err, errMissingChunk)

	// A chunk shorter than it should be.
	r = newChunkReader(context.Background(), refs, 5, 10, func(context.Context, chunkRef) ([]byte, error) {
		return data[:3], nil
	})
	_, err = r.ReadAt(make([]byte, 2), 0)
	require.ErrorIs(t, err, errCorruptChunk)
}

func TestUploadChunkSpan(t *testing.T) {
	u := Upload{Size: 25, ChunkSize: 10}
	for _, c := range []struct {
		start int64
		n     int64
		ok    bool
	}{{0, 10, true}, {10, 10, true}, {20, 5, true}, {5, 0, false}, {25, 0, false}, {-10, 0, false}} {
		n, ok := u.ChunkSpan(c.start)
		assert.Equal(t, c.ok, ok, "start %d", c.start)
		assert.Equal(t, c.n, n, "start %d", c.start)
	}
}

func TestImportProgress(t *testing.T) {
	assert.InDelta(t, 0, Import{State: StateQueued}.Progress(), 0)
	assert.InDelta(t, 0.5, Import{State: StateRunning, BytesTotal: 10, BytesRead: 5}.Progress(), 1e-9)
	assert.InDelta(t, 0.999, Import{State: StateRunning, BytesTotal: 10, BytesRead: 10}.Progress(), 1e-9)
	assert.InDelta(t, 1, Import{State: StateDone}.Progress(), 0)
}

func TestErrorMessagesCoverEveryCode(t *testing.T) {
	for _, code := range []string{ErrorNotAZip, ErrorNoExportXML, ErrorUnreadableExport, ErrorProviderOff,
		ErrorUserDeleted, ErrorProviderErasing, ErrorBatchConflict, ErrorCancelled, ErrorInternal} {
		assert.NotEmpty(t, ErrorMessages[code], code)
	}
	for code := range intake.Messages {
		assert.NotEmpty(t, ErrorMessages[code], code)
	}
	assert.Len(t, ErrorMessages, 9+len(intake.Messages))
}
