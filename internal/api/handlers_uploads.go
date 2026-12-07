// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/auth"
	"github.com/soma-intelligence/open-health-sync/internal/collect"
	"github.com/soma-intelligence/open-health-sync/internal/intake"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/uploads"
)

// Headers of the upload routes.
const (
	// HeaderUploadOffset is how many bytes of an upload the server holds:
	// where the next chunk starts.
	HeaderUploadOffset = "Upload-Offset"
	// HeaderUploadLength is the declared size of the upload.
	HeaderUploadLength = "Upload-Length"
)

// chunkReadTimeout bounds how long one chunk may take to arrive, as for an
// upload part.
const chunkReadTimeout = 5 * time.Minute

// mountUploads serves the resumable upload of a file export and its import
// on the server: create, send chunks (PUT with Content-Range), read where it
// stands (HEAD or GET), complete (which queues the import), cancel, and read
// the import. A tenant key acts for any of its users; a user token with the
// upload scope, only for its own user. The routes are left out without the
// Apple Health connector or an upload store.
func (s *server) mountUploads(mux *http.ServeMux) {
	if s.d.Uploads == nil || s.d.Device == nil {
		return
	}
	write := auth.MiddlewareAny(s.lookup, auth.TenantKey, auth.UserUpload)
	read := auth.MiddlewareAny(s.lookup, auth.TenantKey, auth.UserUpload, auth.UserRead)
	n := s.d.IngestLimit
	if n <= 0 {
		n = DefaultIngestLimit
	}
	perTenant := s.d.IngestTenantLimit
	if perTenant <= 0 {
		perTenant = DefaultIngestTenantLimit(n)
	}
	// A chunk holds up to 8 MiB in memory while it is checked and sealed:
	// the chunks in flight are bounded like the upload parts.
	limit := newIngestLimiter(n, perTenant, s.metrics)

	mux.Handle("POST /v1/users/{id}/uploads", write(s.idempotent(http.HandlerFunc(s.createUpload))))
	mux.Handle("PUT /v1/uploads/{upload_id}", write(limit.wrap(http.HandlerFunc(s.putUploadChunk))))
	// GET also answers HEAD, with the same headers and no body.
	mux.Handle("GET /v1/uploads/{upload_id}", read(http.HandlerFunc(s.getUpload)))
	mux.Handle("POST /v1/uploads/{upload_id}/complete", write(http.HandlerFunc(s.completeUpload)))
	mux.Handle("DELETE /v1/uploads/{upload_id}", write(http.HandlerFunc(s.cancelUpload)))
	mux.Handle("GET /v1/imports/{import_id}", read(http.HandlerFunc(s.getImport)))
}

type createUploadRequest struct {
	Source string `json:"source"`
	Format string `json:"format"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type uploadOut struct {
	UploadID      uuid.UUID  `json:"upload_id"`
	UserID        uuid.UUID  `json:"user_id"`
	Source        string     `json:"source"`
	Format        *string    `json:"format"`
	Size          int64      `json:"size"`
	SHA256        string     `json:"sha256"`
	ChunkSize     int        `json:"chunk_size"`
	ReceivedBytes int64      `json:"received_bytes"`
	Status        string     `json:"status"`
	ImportID      *uuid.UUID `json:"import_id"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     time.Time  `json:"expires_at"`
}

func toUploadOut(u uploads.Upload) uploadOut {
	return uploadOut{UploadID: u.ID, UserID: u.UserID, Source: u.Source, Format: optString(u.Format), Size: u.Size,
		SHA256: u.SHA256, ChunkSize: u.ChunkSize, ReceivedBytes: u.Received, Status: u.Status, ImportID: u.ImportID,
		CreatedAt: u.CreatedAt.UTC(), ExpiresAt: u.ExpiresAt.UTC()}
}

// optString is nil for "".
func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type importOut struct {
	ImportID       uuid.UUID      `json:"import_id"`
	UploadID       uuid.UUID      `json:"upload_id"`
	UserID         uuid.UUID      `json:"user_id"`
	Source         string         `json:"source"`
	Format         *string        `json:"format"`
	State          string         `json:"state"`
	Progress       float64        `json:"progress"`
	RecordsRead    int64          `json:"records_read"`
	Lines          int64          `json:"lines"`
	PartsStored    int            `json:"parts_stored"`
	PartsDuplicate int            `json:"parts_duplicate"`
	Counts         map[string]int `json:"counts"`
	Skipped        map[string]int `json:"skipped"`
	Invalid        map[string]int `json:"invalid"`
	ErrorCode      *string        `json:"error_code"`
	Error          *string        `json:"error"`
	CreatedAt      time.Time      `json:"created_at"`
	StartedAt      *time.Time     `json:"started_at"`
	FinishedAt     *time.Time     `json:"finished_at"`
}

func toImportOut(i uploads.Import) importOut {
	out := importOut{ImportID: i.ID, UploadID: i.UploadID, UserID: i.UserID, Source: i.Source,
		Format: optString(i.Format), State: i.State,
		Progress: i.Progress(), RecordsRead: i.RecordsRead, Lines: i.Lines, PartsStored: i.PartsStored,
		PartsDuplicate: i.PartsDuplicate, Counts: nonNil(i.LinesByType), Skipped: nonNil(i.SkippedByType),
		Invalid: nonNil(i.InvalidByType), ErrorCode: i.ErrorCode, CreatedAt: i.CreatedAt.UTC()}
	if i.ErrorCode != nil {
		msg := uploads.ErrorMessages[*i.ErrorCode]
		out.Error = &msg
	}
	if i.StartedAt != nil {
		t := i.StartedAt.UTC()
		out.StartedAt = &t
	}
	if i.FinishedAt != nil {
		t := i.FinishedAt.UTC()
		out.FinishedAt = &t
	}
	return out
}

func nonNil(m map[string]int) map[string]int {
	if m == nil {
		return map[string]int{}
	}
	return m
}

// setUploadHeaders tells a client where the upload stands.
func setUploadHeaders(w http.ResponseWriter, u uploads.Upload) {
	w.Header().Set(HeaderUploadOffset, strconv.FormatInt(u.Received, 10))
	w.Header().Set(HeaderUploadLength, strconv.FormatInt(u.Size, 10))
}

// createUpload opens an upload for the user of the path: 201 with the
// chunk size to send and when an unfinished upload expires.
func (s *server) createUpload(w http.ResponseWriter, r *http.Request) {
	p, user, ok := pathUser(w, r)
	if !ok {
		return
	}
	if p.UserID != nil && *p.UserID != user {
		notFound(w, "user")
		return
	}
	var req createUploadRequest
	if !decodeJSON(w, r, &req, false) {
		return
	}
	if slug := intake.ProviderOf(req.Format, req.Source == uploads.SourceAppleHealthExport); slug != "" &&
		!s.providerAllowed(p.TenantID, slug) {
		problem(w, http.StatusForbidden, collect.ProviderOffDetail)
		return
	}
	u, err := s.d.Uploads.CreateFormat(r.Context(), p.TenantID, user, req.Source, req.Format, req.Size, req.SHA256)
	if err != nil {
		s.uploadError(w, r, err, uploads.Upload{})
		return
	}
	tenant.SetIdempotencyUser(r.Context(), user)
	auditNote(r, "upload_id", u.ID.String())
	w.Header().Set("Location", "/v1/uploads/"+u.ID.String())
	setUploadHeaders(w, u)
	writeJSON(w, http.StatusCreated, toUploadOut(u))
}

// loadUpload resolves the upload of the path for the caller: one of its
// tenant, and of its own user for a user token. Anything else is 404.
func (s *server) loadUpload(w http.ResponseWriter, r *http.Request) (uploads.Upload, bool) {
	p, _ := auth.From(r.Context())
	id, err := uuid.Parse(r.PathValue("upload_id"))
	if err != nil {
		notFound(w, "upload")
		return uploads.Upload{}, false
	}
	u, err := s.d.Uploads.Get(r.Context(), p.TenantID, p.UserID, id)
	if err != nil {
		s.uploadError(w, r, err, uploads.Upload{})
		return uploads.Upload{}, false
	}
	auditNote(r, "user_id", u.UserID.String())
	return u, true
}

// contentRange is "bytes <first>-<last>/<total>", the only form a chunk
// takes.
var contentRange = regexp.MustCompile(`^bytes ([0-9]{1,19})-([0-9]{1,19})/([0-9]{1,19})$`)

func parseContentRange(v string) (first, last, total int64, ok bool) {
	m := contentRange.FindStringSubmatch(v)
	if m == nil {
		return 0, 0, 0, false
	}
	var err error
	if first, err = strconv.ParseInt(m[1], 10, 64); err != nil {
		return 0, 0, 0, false
	}
	if last, err = strconv.ParseInt(m[2], 10, 64); err != nil {
		return 0, 0, 0, false
	}
	if total, err = strconv.ParseInt(m[3], 10, 64); err != nil {
		return 0, 0, 0, false
	}
	return first, last, total, first <= last && last < total
}

// putUploadChunk stores one chunk: the bytes Content-Range names, which
// start at a multiple of chunk_size and span chunk_size bytes (or the rest
// of the file for the last). It answers 200 with the upload and
// Upload-Offset. A chunk cut short stores nothing: the client reads
// Upload-Offset (HEAD) and sends from there.
func (s *server) putUploadChunk(w http.ResponseWriter, r *http.Request) {
	u, ok := s.loadUpload(w, r)
	if !ok {
		return
	}
	first, last, total, ok := parseContentRange(r.Header.Get("Content-Range"))
	if !ok {
		badRequest(w, "header Content-Range is missing or invalid: want bytes <first>-<last>/<size>")
		return
	}
	if total != u.Size {
		badRequest(w, fmt.Sprintf("Content-Range names a file of %d bytes; this upload was declared with %d", total, u.Size))
		return
	}
	span, aligned := u.ChunkSpan(first)
	if !aligned || last-first+1 != span {
		badRequest(w, fmt.Sprintf("a chunk starts at a multiple of chunk_size (%d) and holds chunk_size bytes, "+
			"or the rest of the file for the last one", u.ChunkSize))
		return
	}
	if u.Status != uploads.StatusOpen {
		s.uploadError(w, r, uploads.ErrClosed, u)
		return
	}
	if first > u.Received {
		s.uploadError(w, r, &uploads.OffsetError{Expected: u.Received}, u)
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != span {
		badRequest(w, fmt.Sprintf("Content-Length is %d; Content-Range names %d bytes", r.ContentLength, span))
		return
	}
	// Ignored where unsupported (httptest's recorder).
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(chunkReadTimeout))
	body := http.MaxBytesReader(w, r.Body, span)
	data := make([]byte, span)
	if _, err := io.ReadFull(body, data); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			problem(w, http.StatusRequestEntityTooLarge, "the body is longer than Content-Range says")
			return
		}
		badRequest(w, "the body is shorter than Content-Range says or was cut short; nothing was stored, "+
			"read Upload-Offset and send the chunk again")
		return
	}
	if n, _ := body.Read(make([]byte, 1)); n > 0 {
		problem(w, http.StatusRequestEntityTooLarge, "the body is longer than Content-Range says")
		return
	}
	u, err := s.d.Uploads.PutChunk(r.Context(), u, first, data)
	if err != nil {
		s.uploadError(w, r, err, u)
		return
	}
	setUploadHeaders(w, u)
	writeJSON(w, http.StatusOK, toUploadOut(u))
}

// getUpload answers where an upload stands: Upload-Offset and
// Upload-Length, and the upload as JSON (no body for HEAD).
func (s *server) getUpload(w http.ResponseWriter, r *http.Request) {
	u, ok := s.loadUpload(w, r)
	if !ok {
		return
	}
	setUploadHeaders(w, u)
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	writeJSON(w, http.StatusOK, toUploadOut(u))
}

// completeUpload checks every byte arrived and hashes to the declared
// sha256, and queues the import: 202 with the import. Completing again
// answers the same import.
func (s *server) completeUpload(w http.ResponseWriter, r *http.Request) {
	u, ok := s.loadUpload(w, r)
	if !ok {
		return
	}
	imp, err := s.d.Uploads.Complete(r.Context(), u)
	if err != nil {
		s.uploadError(w, r, err, u)
		return
	}
	auditNote(r, "import_id", imp.ID.String())
	w.Header().Set("Location", "/v1/imports/"+imp.ID.String())
	writeJSON(w, http.StatusAccepted, toImportOut(imp))
}

// cancelUpload cancels an upload, or the import of a completed one, and
// deletes its chunks: 204. Cancelling one already closed is 204 again.
func (s *server) cancelUpload(w http.ResponseWriter, r *http.Request) {
	u, ok := s.loadUpload(w, r)
	if !ok {
		return
	}
	if err := s.d.Uploads.Cancel(r.Context(), u); err != nil {
		s.uploadError(w, r, err, u)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// getImport answers an import: its state, progress, counts by type and,
// once failed, its error code and message.
func (s *server) getImport(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.From(r.Context())
	id, err := uuid.Parse(r.PathValue("import_id"))
	if err != nil {
		notFound(w, "import")
		return
	}
	imp, err := s.d.Uploads.GetImport(r.Context(), p.TenantID, p.UserID, id)
	if errors.Is(err, uploads.ErrNotFound) {
		notFound(w, "import")
		return
	}
	if err != nil {
		internalError(w, r, "api: imports: get", err)
		return
	}
	auditNote(r, "user_id", imp.UserID.String())
	writeJSON(w, http.StatusOK, toImportOut(imp))
}

// uploadError answers an error of the upload store. u is the upload the
// request is about, when known.
func (s *server) uploadError(w http.ResponseWriter, r *http.Request, err error, u uploads.Upload) {
	var off *uploads.OffsetError
	switch {
	case errors.Is(err, uploads.ErrNotFound):
		notFound(w, "upload")
	case errors.Is(err, uploads.ErrUserGone):
		notFound(w, "user")
	case errors.Is(err, uploads.ErrBusy), errors.Is(err, uploads.ErrChunkMismatch),
		errors.Is(err, uploads.ErrImportFinished):
		problem(w, http.StatusConflict, err.Error())
	case errors.Is(err, uploads.ErrTooLarge):
		problem(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("the file is larger than this server accepts (at most %d bytes)", s.d.Uploads.MaxSize()))
	case errors.Is(err, uploads.ErrInvalid):
		badRequest(w, err.Error())
	case errors.As(err, &off):
		w.Header().Set(HeaderUploadOffset, strconv.FormatInt(off.Expected, 10))
		problem(w, http.StatusConflict, off.Error())
	case errors.Is(err, uploads.ErrIncomplete):
		setUploadHeaders(w, u)
		problem(w, http.StatusConflict, fmt.Sprintf("the upload holds %d of its %d bytes; send the rest first", u.Received, u.Size))
	case errors.Is(err, uploads.ErrHashMismatch):
		problem(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, uploads.ErrClosed):
		if u.Status == uploads.StatusCompleted {
			problem(w, http.StatusConflict, "this upload is complete; its import is under import_id")
			return
		}
		problem(w, http.StatusGone, "this upload is "+u.Status+"; start a new one")
	case rawstore.Unwritable(err):
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, "storage is full or not writable; retry later")
	default:
		internalError(w, r, "api: uploads", err)
	}
}
