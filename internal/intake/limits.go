// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"archive/zip"
	"io"
	"path"
	"strings"
)

// Limits bound what an archive may expand to. The zero value of a field
// means its default.
type Limits struct {
	// MaxEntries caps the number of entries of one archive.
	MaxEntries int
	// MaxUncompressed caps the sum of the declared uncompressed sizes.
	MaxUncompressed int64
	// MaxRatio caps the compression ratio of an entry larger than
	// ratioFloor bytes (uncompressed over compressed).
	MaxRatio int64
	// MaxEntryBytes caps one entry this package reads whole into memory: a
	// CSV, a JSON file, an activity file, a nested archive.
	MaxEntryBytes int64
}

// Defaults of Limits.
const (
	DefaultMaxEntries            = 200_000
	DefaultMaxUncompressed int64 = 64 << 30
	DefaultMaxRatio        int64 = 200
	DefaultMaxEntryBytes   int64 = 256 << 20
	// ratioFloor: a small entry may compress well without being a bomb.
	ratioFloor = 1 << 20
)

func (l Limits) withDefaults() Limits {
	if l.MaxEntries <= 0 {
		l.MaxEntries = DefaultMaxEntries
	}
	if l.MaxUncompressed <= 0 {
		l.MaxUncompressed = DefaultMaxUncompressed
	}
	if l.MaxRatio <= 0 {
		l.MaxRatio = DefaultMaxRatio
	}
	if l.MaxEntryBytes <= 0 {
		l.MaxEntryBytes = DefaultMaxEntryBytes
	}
	return l
}

// CheckZip checks an archive against the limits from its central directory,
// before any entry is read: CodeArchiveTooLarge for too many entries, too
// many bytes or a ratio over MaxRatio, CodeUnsafePath for an entry whose name
// is absolute, climbs out with "..", or holds a backslash or a NUL.
// archive/zip then refuses to inflate an entry past its declared size, so
// the declared sizes bound what reading can produce.
func (l Limits) CheckZip(zr *zip.Reader) error { return l.check(zr) }

func (l Limits) check(zr *zip.Reader) error {
	l = l.withDefaults()
	if len(zr.File) > l.MaxEntries {
		return codef(CodeArchiveTooLarge, "%d entries", len(zr.File))
	}
	var total uint64
	for _, f := range zr.File {
		if !SafeName(f.Name) {
			return newErr(CodeUnsafePath)
		}
		total += f.UncompressedSize64
		if total > uint64(l.MaxUncompressed) {
			return codef(CodeArchiveTooLarge, "more than %d bytes uncompressed", l.MaxUncompressed)
		}
		if f.UncompressedSize64 > ratioFloor {
			c := max(f.CompressedSize64, 1)
			if f.UncompressedSize64/c > uint64(l.MaxRatio) {
				return codef(CodeArchiveTooLarge, "an entry compressed more than %d to 1", l.MaxRatio)
			}
		}
	}
	return nil
}

// SafeName reports whether an archive entry name stays inside the archive:
// relative, no ".." segment, no backslash, no NUL, no drive letter.
func SafeName(name string) bool {
	if name == "" || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") {
		return false
	}
	if len(name) >= 2 && name[1] == ':' {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return false
		}
	}
	return !strings.HasPrefix(path.Clean(name), "../")
}

// readEntry reads one entry whole, refusing one over MaxEntryBytes.
func (l Limits) readEntry(f *zip.File) ([]byte, error) {
	l = l.withDefaults()
	if f.UncompressedSize64 > uint64(l.MaxEntryBytes) {
		return nil, newErr(CodeFileTooLarge)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, codeErr(CodeUnreadable, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, l.MaxEntryBytes+1))
	if err != nil {
		return nil, codeErr(CodeUnreadable, err)
	}
	if int64(len(b)) > l.MaxEntryBytes {
		return nil, newErr(CodeFileTooLarge)
	}
	return b, nil
}
