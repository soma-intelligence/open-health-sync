// SPDX-License-Identifier: AGPL-3.0-only

package uploads

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/intake"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// SourceAppleHealthExport is the source of an Apple Health export.zip.
const SourceAppleHealthExport = "apple_health_export"

// SourceFile is the source of any other file: its format is named by the
// upload or recognized from its bytes (internal/intake).
const SourceFile = "file"

// Sources are the sources an upload may declare.
var Sources = []string{SourceAppleHealthExport, SourceFile}

// Defaults of Store.
const (
	// DefaultChunkSize is the size of every chunk but the last.
	DefaultChunkSize = 8 << 20
	// DefaultMaxBytes caps the size of one upload (OHS_UPLOAD_MAX_MIB).
	DefaultMaxBytes int64 = 8 << 30
	// DefaultTTL is how long an open upload lives after its last chunk
	// (OHS_UPLOAD_EXPIRY_HOURS).
	DefaultTTL = 24 * time.Hour
)

// Upload states.
const (
	StatusOpen      = "open"
	StatusCompleted = "completed"
	StatusCancelled = "cancelled"
	StatusExpired   = "expired"
	StatusRejected  = "rejected"
)

// Errors of Store. Their messages are what the API answers.
var (
	ErrNotFound = errors.New("upload not found")
	// ErrBusy means the user already has an open upload or an import that
	// has not finished: one at a time per user.
	ErrBusy = errors.New("this user already has an upload or an import in progress; finish or cancel it first")
	// ErrTooLarge means the declared size is over Store.MaxBytes.
	ErrTooLarge = errors.New("the file is larger than this server accepts")
	// ErrInvalid wraps a request that can never succeed as sent.
	ErrInvalid = errors.New("invalid upload request")
	// ErrClosed means the upload no longer takes chunks: cancelled,
	// expired, rejected or already completed (Upload.Status says which).
	ErrClosed = errors.New("this upload is closed")
	// ErrChunkMismatch means a chunk already received is sent again with
	// other bytes.
	ErrChunkMismatch = errors.New("this range was already received with other bytes")
	// ErrIncomplete means complete was called before every byte arrived.
	ErrIncomplete = errors.New("the upload is not complete")
	// ErrHashMismatch means the bytes received do not hash to the declared
	// SHA-256. The upload is rejected and its chunks deleted.
	ErrHashMismatch = errors.New("the bytes received do not match the declared sha256; start a new upload")
	// ErrImportFinished means a cancel came after the import ended.
	ErrImportFinished = errors.New("the import of this upload has already finished")
	// ErrUserGone means the user does not exist or is being deleted.
	ErrUserGone = errors.New("user not found")
)

// OffsetError is a chunk that does not start where the upload stands:
// Expected is the offset to send next.
type OffsetError struct{ Expected int64 }

func (e *OffsetError) Error() string {
	return fmt.Sprintf("this upload expects the chunk starting at byte %d", e.Expected)
}

// Upload is one upload session.
type Upload struct {
	ID       uuid.UUID
	TenantID uuid.UUID
	UserID   uuid.UUID
	Source   string
	// Format is the format the client named (intake.Formats), "" to have it
	// recognized from the bytes.
	Format    string
	Size      int64
	SHA256    string
	ChunkSize int
	Received  int64
	Status    string
	CreatedAt time.Time
	ExpiresAt time.Time
	// ImportID is the import started by complete, if any.
	ImportID *uuid.UUID

	hashState []byte
}

// Store keeps uploads and their chunks.
type Store struct {
	Pool *pgxpool.Pool
	Raw  rawstore.Store
	// Vault seals the chunks to the user's key and opens them for the
	// import. Nil stores them as they are (an instance without a vault).
	Vault *vault.Vault
	// MaxBytes caps one upload (0 means DefaultMaxBytes).
	MaxBytes int64
	// ChunkSize is the chunk size of new uploads (0 means
	// DefaultChunkSize).
	ChunkSize int
	// TTL is how long an open upload lives after its last chunk (0 means
	// DefaultTTL).
	TTL time.Duration
}

func (s *Store) maxBytes() int64 {
	if s.MaxBytes > 0 {
		return s.MaxBytes
	}
	return DefaultMaxBytes
}

func (s *Store) chunkSize() int {
	if s.ChunkSize > 0 {
		return s.ChunkSize
	}
	return DefaultChunkSize
}

func (s *Store) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}
	return DefaultTTL
}

// MaxSize is the largest upload the store takes.
func (s *Store) MaxSize() int64 { return s.maxBytes() }

// prefix is where the chunks of one upload live in the raw store: outside
// raw/, so the ETL, the file scanner and retention never see them.
func prefix(tenant, user, id uuid.UUID) string {
	return fmt.Sprintf("uploads/%s/%s/%s/", tenant, user, id)
}

// UserPrefix is where every chunk of a user lives: the user's erasure
// deletes it.
func UserPrefix(tenant, user uuid.UUID) string {
	return fmt.Sprintf("uploads/%s/%s/", tenant, user)
}

const uploadCols = `u.id, u.tenant_id, u.user_id, u.source, coalesce(u.format, ''), u.size_bytes, u.sha256, u.chunk_size,
	u.received_bytes, u.status, u.created_at, u.expires_at, u.hash_state,
	(SELECT i.id FROM ohs_sync.imports i WHERE i.tenant_id = u.tenant_id AND i.user_id = u.user_id
		AND i.upload_id = u.id ORDER BY i.created_at DESC LIMIT 1)`

func scanUpload(row pgx.Row) (Upload, error) {
	var u Upload
	err := row.Scan(&u.ID, &u.TenantID, &u.UserID, &u.Source, &u.Format, &u.Size, &u.SHA256, &u.ChunkSize,
		&u.Received, &u.Status, &u.CreatedAt, &u.ExpiresAt, &u.hashState, &u.ImportID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Upload{}, ErrNotFound
	}
	return u, err
}

// Create opens an upload of size bytes hashing to sha256 (64 hex
// characters) for the user. The caller has checked the user may upload.
func (s *Store) Create(ctx context.Context, tenant, user uuid.UUID, source string, size int64, sum string) (Upload, error) {
	return s.CreateFormat(ctx, tenant, user, source, "", size, sum)
}

// CreateFormat is Create with the format of the file named (one of
// intake.Formats), or "" to recognize it from the bytes once complete. An
// empty source is SourceFile, or SourceAppleHealthExport for the
// apple_health format; the apple_health_export source takes the
// apple_health format only.
func (s *Store) CreateFormat(ctx context.Context, tenant, user uuid.UUID, source, format string, size int64, sum string) (Upload, error) {
	sum = strings.ToLower(strings.TrimSpace(sum))
	format = strings.TrimSpace(format)
	if source == "" {
		source = SourceFile
		if format == intake.FormatAppleHealth {
			source = SourceAppleHealthExport
		}
	}
	if source == SourceAppleHealthExport && format == "" {
		format = intake.FormatAppleHealth
	}
	switch {
	case !validSource(source):
		return Upload{}, fmt.Errorf("%w: source must be one of %s", ErrInvalid, strings.Join(Sources, ", "))
	case format != "" && !intake.ValidFormat(format):
		return Upload{}, fmt.Errorf("%w: format must be one of %s", ErrInvalid, strings.Join(intake.Formats, ", "))
	case source == SourceAppleHealthExport && format != intake.FormatAppleHealth:
		return Upload{}, fmt.Errorf("%w: the apple_health_export source takes the apple_health format only", ErrInvalid)
	case size <= 0:
		return Upload{}, fmt.Errorf("%w: size must be a positive number of bytes", ErrInvalid)
	case size > s.maxBytes():
		return Upload{}, ErrTooLarge
	case !validSHA256(sum):
		return Upload{}, fmt.Errorf("%w: sha256 must be 64 hexadecimal characters", ErrInvalid)
	}
	state, err := sha256.New().(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return Upload{}, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Upload{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// The user row, locked: two creates of one user take turns, and a
	// deletion cannot start meanwhile.
	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM ohs_core.end_users WHERE tenant_id = $1 AND id = $2 FOR UPDATE`,
		tenant, user).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != "active") {
		return Upload{}, ErrUserGone
	}
	if err != nil {
		return Upload{}, fmt.Errorf("lock user: %w", err)
	}
	var busy bool
	err = tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM ohs_sync.uploads WHERE tenant_id = $1 AND user_id = $2 AND status = 'open')
		OR EXISTS (SELECT 1 FROM ohs_sync.imports WHERE tenant_id = $1 AND user_id = $2 AND state IN ('queued', 'running'))`,
		tenant, user).Scan(&busy)
	if err != nil {
		return Upload{}, fmt.Errorf("check uploads in progress: %w", err)
	}
	if busy {
		return Upload{}, ErrBusy
	}
	u, err := scanUpload(tx.QueryRow(ctx, `
		WITH u AS (
			INSERT INTO ohs_sync.uploads (tenant_id, user_id, source, format, size_bytes, sha256, chunk_size, hash_state, expires_at)
			VALUES ($1, $2, $3, nullif($9, ''), $4, $5, $6, $7, now() + $8 * interval '1 second')
			RETURNING *)
		SELECT `+uploadCols+` FROM u`,
		tenant, user, source, size, sum, s.chunkSize(), state, int64(s.ttl()/time.Second), format))
	if isUniqueViolation(err) {
		return Upload{}, ErrBusy
	}
	if err != nil {
		return Upload{}, fmt.Errorf("insert upload: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Upload{}, fmt.Errorf("commit: %w", err)
	}
	return u, nil
}

// Get returns an upload of the tenant; with user set, only one of that
// user (another user's is ErrNotFound). An open upload past its expiry is
// reported expired.
func (s *Store) Get(ctx context.Context, tenant uuid.UUID, user *uuid.UUID, id uuid.UUID) (Upload, error) {
	u, err := scanUpload(s.Pool.QueryRow(ctx, `SELECT `+uploadCols+` FROM ohs_sync.uploads u
		WHERE u.tenant_id = $1 AND ($2::uuid IS NULL OR u.user_id = $2) AND u.id = $3`, tenant, user, id))
	if err != nil {
		return Upload{}, err
	}
	if u.Status == StatusOpen && !u.ExpiresAt.After(time.Now()) {
		u.Status = StatusExpired
	}
	return u, nil
}

// ChunkSpan returns the range the chunk starting at start must cover:
// every chunk is ChunkSize bytes but the last.
func (u Upload) ChunkSpan(start int64) (length int64, ok bool) {
	if start < 0 || start >= u.Size || start%int64(u.ChunkSize) != 0 {
		return 0, false
	}
	return min(int64(u.ChunkSize), u.Size-start), true
}

// PutChunk stores the chunk of u starting at start. The chunk must start at
// a multiple of the chunk size and hold exactly ChunkSpan bytes (checked
// by the caller, who read them). A chunk already received with the same
// bytes is accepted again (a retry); with other bytes it is
// ErrChunkMismatch. A chunk past the received offset is an *OffsetError.
func (s *Store) PutChunk(ctx context.Context, u Upload, start int64, data []byte) (Upload, error) {
	if u.Status != StatusOpen {
		return u, ErrClosed
	}
	if n, ok := u.ChunkSpan(start); !ok || n != int64(len(data)) {
		return u, fmt.Errorf("%w: a chunk starts at a multiple of %d and holds %d bytes, or the rest of the file for the last one",
			ErrInvalid, u.ChunkSize, u.ChunkSize)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	idx := int(start / int64(u.ChunkSize))
	switch {
	case start < u.Received:
		return s.sameChunk(ctx, u, idx, digest)
	case start > u.Received:
		return u, &OffsetError{Expected: u.Received}
	}

	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(u.hashState); err != nil {
		return u, fmt.Errorf("upload %s: hash state: %w", u.ID, err)
	}
	h.Write(data)
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return u, err
	}
	stored, err := s.seal(ctx, u, data)
	if err != nil {
		return u, err
	}
	// A fresh name per attempt: the raw store is write once, and an attempt
	// whose registration failed leaves an object no row names, removed with
	// the upload's prefix.
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return u, err
	}
	key := fmt.Sprintf("%s%06d-%s", prefix(u.TenantID, u.UserID, u.ID), idx, hex.EncodeToString(nonce[:]))
	if err := s.Raw.Put(ctx, key, bytes.NewReader(stored)); err != nil {
		return u, fmt.Errorf("put chunk: %w", err)
	}
	accepted, err := s.register(ctx, u, start, idx, key, len(data), digest, state)
	if err != nil || !accepted {
		if derr := s.Raw.DeletePrefix(context.WithoutCancel(ctx), key); derr != nil {
			slog.WarnContext(ctx, "uploads: could not remove a chunk not registered",
				"tenant_id", u.TenantID, "user_id", u.UserID, "upload_id", u.ID, "error", derr)
		}
	}
	if err != nil {
		return u, err
	}
	if !accepted {
		// A concurrent request moved the upload first, or closed it.
		cur, err := s.Get(ctx, u.TenantID, &u.UserID, u.ID)
		if err != nil {
			return u, err
		}
		if cur.Status != StatusOpen {
			return cur, ErrClosed
		}
		if start < cur.Received {
			return s.sameChunk(ctx, cur, idx, digest)
		}
		return cur, &OffsetError{Expected: cur.Received}
	}
	return s.Get(ctx, u.TenantID, &u.UserID, u.ID)
}

// register records a chunk written under key and moves the upload on, in
// one transaction. It reports false when the upload was not where start
// says (another request moved it) or is no longer open.
func (s *Store) register(ctx context.Context, u Upload, start int64, idx int, key string, size int, digest string, state []byte) (bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	tag, err := tx.Exec(ctx, `
		UPDATE ohs_sync.uploads
		SET received_bytes = received_bytes + $5, hash_state = $6, updated_at = now(),
			expires_at = now() + $7 * interval '1 second'
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND status = 'open' AND received_bytes = $4
			AND expires_at > now()`,
		u.TenantID, u.UserID, u.ID, start, size, state, int64(s.ttl()/time.Second))
	if err != nil {
		return false, fmt.Errorf("move upload: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ohs_sync.upload_chunks (upload_id, tenant_id, user_id, idx, key, size_bytes, sha256)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, u.ID, u.TenantID, u.UserID, idx, key, size, digest); err != nil {
		return false, fmt.Errorf("insert chunk: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// sameChunk answers a chunk sent again: accepted when its bytes are those
// already received.
func (s *Store) sameChunk(ctx context.Context, u Upload, idx int, digest string) (Upload, error) {
	var got string
	err := s.Pool.QueryRow(ctx, `SELECT sha256 FROM ohs_sync.upload_chunks
		WHERE tenant_id = $1 AND user_id = $2 AND upload_id = $3 AND idx = $4`,
		u.TenantID, u.UserID, u.ID, idx).Scan(&got)
	if err != nil {
		return u, fmt.Errorf("look up chunk: %w", err)
	}
	if got != digest {
		return u, ErrChunkMismatch
	}
	return u, nil
}

// seal returns the bytes a chunk is stored as: sealed to the user's public
// key with a vault, as they are without one.
func (s *Store) seal(ctx context.Context, u Upload, data []byte) ([]byte, error) {
	if s.Vault == nil {
		return data, nil
	}
	pub, version, err := s.Vault.PublicKey(ctx, s.Pool, u.TenantID, u.UserID)
	if errors.Is(err, vault.ErrNoKeys) {
		return nil, ErrUserGone
	}
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.Grow(len(data) + len(data)/256 + 4096)
	if err := vault.SealObject(&out, pub, version, vault.RawDigest(pub, data), bytes.NewReader(data)); err != nil {
		return nil, fmt.Errorf("seal chunk: %w", err)
	}
	return out.Bytes(), nil
}

// Import is one import job.
type Import struct {
	ID       uuid.UUID
	TenantID uuid.UUID
	UserID   uuid.UUID
	UploadID uuid.UUID
	Source   string
	// Format is the format read: named by the upload, else recognized
	// ("" until the import has looked).
	Format         string
	State          string
	Batch          *string
	RecordsRead    int64
	Lines          int64
	PartsStored    int
	PartsDuplicate int
	LinesByType    map[string]int
	SkippedByType  map[string]int
	InvalidByType  map[string]int
	BytesTotal     int64
	BytesRead      int64
	ErrorCode      *string
	CreatedAt      time.Time
	StartedAt      *time.Time
	FinishedAt     *time.Time
}

// Import states.
const (
	StateQueued  = "queued"
	StateRunning = "running"
	StateDone    = "done"
	StateFailed  = "failed"
)

// Progress is the share of the export read, from 0 to 1 (1 once done).
func (i Import) Progress() float64 {
	switch {
	case i.State == StateDone:
		return 1
	case i.BytesTotal <= 0:
		return 0
	}
	return min(float64(i.BytesRead)/float64(i.BytesTotal), 0.999)
}

const importCols = `id, tenant_id, user_id, upload_id, source, coalesce(format, ''), state, batch, records_read, lines,
	parts_stored, parts_duplicate, lines_by_type, skipped_by_type, invalid_by_type, bytes_total, bytes_read,
	error_code, created_at, started_at, finished_at`

func scanImport(row pgx.Row) (Import, error) {
	var i Import
	err := row.Scan(&i.ID, &i.TenantID, &i.UserID, &i.UploadID, &i.Source, &i.Format, &i.State, &i.Batch, &i.RecordsRead,
		&i.Lines, &i.PartsStored, &i.PartsDuplicate, &i.LinesByType, &i.SkippedByType, &i.InvalidByType,
		&i.BytesTotal, &i.BytesRead, &i.ErrorCode, &i.CreatedAt, &i.StartedAt, &i.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Import{}, ErrNotFound
	}
	return i, err
}

// GetImport returns an import of the tenant; with user set, only one of
// that user.
func (s *Store) GetImport(ctx context.Context, tenant uuid.UUID, user *uuid.UUID, id uuid.UUID) (Import, error) {
	return scanImport(s.Pool.QueryRow(ctx, `SELECT `+importCols+` FROM ohs_sync.imports
		WHERE tenant_id = $1 AND ($2::uuid IS NULL OR user_id = $2) AND id = $3`, tenant, user, id))
}

// Complete checks that every byte of u arrived and hashes to the declared
// SHA-256, and queues its import. Completing an upload already completed
// returns its import again. A hash that does not match rejects the upload
// (ErrHashMismatch) and deletes its chunks.
func (s *Store) Complete(ctx context.Context, u Upload) (Import, error) {
	if u.Status == StatusCompleted && u.ImportID != nil {
		return s.GetImport(ctx, u.TenantID, &u.UserID, *u.ImportID)
	}
	if u.Status != StatusOpen {
		return Import{}, ErrClosed
	}
	if u.Received != u.Size {
		return Import{}, ErrIncomplete
	}
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(u.hashState); err != nil {
		return Import{}, fmt.Errorf("upload %s: hash state: %w", u.ID, err)
	}
	if hex.EncodeToString(h.Sum(nil)) != u.SHA256 {
		tag, err := s.Pool.Exec(ctx, `UPDATE ohs_sync.uploads SET status = 'rejected', updated_at = now()
			WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND status = 'open'`, u.TenantID, u.UserID, u.ID)
		if err != nil {
			return Import{}, fmt.Errorf("reject upload: %w", err)
		}
		if tag.RowsAffected() > 0 {
			s.dropChunks(ctx, u.TenantID, u.UserID, u.ID)
		}
		return Import{}, ErrHashMismatch
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Import{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	tag, err := tx.Exec(ctx, `UPDATE ohs_sync.uploads SET status = 'completed', updated_at = now()
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND status = 'open' AND received_bytes = size_bytes`,
		u.TenantID, u.UserID, u.ID)
	if err != nil {
		return Import{}, fmt.Errorf("complete upload: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// A concurrent complete or cancel went first.
		_ = tx.Rollback(ctx)
		cur, err := s.Get(ctx, u.TenantID, &u.UserID, u.ID)
		if err != nil {
			return Import{}, err
		}
		if cur.Status == StatusCompleted && cur.ImportID != nil {
			return s.GetImport(ctx, u.TenantID, &u.UserID, *cur.ImportID)
		}
		return Import{}, ErrClosed
	}
	imp, err := scanImport(tx.QueryRow(ctx, `INSERT INTO ohs_sync.imports (tenant_id, user_id, upload_id, source, format)
		VALUES ($1, $2, $3, $4, nullif($5, '')) RETURNING `+importCols, u.TenantID, u.UserID, u.ID, u.Source, u.Format))
	if err != nil {
		return Import{}, fmt.Errorf("insert import: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Import{}, fmt.Errorf("commit: %w", err)
	}
	return imp, nil
}

// Cancel closes an upload and deletes its chunks. An open upload is
// cancelled; one completed whose import has not finished has its import
// failed with ErrorCancelled (a running import stops at its next
// heartbeat). Cancelling an upload already closed is a no-op;
// cancelling one whose import finished is ErrImportFinished.
func (s *Store) Cancel(ctx context.Context, u Upload) error {
	switch u.Status {
	case StatusOpen, StatusExpired:
		if _, err := s.Pool.Exec(ctx, `UPDATE ohs_sync.uploads SET status = 'cancelled', updated_at = now()
			WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND status = 'open'`, u.TenantID, u.UserID, u.ID); err != nil {
			return fmt.Errorf("cancel upload: %w", err)
		}
	case StatusCompleted:
		tag, err := s.Pool.Exec(ctx, `UPDATE ohs_sync.imports
			SET state = 'failed', error_code = $4, finished_at = now()
			WHERE tenant_id = $1 AND user_id = $2 AND upload_id = $3 AND state IN ('queued', 'running')`,
			u.TenantID, u.UserID, u.ID, ErrorCancelled)
		if err != nil {
			return fmt.Errorf("cancel import: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrImportFinished
		}
	}
	s.dropChunks(ctx, u.TenantID, u.UserID, u.ID)
	return nil
}

// dropChunks deletes the chunks of an upload, objects then rows. A failure
// is logged and left to the sweep, which retries any upload that is done
// with and still has chunk rows.
func (s *Store) dropChunks(ctx context.Context, tenant, user, id uuid.UUID) {
	ctx = context.WithoutCancel(ctx)
	if err := s.Raw.DeletePrefix(ctx, prefix(tenant, user, id)); err != nil {
		slog.WarnContext(ctx, "uploads: could not delete the chunks of an upload, the sweep retries",
			"tenant_id", tenant, "user_id", user, "upload_id", id, "error", err)
		return
	}
	if _, err := s.Pool.Exec(ctx, `DELETE FROM ohs_sync.upload_chunks
		WHERE tenant_id = $1 AND user_id = $2 AND upload_id = $3`, tenant, user, id); err != nil {
		slog.WarnContext(ctx, "uploads: could not delete the chunk rows of an upload, the sweep retries",
			"tenant_id", tenant, "user_id", user, "upload_id", id, "error", err)
	}
}

// chunkRef is one chunk as the import reads it.
type chunkRef struct {
	idx    int
	key    string
	size   int
	sha256 string
}

func (s *Store) chunks(ctx context.Context, tenant, user, id uuid.UUID) ([]chunkRef, error) {
	rows, err := s.Pool.Query(ctx, `SELECT idx, key, size_bytes, sha256 FROM ohs_sync.upload_chunks
		WHERE tenant_id = $1 AND user_id = $2 AND upload_id = $3 ORDER BY idx`, tenant, user, id)
	if err != nil {
		return nil, fmt.Errorf("list chunks: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (chunkRef, error) {
		var c chunkRef
		err := r.Scan(&c.idx, &c.key, &c.size, &c.sha256)
		return c, err
	})
}

// openChunk reads one chunk back, opened with the user's keys when sealed,
// and checks it is the chunk received.
func (s *Store) openChunk(ctx context.Context, keys *vault.UserVault, c chunkRef) ([]byte, error) {
	rc, err := s.Raw.Get(ctx, c.key)
	if err != nil {
		return nil, fmt.Errorf("read chunk %d: %w", c.idx, err)
	}
	defer rc.Close()
	br := bufio.NewReader(rc)
	_, sealed, err := vault.ReadObjectHeader(br)
	if err != nil {
		return nil, fmt.Errorf("read chunk %d: %w", c.idx, err)
	}
	var body io.Reader = br
	if sealed {
		if keys == nil {
			return nil, fmt.Errorf("chunk %d is sealed and no keys are at hand", c.idx)
		}
		if _, body, err = vault.OpenObject(br, keys.Keys); err != nil {
			return nil, fmt.Errorf("open chunk %d: %w", c.idx, err)
		}
	}
	data := make([]byte, 0, c.size)
	buf := bytes.NewBuffer(data)
	if _, err := io.Copy(buf, io.LimitReader(body, int64(c.size)+1)); err != nil {
		return nil, fmt.Errorf("read chunk %d: %w", c.idx, err)
	}
	sum := sha256.Sum256(buf.Bytes())
	if buf.Len() != c.size || hex.EncodeToString(sum[:]) != c.sha256 {
		return nil, fmt.Errorf("chunk %d: %w", c.idx, errCorruptChunk)
	}
	return buf.Bytes(), nil
}

var errCorruptChunk = errors.New("the stored chunk is not the chunk received")

func validSource(s string) bool {
	for _, v := range Sources {
		if s == v {
			return true
		}
	}
	return false
}

func validSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}
