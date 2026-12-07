// SPDX-License-Identifier: AGPL-3.0-only

package uploads

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/soma-intelligence/open-health-sync/connectors/activityfiles"
	"github.com/soma-intelligence/open-health-sync/connectors/applehealth/export"
	"github.com/soma-intelligence/open-health-sync/connectors/fileimport"
	"github.com/soma-intelligence/open-health-sync/connectors/healthconnect"
	"github.com/soma-intelligence/open-health-sync/internal/collect"
	"github.com/soma-intelligence/open-health-sync/internal/intake"
)

func init() {
	for code, msg := range intake.Messages {
		ErrorMessages[code] = msg
	}
}

// Part sizes of a file import: a part holds the lines of one provider, one
// type and one day, up to partLines lines or partBytes bytes.
const (
	partLines = 5000
	partBytes = 4 << 20
)

// BatchOf is the batch of the parts of a file import: the file's SHA-256 and
// its format, so importing the same file again stores nothing twice.
func BatchOf(sha256, format string) string {
	return "file-" + format + "-" + sha256[:32]
}

// convertFile reads a file of any format but an Apple Health export with
// internal/intake and stores what it holds.
func (w *Worker) convertFile(ctx context.Context, j job, p *progress, u Upload, cr *chunkReader, format string) (export.Stats, error) {
	batch := BatchOf(u.SHA256, format)
	if err := w.start(ctx, j, batch, u.Size); err != nil {
		return export.Stats{}, err
	}
	var read atomic.Int64
	pw := &partWriter{w: w, j: j, p: p, batch: batch, groups: map[groupKey]*group{}}
	var st intake.Stats
	err := w.withHeartbeat(ctx, j, p, read.Load, func(cctx context.Context) error {
		pw.ctx = cctx
		var err error
		st, err = intake.Parse(cctx, cr, u.Size, format, w.Limits, pw, func(n int64) {
			if n > read.Load() {
				read.Store(min(n, u.Size))
			}
		})
		if err != nil {
			return err
		}
		return pw.flushAll()
	})
	return export.Stats{Records: st.Records, Skipped: st.Skipped, Invalid: st.Invalid}, err
}

type groupKey struct{ provider, typ, day string }

type group struct {
	buf   bytes.Buffer
	lines int
}

// partWriter is the intake.Sink of an import: it groups readings and record
// lines into parts and stores each part with collect.StorePart. Parts are
// numbered in the order they are stored, which a given file always repeats.
type partWriter struct {
	ctx    context.Context
	w      *Worker
	j      job
	p      *progress
	batch  string
	next   int
	groups map[groupKey]*group
}

var _ intake.Sink = (*partWriter)(nil)

func (pw *partWriter) Sample(s fileimport.Sample) error {
	line, err := fileimport.Line(s)
	if err != nil {
		return err
	}
	return pw.add(groupKey{fileimport.Slug, s.Type, s.Start.UTC().Format(time.DateOnly)}, line)
}

func (pw *partWriter) ActivityFile(format string, info activityfiles.Info, data []byte) error {
	day := info.Start.UTC().Format(time.DateOnly)
	if err := pw.store(groupKey{activityfiles.Slug, format, day}, activityfiles.Line(format, data), 1); err != nil {
		return err
	}
	pw.p.mu.Lock()
	pw.p.records++
	pw.p.mu.Unlock()
	return nil
}

func (pw *partWriter) HealthConnect(recordType string, line []byte) error {
	typ := recordType
	if !safeType(typ) {
		typ = "record"
	}
	return pw.add(groupKey{healthconnect.Slug, typ, recordDay(line)}, append(line, '\n'))
}

// recordDay is the UTC day of a Health Connect record line: its time, or
// its start time; 1970-01-01 when it states neither (the connector reads
// the times again).
func recordDay(line []byte) string {
	var r struct {
		Time      string `json:"time"`
		StartTime string `json:"startTime"`
	}
	_ = json.Unmarshal(line, &r)
	for _, s := range []string{r.Time, r.StartTime} {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC().Format(time.DateOnly)
		}
	}
	return "1970-01-01"
}

func safeType(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

func (pw *partWriter) add(k groupKey, line []byte) error {
	g := pw.groups[k]
	if g == nil {
		g = &group{}
		pw.groups[k] = g
	}
	g.buf.Write(line)
	g.lines++
	pw.p.mu.Lock()
	pw.p.records++
	pw.p.mu.Unlock()
	if g.lines >= partLines || g.buf.Len() >= partBytes {
		return pw.flush(k)
	}
	return nil
}

func (pw *partWriter) flush(k groupKey) error {
	g := pw.groups[k]
	if g == nil || g.lines == 0 {
		return nil
	}
	delete(pw.groups, k)
	return pw.store(k, g.buf.Bytes(), g.lines)
}

// flushAll stores the parts still open, in a fixed order.
func (pw *partWriter) flushAll() error {
	keys := make([]groupKey, 0, len(pw.groups))
	for k := range pw.groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		x, y := keys[a], keys[b]
		if x.provider != y.provider {
			return x.provider < y.provider
		}
		if x.typ != y.typ {
			return x.typ < y.typ
		}
		return x.day < y.day
	})
	for _, k := range keys {
		if err := pw.flush(k); err != nil {
			return err
		}
	}
	return nil
}

// store stores one part as an upload of the provider of k.
func (pw *partWriter) store(k groupKey, ndjson []byte, lines int) error {
	dev, ok := pw.w.Connectors[k.provider]
	if !ok || dev == nil {
		return collect.ErrProviderOff
	}
	day, err := time.Parse(time.DateOnly, k.day)
	if err != nil {
		return fmt.Errorf("part day: %w", err)
	}
	body, err := export.GzipPart(export.Part{NDJSON: ndjson})
	if err != nil {
		return err
	}
	n := pw.next
	pw.next++
	b, num := export.PartAddress(pw.batch, n)
	deps := collect.UploadDeps{Pool: pw.w.Store.Pool, Raw: pw.w.Store.Raw, Device: dev, Allowed: pw.w.Allowed,
		MaxDecompressedBytes: pw.w.MaxDecompressedBytes, Vault: pw.w.Store.Vault}
	resp, err := collect.StorePart(pw.ctx, deps, collect.Part{Tenant: pw.j.tenant, User: pw.j.user, Type: k.typ,
		Day: day, Batch: b, Part: num, Body: body})
	if err != nil {
		return err
	}
	pw.p.mu.Lock()
	defer pw.p.mu.Unlock()
	pw.p.parts++
	if resp.Duplicate {
		pw.p.dups++
	}
	pw.p.lines += lines
	pw.p.byType[k.typ] += lines
	return nil
}
