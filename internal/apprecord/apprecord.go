// SPDX-License-Identifier: AGPL-3.0-only

// Package apprecord stores app records: JSON documents the tenant's own app
// keeps for a user (a journal page, a check-in, a questionnaire answer), in
// collections the app names, kept in step between the user's devices.
//
// A device sends a change with the revision it last saw of the record. The
// change is written when that is still the record's revision, and refused as
// a conflict, with the current record, when another device wrote first. Every
// write takes the next revision of its collection, and a device reads what
// changed after the last revision it holds. The server stores the documents
// and computes nothing from them.
//
// Every query filters on the caller's tenant and user. A user of another
// tenant, or one being deleted, is ErrUserNotFound. A document is health
// data: it is never logged and never put in an error.
package apprecord

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

const (
	// MaxChanges is the most changes one push takes.
	MaxChanges = 200
	// MaxPayload is the largest document, in bytes.
	MaxPayload = 128 << 10
	// MaxDepth is how deep a document may nest.
	MaxDepth = 64
	// DefaultLimit and MaxLimit bound a page, as on every list.
	DefaultLimit = 100
	MaxLimit     = 1000
	// maxPageBytes ends a page before its limit once its documents add up to
	// this much.
	maxPageBytes = 4 << 20
	// TombstoneRetention is how long a deleted record is still listed as
	// deleted. A device away for longer reads its collections again.
	TombstoneRetention = 90 * 24 * time.Hour
)

var (
	// ErrUserNotFound means the user is not an active user of the tenant.
	ErrUserNotFound = errors.New("apprecord: user not found")
	// ErrCursorExpired means tombstones after the cursor were purged: the
	// reader missed deletions and must read the collection from its start.
	ErrCursorExpired = errors.New("apprecord: cursor expired")
)

// InvalidError is a caller mistake (the API answers 400 with Msg). Msg names
// the field, never its value.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return "apprecord: " + e.Msg }

func invalid(format string, args ...any) error {
	return &InvalidError{Msg: fmt.Sprintf(format, args...)}
}

var collectionName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// CheckCollection refuses a name that is not one of a collection. A
// collection needs no other declaration: its first record creates it.
func CheckCollection(name string) error {
	if !collectionName.MatchString(name) {
		return invalid("collection must be 1 to 64 lowercase letters, digits and underscores, starting with a letter")
	}
	return nil
}

// Change is one record as a device wants it.
type Change struct {
	ID uuid.UUID
	// Base is the revision of the record the device last saw: 0 when it has
	// never seen one, so the record must not exist.
	Base    int64
	Deleted bool
	// Payload is the document, a JSON object. It is ignored on a deletion.
	Payload json.RawMessage
}

// Record is a stored record. Payload is nil on a deleted one. A conflict on a
// record the server does not have carries a Record at revision 0, deleted.
type Record struct {
	ID        uuid.UUID       `json:"id"`
	Revision  int64           `json:"revision"`
	Deleted   bool            `json:"deleted"`
	Payload   json.RawMessage `json:"payload"`
	UpdatedAt *time.Time      `json:"updated_at"`
}

// What became of a change.
const (
	Applied  = "applied"
	Conflict = "conflict"
	Rejected = "rejected"
)

// Outcome answers one change.
type Outcome struct {
	ID      uuid.UUID `json:"id"`
	Outcome string    `json:"outcome"`
	// Revision is the record's revision, on an applied change.
	Revision int64 `json:"revision,omitempty"`
	// Record is what the server holds, on a conflict.
	Record *Record `json:"record,omitempty"`
	// Reason says why, on a rejected change. It never quotes the document.
	Reason string `json:"reason,omitempty"`
}

// Page is one page of a collection, by revision.
type Page struct {
	Records []Record `json:"data"`
	// NextAfter is the cursor of the next read: the last revision of the
	// page, or the caller's own cursor when nothing is newer.
	NextAfter int64 `json:"next_after"`
	HasMore   bool  `json:"has_more"`
}

// canonical checks a document and returns it as it is stored: the text a
// jsonb column would print, so that two texts of one document compare equal
// and a sealed document reads back as a clear one does.
func canonical(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, errors.New("payload is required")
	}
	tooLarge := fmt.Errorf("payload is larger than %d bytes", MaxPayload)
	if len(raw) > MaxPayload {
		return nil, tooLarge
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, errors.New("payload is not valid JSON")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("payload holds more than one JSON value")
	}
	if _, ok := doc.(map[string]any); !ok {
		return nil, errors.New("payload must be a JSON object")
	}
	if err := checkValue(doc, 1); err != nil {
		return nil, err
	}
	out := vault.JSONBText(raw)
	if len(out) > MaxPayload {
		return nil, tooLarge
	}
	return out, nil
}

// checkValue refuses what a jsonb column cannot hold, or holds only at a
// size out of proportion with its text.
func checkValue(v any, depth int) error {
	switch v.(type) {
	case []any, map[string]any:
		if depth > MaxDepth {
			return fmt.Errorf("payload nests deeper than %d levels", MaxDepth)
		}
	}
	switch x := v.(type) {
	case string:
		return checkString(x)
	case json.Number:
		return checkNumber(string(x))
	case []any:
		for _, e := range x {
			if err := checkValue(e, depth+1); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, e := range x {
			if err := checkString(k); err != nil {
				return err
			}
			if err := checkValue(e, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkString(s string) error {
	if strings.ContainsRune(s, 0) {
		return errors.New(`payload holds a NUL character (\u0000)`)
	}
	return nil
}

func checkNumber(s string) error {
	outside := errors.New("payload holds a number outside the range of a double")
	if _, err := strconv.ParseFloat(s, 64); err != nil {
		return outside
	}
	// ParseFloat reads a number too small for a double as 0.
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		if e, err := strconv.Atoi(s[i+1:]); err != nil || e < -400 || e > 400 {
			return outside
		}
	}
	return nil
}
