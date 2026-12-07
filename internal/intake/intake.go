// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"

	"github.com/soma-intelligence/open-health-sync/connectors/activityfiles"
	"github.com/soma-intelligence/open-health-sync/connectors/fileimport"
)

// Sink receives what a file holds. The upload worker groups it into parts
// and stores them. A Sink error stops the reading and is returned as is.
type Sink interface {
	// Sample is one normalized reading for connectors/fileimport.
	Sample(s fileimport.Sample) error
	// ActivityFile is one FIT, GPX or TCX activity for
	// connectors/activityfiles, checked with activityfiles.Inspect.
	ActivityFile(format string, info activityfiles.Info, data []byte) error
	// HealthConnect is one Health Connect record line, without its newline.
	HealthConnect(recordType string, line []byte) error
}

// Stats counts what a reading found. It holds type names and counts only.
type Stats struct {
	Records int            // readings, files and lines handed to the Sink
	Skipped map[string]int // records of a type not stored, by type
	Invalid map[string]int // records that could not be read, by type
}

func (s *Stats) skip(t string) {
	if s.Skipped == nil {
		s.Skipped = map[string]int{}
	}
	s.Skipped[safeTypeName(t)]++
}

func (s *Stats) invalid(t string) {
	if s.Invalid == nil {
		s.Invalid = map[string]int{}
	}
	s.Invalid[safeTypeName(t)]++
}

// reader is one reading in progress.
type reader struct {
	ctx      context.Context
	sink     Sink
	lim      Limits
	stats    Stats
	progress func(int64)
	format   string
	// inflated counts the bytes read out of archives, nested ones
	// included: past MaxUncompressed the import stops.
	inflated int64
}

// readEntry reads one archive entry whole, within the limits.
func (r *reader) readEntry(f *zip.File) ([]byte, error) {
	r.inflated += int64(f.UncompressedSize64)
	if r.inflated > r.lim.MaxUncompressed {
		return nil, codef(CodeArchiveTooLarge, "more than %d bytes uncompressed", r.lim.MaxUncompressed)
	}
	return r.lim.readEntry(f)
}

// sample normalizes a reading and hands it on: a type the server does not
// store is counted as skipped, a reading that does not check as invalid.
func (r *reader) sample(s fileimport.Sample) error {
	s.Format = r.format
	err := s.Normalize()
	switch {
	case errors.Is(err, fileimport.ErrUnknownType):
		r.stats.skip(s.Type)
		return nil
	case err != nil:
		r.stats.invalid(s.Type)
		return nil
	}
	r.stats.Records++
	return r.sink.Sample(s)
}

// activity checks an activity file and hands it on. A FIT file that holds no
// activity is read as a monitoring file.
func (r *reader) activity(format string, data []byte, source string) error {
	info, err := activityfiles.Inspect(format, data)
	switch {
	case err == nil:
		r.stats.Records++
		return r.sink.ActivityFile(format, info, data)
	case format == FormatFIT && errors.Is(err, activityfiles.ErrNotActivity):
		return r.monitoring(data, source)
	case errors.Is(err, activityfiles.ErrTooLarge):
		r.stats.invalid(format)
		return nil
	}
	r.stats.skip(format)
	return nil
}

func (r *reader) check() error { return r.ctx.Err() }

// Parse reads the size bytes of r as format (one of Formats but
// FormatAppleHealth, which connectors/applehealth/export reads) and hands
// what it holds to sink. progress, when set, is called with the bytes of the
// file read so far. A file with nothing to import is CodeNoRecords.
func Parse(ctx context.Context, r io.ReaderAt, size int64, format string, lim Limits, sink Sink,
	progress func(int64)) (Stats, error) {
	rd := &reader{ctx: ctx, sink: sink, lim: lim.withDefaults(), progress: progress, format: format}
	if progress == nil {
		rd.progress = func(int64) {}
	}
	err := rd.parse(r, size)
	if err == nil && rd.stats.Records == 0 {
		err = newErr(CodeNoRecords)
	}
	return rd.stats, err
}

func (r *reader) parse(ra io.ReaderAt, size int64) error {
	switch r.format {
	case FormatFIT, FormatGPX, FormatTCX, FormatCSV, FormatJSON:
		if size > r.lim.MaxEntryBytes {
			return newErr(CodeFileTooLarge)
		}
		data := make([]byte, size)
		if _, err := ra.ReadAt(data, 0); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		defer r.progress(size)
		switch r.format {
		case FormatCSV:
			return r.genericCSV(data)
		case FormatJSON:
			return r.json(data)
		}
		if err := r.activity(r.format, data, sourceOf(r.format)); err != nil {
			return err
		}
		if r.stats.Records == 0 && len(r.stats.Skipped) > 0 {
			return newErr(CodeUnreadable)
		}
		return nil
	case FormatGoogleTakeout, FormatHealthConnect, FormatSamsungHealth, FormatGarmin:
		zr, err := zip.NewReader(ra, size)
		if err != nil {
			return codeErr(CodeFormatMismatch, err)
		}
		if err := r.lim.check(zr); err != nil {
			return err
		}
		switch r.format {
		case FormatGoogleTakeout:
			return r.takeout(zr)
		case FormatHealthConnect:
			return r.healthConnect(zr)
		case FormatSamsungHealth:
			return r.samsung(zr)
		default:
			return r.garmin(zr, 0)
		}
	}
	return newErr(CodeUnknownFormat)
}

// sourceOf is the source slug of the readings of a format.
func sourceOf(format string) string {
	switch format {
	case FormatGoogleTakeout:
		return "google_fit"
	case FormatGarmin:
		return "garmin"
	case FormatSamsungHealth:
		return "samsung_health"
	case FormatHealthConnect:
		return "health_connect"
	case FormatJSON:
		return "json_import"
	case FormatCSV:
		return "csv_import"
	}
	return "file_import"
}

// walk calls fn for each regular entry of zr, in archive order, reporting
// progress by compressed bytes.
func (r *reader) walk(zr *zip.Reader, fn func(f *zip.File) error) error {
	var done int64
	for _, f := range zr.File {
		if err := r.check(); err != nil {
			return err
		}
		if f.FileInfo().IsDir() || strings.HasPrefix(path.Base(f.Name), "._") ||
			strings.HasPrefix(f.Name, "__MACOSX/") {
			continue
		}
		if err := fn(f); err != nil {
			return err
		}
		done += int64(f.CompressedSize64)
		r.progress(done)
	}
	return nil
}

// trimBOM drops a UTF-8 byte order mark.
func trimBOM(b []byte) []byte { return bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")) }
