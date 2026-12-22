// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/apprecord"
	"github.com/soma-intelligence/open-health-sync/internal/auth"
)

type pushAppRecordsRequest struct {
	Changes []struct {
		ID           *uuid.UUID      `json:"id"`
		BaseRevision *int64          `json:"base_revision"`
		Deleted      bool            `json:"deleted"`
		Payload      json.RawMessage `json:"payload"`
	} `json:"changes"`
}

type pushAppRecordsResponse struct {
	Outcomes []apprecord.Outcome `json:"outcomes"`
}

func (s *server) mountAppRecords(mux *http.ServeMux) {
	// A push needs no Idempotency-Key: sent again, a change that landed is
	// answered applied at the revision it took.
	s.userRoute(mux, auth.UserUpload, "POST /v1/users/{id}/app-records/{collection}", s.pushAppRecords)
	s.userRoute(mux, auth.UserRead, "GET /v1/users/{id}/app-records/{collection}", s.listAppRecords)
}

func (s *server) pushAppRecords(w http.ResponseWriter, r *http.Request) {
	p, user, ok := pathUser(w, r)
	if !ok {
		return
	}
	collection := r.PathValue("collection")
	if !appRecordErr(w, r, apprecord.CheckCollection(collection), "") {
		return
	}
	var req pushAppRecordsRequest
	// A document that cannot be stored is refused on its own (rejected), so
	// one bad record does not hold back the rest of a device's queue.
	if _, ok := decodeBody(w, r, &req, false); !ok {
		return
	}
	changes := make([]apprecord.Change, len(req.Changes))
	for i, c := range req.Changes {
		if c.ID == nil {
			badRequest(w, "changes["+strconv.Itoa(i)+"].id is required")
			return
		}
		changes[i] = apprecord.Change{ID: *c.ID, Deleted: c.Deleted, Payload: c.Payload}
		if c.BaseRevision != nil {
			changes[i].Base = *c.BaseRevision
		}
	}
	out, err := apprecord.Push(r.Context(), s.d.Pool, p.TenantID, user, collection, changes)
	if !appRecordErr(w, r, err, "api: push app records") {
		return
	}
	writeJSON(w, http.StatusOK, pushAppRecordsResponse{Outcomes: out})
}

func (s *server) listAppRecords(w http.ResponseWriter, r *http.Request) {
	p, user, ok := pathUser(w, r)
	if !ok {
		return
	}
	collection := r.PathValue("collection")
	if !appRecordErr(w, r, apprecord.CheckCollection(collection), "") {
		return
	}
	var (
		q   apprecord.Query
		err error
	)
	if q.Limit, err = parseLimit(r); err != nil {
		badRequest(w, err.Error())
		return
	}
	qs := r.URL.Query()
	if v := qs.Get("after"); v != "" {
		after, err := strconv.ParseInt(v, 10, 64)
		if err != nil || after < 0 {
			badRequest(w, "after must be a revision: an integer, 0 or more")
			return
		}
		q.After = &after
	}
	if v := qs.Get("resync"); v != "" {
		if q.Resync, err = strconv.ParseBool(v); err != nil {
			badRequest(w, "resync must be true or false")
			return
		}
	}
	page, err := apprecord.List(r.Context(), s.d.Pool, p.TenantID, user, collection, q)
	if !appRecordErr(w, r, err, "api: list app records") {
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// appRecordErr writes the problem for err and returns false; it returns true
// when err is nil. A refusal names the field, never the value sent.
func appRecordErr(w http.ResponseWriter, r *http.Request, err error, msg string) bool {
	var ie *apprecord.InvalidError
	switch {
	case err == nil:
		return true
	case errors.As(err, &ie):
		badRequest(w, ie.Msg)
	case errors.Is(err, apprecord.ErrCursorExpired):
		problem(w, http.StatusGone, "deletions after this revision are no longer listed; "+
			"read the collection again from its start with resync=true and drop the records it does not list")
	case errors.Is(err, apprecord.ErrUserNotFound):
		notFound(w, "user")
	default:
		internalError(w, r, msg, err)
	}
	return false
}
