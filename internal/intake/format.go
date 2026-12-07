// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"strings"
)

// The formats of an upload, as its format field names them.
const (
	FormatAppleHealth   = "apple_health"   // export.zip, or a bare export.xml
	FormatGoogleTakeout = "google_takeout" // a Google Takeout zip with Fit data
	FormatHealthConnect = "health_connect" // a Health Connect export zip
	FormatSamsungHealth = "samsung_health" // a Samsung Health export zip (CSV files)
	FormatGarmin        = "garmin"         // a Garmin Connect export zip
	FormatFIT           = "fit"            // one FIT file: activity or monitoring
	FormatGPX           = "gpx"
	FormatTCX           = "tcx"
	FormatCSV           = "csv"  // header timestamp,type,value,unit
	FormatJSON          = "json" // Open mHealth data points or this server's samples
)

// Formats lists every format, in the order the documentation gives them.
var Formats = []string{FormatAppleHealth, FormatGoogleTakeout, FormatHealthConnect, FormatSamsungHealth,
	FormatGarmin, FormatFIT, FormatGPX, FormatTCX, FormatCSV, FormatJSON}

// ValidFormat reports whether f is one of Formats.
func ValidFormat(f string) bool {
	for _, v := range Formats {
		if f == v {
			return true
		}
	}
	return false
}

// Kind is what Detect found: the format and whether it is a zip.
type Kind struct {
	Format string
	Zip    bool
}

const sniffBytes = 4096

// Detect recognizes the format of the size bytes r reads. A file it does not
// recognize is an *Error with CodeUnknownFormat. A zip is checked against
// lim before its entry names are read: an archive over the limits is an
// *Error with CodeArchiveTooLarge or CodeUnsafePath.
func Detect(r io.ReaderAt, size int64, lim Limits) (Kind, error) {
	head := make([]byte, min(int64(sniffBytes), size))
	n, err := r.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return Kind{}, err
	}
	head = head[:n]
	switch {
	case bytes.HasPrefix(head, []byte("PK\x03\x04")), bytes.HasPrefix(head, []byte("PK\x05\x06")):
		zr, err := zip.NewReader(r, size)
		if err != nil {
			return Kind{}, codeErr(CodeUnreadable, err)
		}
		f, err := detectZip(zr, lim)
		if err != nil {
			return Kind{}, err
		}
		return Kind{Format: f, Zip: true}, nil
	case isFIT(head):
		return Kind{Format: FormatFIT}, nil
	}
	text := bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))
	text = bytes.TrimLeft(text, " \t\r\n")
	switch {
	case len(text) == 0:
		return Kind{}, newErr(CodeUnknownFormat)
	case text[0] == '<':
		switch xmlRoot(text) {
		case "HealthData":
			return Kind{Format: FormatAppleHealth}, nil
		case "gpx":
			return Kind{Format: FormatGPX}, nil
		case "TrainingCenterDatabase":
			return Kind{Format: FormatTCX}, nil
		}
	case text[0] == '{' || text[0] == '[':
		return Kind{Format: FormatJSON}, nil
	case isGenericCSV(text):
		return Kind{Format: FormatCSV}, nil
	}
	return Kind{}, newErr(CodeUnknownFormat)
}

// isFIT reports a FIT file header: a header size of 12 or 14 and ".FIT" at
// offset 8.
func isFIT(b []byte) bool {
	return len(b) >= 12 && (b[0] == 12 || b[0] == 14) && string(b[8:12]) == ".FIT"
}

// xmlRoot returns the local name of the first element, read from the head of
// a document; "" when there is none in it.
func xmlRoot(head []byte) string {
	dec := xml.NewDecoder(bytes.NewReader(head))
	dec.Strict = false
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name.Local
		}
	}
}

// isGenericCSV reports a first line naming at least timestamp, type and
// value columns.
func isGenericCSV(head []byte) bool {
	line, _, _ := bufio.NewReader(bytes.NewReader(head)).ReadLine()
	cols := map[string]bool{}
	for _, c := range strings.Split(strings.ToLower(string(line)), ",") {
		cols[strings.Trim(strings.TrimSpace(c), `"`)] = true
	}
	return cols["timestamp"] && cols["type"] && cols["value"]
}

// detectZip names the export a zip holds from its entry names, after the
// archive passed the limits.
func detectZip(zr *zip.Reader, lim Limits) (string, error) {
	if err := lim.check(zr); err != nil {
		return "", err
	}
	var fit, ndjson bool
	for _, f := range zr.File {
		name := f.Name
		base := path.Base(name)
		low := strings.ToLower(name)
		switch {
		case base == "export.xml":
			return FormatAppleHealth, nil
		case strings.Contains(low, "takeout/fit/") || strings.HasPrefix(low, "fit/all data/") ||
			strings.HasPrefix(low, "fit/daily activity metrics/"):
			return FormatGoogleTakeout, nil
		case strings.HasPrefix(base, "com.samsung.") && strings.HasSuffix(low, ".csv"):
			return FormatSamsungHealth, nil
		case base == healthConnectDB:
			return FormatHealthConnect, nil
		case strings.HasPrefix(low, "di_connect/") || strings.Contains(low, "/di_connect/") ||
			strings.Contains(low, "di-connect-"):
			return FormatGarmin, nil
		case strings.HasSuffix(low, ".fit"), strings.HasSuffix(low, ".gpx"), strings.HasSuffix(low, ".tcx"):
			fit = true
		case strings.HasSuffix(low, ".ndjson"), strings.HasSuffix(low, ".jsonl"):
			ndjson = ndjson || firstLineHas(f, `"recordType"`)
		}
	}
	switch {
	case ndjson:
		return FormatHealthConnect, nil
	case fit:
		return FormatGarmin, nil
	}
	return "", newErr(CodeUnknownFormat)
}

// firstLineHas reports whether the first line of an entry contains s.
func firstLineHas(f *zip.File, s string) bool {
	rc, err := f.Open()
	if err != nil {
		return false
	}
	defer rc.Close()
	line, _, _ := bufio.NewReaderSize(io.LimitReader(rc, 64<<10), 64<<10).ReadLine()
	return bytes.Contains(line, []byte(s))
}

// ProviderOf is the provider an upload of format stores its data as, when
// one provider holds all of it: apple_health for an Apple Health export,
// health_connect for a Health Connect export, file_import for the formats
// read into readings. "" when the format is not named or spans providers
// (FIT, GPX, TCX and Garmin files hold activities and readings). apple is
// true for an upload whose source is the Apple Health export.
func ProviderOf(format string, apple bool) string {
	switch {
	case apple || format == FormatAppleHealth:
		return "apple_health"
	case format == FormatHealthConnect:
		return "health_connect"
	case format == FormatCSV, format == FormatJSON, format == FormatSamsungHealth, format == FormatGoogleTakeout:
		return "file_import"
	}
	return ""
}
