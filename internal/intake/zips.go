// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"path"
	"strings"

	"github.com/soma-intelligence/open-health-sync/connectors/healthconnect"
)

// healthConnectDB is the SQLite database the Android Health Connect export
// writes. It is recognized, not read.
const healthConnectDB = "health_connect_export.db"

// healthConnect reads a Health Connect export of record lines: NDJSON files
// (.ndjson, .jsonl, .json) of one Health Connect record per line, the line
// format of POST /v1/ingest/health-connect. An archive holding only the
// Android export database is CodeHealthConnectDB.
func (r *reader) healthConnect(zr *zip.Reader) error {
	lines, db := 0, false
	err := r.walk(zr, func(f *zip.File) error {
		low := strings.ToLower(f.Name)
		switch {
		case path.Base(f.Name) == healthConnectDB:
			db = true
			return nil
		case strings.HasSuffix(low, ".ndjson"), strings.HasSuffix(low, ".jsonl"), strings.HasSuffix(low, ".json"):
		default:
			return nil
		}
		data, err := r.readEntry(f)
		if err != nil {
			return err
		}
		sc := bufio.NewScanner(bytes.NewReader(data))
		sc.Buffer(make([]byte, 0, 64<<10), healthconnect.MaxLineBytes+1)
		for sc.Scan() {
			if err := r.check(); err != nil {
				return err
			}
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var rec struct {
				RecordType string `json:"recordType"`
			}
			if json.Unmarshal(line, &rec) != nil || rec.RecordType == "" {
				r.stats.invalid("health_connect")
				continue
			}
			lines++
			r.stats.Records++
			if err := r.sink.HealthConnect(rec.RecordType, bytes.Clone(line)); err != nil {
				return err
			}
		}
		if sc.Err() != nil {
			r.stats.invalid("health_connect")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if lines == 0 && db {
		return newErr(CodeHealthConnectDB)
	}
	return nil
}

// garmin reads a Garmin Connect export: every FIT, GPX and TCX file in it,
// and the archives of uploaded files it nests (one level deep, each checked
// against the limits). JSON summaries are left out.
func (r *reader) garmin(zr *zip.Reader, depth int) error {
	return r.walk(zr, func(f *zip.File) error {
		low := strings.ToLower(f.Name)
		ext := strings.TrimPrefix(path.Ext(low), ".")
		switch ext {
		case FormatFIT, FormatGPX, FormatTCX:
			data, err := r.readEntry(f)
			if err != nil {
				if CodeOf(err) == CodeFileTooLarge {
					r.stats.invalid(ext)
					return nil
				}
				return err
			}
			return r.activity(ext, data, sourceOf(FormatGarmin))
		case "zip":
			if depth > 0 {
				r.stats.skip("nested_zip")
				return nil
			}
			data, err := r.readEntry(f)
			if err != nil {
				return err
			}
			inner, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				r.stats.invalid("zip")
				return nil
			}
			if err := r.lim.check(inner); err != nil {
				return err
			}
			return r.garmin(inner, depth+1)
		case "json":
			r.stats.skip("garmin_json")
		}
		return nil
	})
}
