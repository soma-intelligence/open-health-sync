// SPDX-License-Identifier: AGPL-3.0-only

package uploads

import (
	"context"
	"errors"
	"io"
	"sync"
)

// defaultCachedChunks is how many opened chunks a chunkReader keeps: one
// or two for the export.xml stream, the rest for the route and ECG files the
// conversion opens on the side. At 8 MiB a chunk, 48 MiB per import.
const defaultCachedChunks = 6

// chunkReader is an io.ReaderAt over the chunks of a completed upload. It
// opens a chunk when a read reaches it and keeps the last few opened, so a
// zip reader streaming one entry opens each chunk about once, and the file
// is never whole in memory nor written anywhere in clear.
type chunkReader struct {
	ctx       context.Context
	chunks    []chunkRef
	chunkSize int64
	size      int64
	open      func(context.Context, chunkRef) ([]byte, error)
	max       int

	mu    sync.Mutex
	cache []cachedChunk // most recently used last
	err   error         // the first error of open, for the caller to classify
}

type cachedChunk struct {
	idx  int
	data []byte
}

// errMissingChunk means the chunk rows do not cover the upload.
var errMissingChunk = errors.New("a chunk of the upload is missing")

func newChunkReader(ctx context.Context, chunks []chunkRef, chunkSize, size int64,
	open func(context.Context, chunkRef) ([]byte, error)) *chunkReader {
	return &chunkReader{ctx: ctx, chunks: chunks, chunkSize: chunkSize, size: size, open: open, max: defaultCachedChunks}
}

// ReadAt implements io.ReaderAt.
func (r *chunkReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("uploads: negative offset")
	}
	n := 0
	for n < len(p) {
		at := off + int64(n)
		if at >= r.size {
			return n, io.EOF
		}
		idx := int(at / r.chunkSize)
		data, err := r.chunk(idx)
		if err != nil {
			return n, err
		}
		n += copy(p[n:], data[at-int64(idx)*r.chunkSize:])
	}
	return n, nil
}

func (r *chunkReader) chunk(idx int) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	for i, c := range r.cache {
		if c.idx == idx {
			r.cache = append(append(r.cache[:i:i], r.cache[i+1:]...), c)
			return c.data, nil
		}
	}
	if idx >= len(r.chunks) || r.chunks[idx].idx != idx {
		r.err = errMissingChunk
		return nil, r.err
	}
	data, err := r.open(r.ctx, r.chunks[idx])
	if err == nil && int64(len(data)) != min(r.chunkSize, r.size-int64(idx)*r.chunkSize) {
		err = errCorruptChunk
	}
	if err != nil {
		r.err = err
		return nil, err
	}
	if len(r.cache) >= r.max {
		r.cache = r.cache[1:]
	}
	r.cache = append(r.cache, cachedChunk{idx: idx, data: data})
	return data, nil
}

// failure is the first error opening a chunk, if any.
func (r *chunkReader) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}
