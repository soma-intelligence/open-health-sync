// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"errors"
	"fmt"
)

// The error codes of an import that fails on the file itself. The API serves
// them as the import's error_code with Messages; each message is one line.
const (
	CodeUnknownFormat   = "unknown_format"
	CodeFormatMismatch  = "format_mismatch"
	CodeUnreadable      = "unreadable_file"
	CodeArchiveTooLarge = "archive_too_large"
	CodeUnsafePath      = "unsafe_path"
	CodeFileTooLarge    = "file_too_large"
	CodeNoRecords       = "no_records"
	CodeHealthConnectDB = "health_connect_database"
)

// Messages are the one line messages of the codes.
var Messages = map[string]string{
	CodeUnknownFormat:   "This file type is not supported. Upload a health export, a FIT, GPX or TCX file, or a CSV or JSON file.",
	CodeFormatMismatch:  "The file does not match the format chosen for it.",
	CodeUnreadable:      "The file is damaged or not laid out as its format expects.",
	CodeArchiveTooLarge: "The archive expands to more than this server accepts.",
	CodeUnsafePath:      "The archive holds a file with an unsafe path and was refused.",
	CodeFileTooLarge:    "A file inside the archive is larger than this server reads.",
	CodeNoRecords:       "The file holds no readings this server can import.",
	CodeHealthConnectDB: "Health Connect database exports are not read yet. Share from the app with the Open Health Sync SDK instead.",
}

// Error is a failure of the file, with its code.
type Error struct {
	Code string
	err  error
}

func (e *Error) Error() string {
	if e.err != nil {
		return "intake: " + e.Code + ": " + e.err.Error()
	}
	return "intake: " + e.Code
}

func (e *Error) Unwrap() error { return e.err }

func newErr(code string) error { return &Error{Code: code} }

func codeErr(code string, err error) error { return &Error{Code: code, err: err} }

func codef(code, format string, a ...any) error {
	return &Error{Code: code, err: fmt.Errorf(format, a...)}
}

// CodeOf returns the code of an *Error in err's chain, "" for none.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
