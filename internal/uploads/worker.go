// SPDX-License-Identifier: AGPL-3.0-only

package uploads

import (
	"archive/zip"
	"compress/flate"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/connectors/applehealth/export"
	"github.com/soma-intelligence/open-health-sync/internal/collect"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/intake"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// The error codes of a failed import (Import.ErrorCode). The API serves
// them with ErrorMessages; a client shows the message, or its own text for
// the code.
const (
	ErrorNotAZip          = "not_a_zip"
	ErrorNoExportXML      = "no_export_xml"
	ErrorUnreadableExport = "unreadable_export"
	ErrorProviderOff      = "provider_off"
	ErrorUserDeleted      = "user_deleted"
	ErrorProviderErasing  = "provider_erasing"
	ErrorBatchConflict    = "batch_conflict"
	ErrorCancelled        = "cancelled"
	ErrorInternal         = "internal_error"
)

// ErrorMessages are the human messages of the error codes.
var ErrorMessages = map[string]string{
	ErrorNotAZip:          "The file is not a zip archive. Upload the export.zip the Health app made.",
	ErrorNoExportXML:      "The archive holds no export.xml. In the Health app, tap your picture, then Export All Health Data, and upload that file.",
	ErrorUnreadableExport: "The export is damaged and could not be read to the end. Export it again from the Health app and upload the new file.",
	ErrorProviderOff:      "Apple Health is turned off for this account.",
	ErrorUserDeleted:      "This user was deleted during the import.",
	ErrorProviderErasing:  "This user's Apple Health data is being deleted. Import again once the deletion is done.",
	ErrorBatchConflict:    "Part of this export was already stored with other content. Export again from the Health app and upload the new file.",
	ErrorCancelled:        "The import was cancelled.",
	ErrorInternal:         "The import failed on the server. Try again later; the data already stored is kept and not duplicated.",
}

// Worker defaults.
const (
	DefaultPoll        = 2 * time.Second
	DefaultHeartbeat   = 5 * time.Second
	DefaultStale       = 2 * time.Minute
	DefaultMaxAttempts = 3
	DefaultSweepEvery  = 5 * time.Minute
	// DefaultRetention is how long a finished import and a closed upload
	// stay readable.
	DefaultRetention = 30 * 24 * time.Hour
)

// Worker runs the queued imports, one at a time per worker, and sweeps
// expired uploads. Several processes may run one: an import is claimed with
// SKIP LOCKED and a running one whose heartbeat stopped is taken over.
type Worker struct {
	Store *Store
	// Device is the Apple Health connector: every part is checked and
	// stored as one of its uploads.
	Device connector.DeviceConnector
	// Allowed reports whether a tenant may upload to a provider (nil:
	// every tenant).
	Allowed func(tenant uuid.UUID, slug string) bool
	// MaxDecompressedBytes is the cap of the upload route
	// (collect.UploadDeps.MaxDecompressedBytes).
	MaxDecompressedBytes int64
	// Connectors are the device connectors the parts of a file other than
	// an Apple Health export are stored as, by slug: file_import,
	// activity_files and health_connect. A part for a connector missing here
	// fails the import with provider_off.
	Connectors map[string]connector.DeviceConnector
	// Limits bound the archives an import reads (zero: the defaults).
	Limits intake.Limits

	Poll, Heartbeat, Stale, SweepEvery, Retention time.Duration
	MaxAttempts                                   int
	// RetryAfter is the wait before attempt n+1 of an import that failed
	// on something passing (default n times 30 seconds).
	RetryAfter func(n int) time.Duration
}

func (w *Worker) defaults() {
	if w.Poll <= 0 {
		w.Poll = DefaultPoll
	}
	if w.Heartbeat <= 0 {
		w.Heartbeat = DefaultHeartbeat
	}
	if w.Stale <= 0 {
		w.Stale = DefaultStale
	}
	if w.SweepEvery <= 0 {
		w.SweepEvery = DefaultSweepEvery
	}
	if w.Retention <= 0 {
		w.Retention = DefaultRetention
	}
	if w.MaxAttempts <= 0 {
		w.MaxAttempts = DefaultMaxAttempts
	}
	if w.RetryAfter == nil {
		w.RetryAfter = func(n int) time.Duration { return time.Duration(n) * 30 * time.Second }
	}
}

// Run claims and runs imports until ctx ends. A database outage is logged
// and waited out, never returned: the other roles of the process go on.
func (w *Worker) Run(ctx context.Context) error {
	w.defaults()
	var lastSweep time.Time
	for {
		if time.Since(lastSweep) >= w.SweepEvery {
			if err := w.Sweep(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "uploads: sweep failed", "error", err)
			}
			lastSweep = time.Now()
		}
		ran, err := w.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "uploads: claiming an import failed", "error", err)
		}
		if ran && err == nil {
			continue
		}
		t := time.NewTimer(w.Poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// job is one claimed import.
type job struct {
	id, tenant, user, upload uuid.UUID
	attempts                 int
}

// RunOnce claims one import and runs it. It reports whether there was one.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	w.defaults()
	var j job
	err := w.Store.Pool.QueryRow(ctx, `
		UPDATE ohs_sync.imports i
		SET state = 'running', attempts = i.attempts + 1, heartbeat_at = now(),
			started_at = coalesce(i.started_at, now())
		WHERE i.id = (
			SELECT id FROM ohs_sync.imports
			WHERE (state = 'queued' AND not_before <= now())
				OR (state = 'running' AND heartbeat_at < now() - $1 * interval '1 millisecond')
			ORDER BY created_at
			LIMIT 1
			FOR UPDATE SKIP LOCKED)
		RETURNING i.id, i.tenant_id, i.user_id, i.upload_id, i.attempts`, w.Stale.Milliseconds()).
		Scan(&j.id, &j.tenant, &j.user, &j.upload, &j.attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim import: %w", err)
	}
	w.run(ctx, j)
	return true, nil
}

// errStopped means the import is no longer running (it was cancelled).
var errStopped = errors.New("uploads: the import was stopped")

// progress is the running totals of one import.
type progress struct {
	mu      sync.Mutex
	records int
	lines   int
	parts   int
	dups    int
	byType  map[string]int
}

func (w *Worker) run(ctx context.Context, j job) {
	start := time.Now()
	log := slog.With("import_id", j.id, "tenant_id", j.tenant, "user_id", j.user, "upload_id", j.upload, "attempt", j.attempts)
	p := &progress{byType: map[string]int{}}
	stats, cr, err := w.convert(ctx, j, p)
	switch {
	case err == nil:
		w.finish(ctx, j, StateDone, "", p, stats)
		w.Store.dropChunks(ctx, j.tenant, j.user, j.upload)
		log.InfoContext(ctx, "uploads: import done", "parts", p.parts, "duplicates", p.dups,
			"lines", p.lines, "duration_ms", time.Since(start).Milliseconds())
		return
	case errors.Is(err, errStopped):
		log.InfoContext(ctx, "uploads: import stopped, it was cancelled")
		w.Store.dropChunks(ctx, j.tenant, j.user, j.upload)
		return
	case ctx.Err() != nil:
		// Shutting down: the import goes back to the queue, this attempt
		// not counted.
		if _, uerr := w.Store.Pool.Exec(context.WithoutCancel(ctx), `UPDATE ohs_sync.imports
			SET state = 'queued', attempts = greatest(attempts - 1, 0), not_before = now()
			WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND state = 'running'`, j.tenant, j.user, j.id); uerr != nil {
			log.WarnContext(ctx, "uploads: could not requeue an import cut short, it is taken over once stale", "error", uerr)
		}
		return
	}
	code := classify(err, cr)
	if code == "" && j.attempts < w.MaxAttempts {
		wait := w.RetryAfter(j.attempts)
		log.WarnContext(ctx, "uploads: import failed, retrying", "error", err, "retry_in_ms", wait.Milliseconds())
		if _, uerr := w.Store.Pool.Exec(ctx, `UPDATE ohs_sync.imports
			SET state = 'queued', not_before = now() + $4 * interval '1 millisecond'
			WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND state = 'running'`,
			j.tenant, j.user, j.id, wait.Milliseconds()); uerr != nil {
			log.WarnContext(ctx, "uploads: could not requeue a failed import, it is taken over once stale", "error", uerr)
		}
		return
	}
	if code == "" {
		code = ErrorInternal
		log.ErrorContext(ctx, "uploads: import failed for good", "error", err, "error_code", code)
	} else {
		log.InfoContext(ctx, "uploads: import failed", "error_code", code)
	}
	w.finish(ctx, j, StateFailed, code, p, stats)
	w.Store.dropChunks(ctx, j.tenant, j.user, j.upload)
}

// classify returns the error code of an import that cannot succeed by
// trying again, or "" for a failure worth another attempt (storage, the
// database, the key provider).
func classify(err error, cr *chunkReader) string {
	if cr != nil {
		if f := cr.failure(); f != nil {
			if errors.Is(f, errCorruptChunk) || errors.Is(f, errMissingChunk) {
				return ErrorInternal
			}
			if errors.Is(f, vault.ErrNoKeys) {
				return ErrorUserDeleted
			}
			return ""
		}
	}
	var syntax *xml.SyntaxError
	var corrupt flate.CorruptInputError
	switch {
	case errors.Is(err, collect.ErrProviderOff):
		return ErrorProviderOff
	case errors.Is(err, collect.ErrUserGone), errors.Is(err, ErrUserGone), errors.Is(err, vault.ErrNoKeys):
		return ErrorUserDeleted
	case errors.Is(err, collect.ErrErasing):
		return ErrorProviderErasing
	case errors.Is(err, collect.ErrKeyTaken):
		return ErrorBatchConflict
	case errors.Is(err, export.ErrNoExportXML):
		return ErrorNoExportXML
	case errors.Is(err, errNotZip):
		return ErrorNotAZip
	case intake.CodeOf(err) != "":
		return intake.CodeOf(err)
	case errors.As(err, &syntax), errors.As(err, &corrupt), errors.Is(err, zip.ErrChecksum),
		errors.Is(err, zip.ErrFormat), errors.Is(err, zip.ErrAlgorithm):
		return ErrorUnreadableExport
	}
	return ""
}

var errNotZip = errors.New("uploads: not a zip archive")

// convert reads the upload and stores its parts: an Apple Health export
// through connectors/applehealth/export, any other format through
// internal/intake.
func (w *Worker) convert(ctx context.Context, j job, p *progress) (export.Stats, *chunkReader, error) {
	u, err := w.Store.Get(ctx, j.tenant, &j.user, j.upload)
	if errors.Is(err, ErrNotFound) {
		return export.Stats{}, nil, ErrUserGone
	}
	if err != nil {
		return export.Stats{}, nil, err
	}
	if err := w.checkActive(ctx, j); err != nil {
		return export.Stats{}, nil, err
	}
	chunks, err := w.Store.chunks(ctx, j.tenant, j.user, j.upload)
	if err != nil {
		return export.Stats{}, nil, err
	}
	var keys *vault.UserVault
	if w.Store.Vault != nil {
		if keys, err = w.Store.Vault.ForUser(ctx, j.tenant, j.user); err != nil {
			return export.Stats{}, nil, err
		}
	}
	cr := newChunkReader(ctx, chunks, int64(u.ChunkSize), u.Size, func(ctx context.Context, c chunkRef) ([]byte, error) {
		return w.Store.openChunk(ctx, keys, c)
	})
	kind, err := w.kindOf(u, cr)
	if err != nil {
		return export.Stats{}, cr, err
	}
	if _, err := w.Store.Pool.Exec(ctx, `UPDATE ohs_sync.imports SET format = $4
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3`, j.tenant, j.user, j.id, kind.Format); err != nil {
		return export.Stats{}, cr, fmt.Errorf("record import format: %w", err)
	}
	if kind.Format != intake.FormatAppleHealth {
		stats, err := w.convertFile(ctx, j, p, u, cr, kind.Format)
		return stats, cr, err
	}
	var e *export.Export
	if kind.Zip {
		zr, err := zip.NewReader(cr, u.Size)
		if err != nil {
			if cr.failure() != nil {
				return export.Stats{}, cr, err
			}
			return export.Stats{}, cr, fmt.Errorf("%w: %w", errNotZip, err)
		}
		if err := w.Limits.CheckZip(zr); err != nil {
			return export.Stats{}, cr, err
		}
		if e, err = export.NewReader(cr, u.Size); err != nil {
			if errors.Is(err, export.ErrNoExportXML) || cr.failure() != nil {
				return export.Stats{}, cr, err
			}
			return export.Stats{}, cr, fmt.Errorf("%w: %w", errNotZip, err)
		}
	} else {
		e = export.NewXMLReader(cr, u.Size)
	}
	stats, err := w.convertApple(ctx, j, p, e)
	return stats, cr, err
}

// kindOf is the format of an upload: the one it names, checked against the
// bytes for an Apple Health export (a zip or an export.xml), else the one
// the bytes show. An Apple Health upload that is neither is errNotZip, as
// before other formats were taken.
func (w *Worker) kindOf(u Upload, cr *chunkReader) (intake.Kind, error) {
	k, err := intake.Detect(cr, u.Size, w.Limits)
	if cr.failure() != nil {
		return intake.Kind{}, cr.failure()
	}
	switch u.Format {
	case "":
		return k, err
	case intake.FormatAppleHealth:
		code := intake.CodeOf(err)
		switch {
		case err == nil && k.Format == intake.FormatAppleHealth:
			return k, nil
		case code == intake.CodeArchiveTooLarge || code == intake.CodeUnsafePath:
			return intake.Kind{}, err
		case err != nil && code == "":
			return intake.Kind{}, err
		case k.Zip || isZipHead(cr):
			// A zip without export.xml: the export package names it.
			return intake.Kind{Format: intake.FormatAppleHealth, Zip: true}, nil
		}
		return intake.Kind{}, errNotZip
	}
	return intake.Kind{Format: u.Format, Zip: k.Zip}, nil
}

func isZipHead(r io.ReaderAt) bool {
	b := make([]byte, 4)
	n, _ := r.ReadAt(b, 0)
	return n == 4 && string(b) == "PK\x03\x04"
}

// convertApple converts an opened Apple Health export.
func (w *Worker) convertApple(ctx context.Context, j job, p *progress, e *export.Export) (export.Stats, error) {
	defer e.Close()
	date, err := e.ExportDate()
	if err != nil {
		return export.Stats{}, err
	}
	xmlSize, err := e.XMLSize()
	if err != nil {
		return export.Stats{}, err
	}
	// The batch of `ohs import apple-health` with default options: the CLI
	// and the browser import the same export as the same parts.
	opts := export.Options{}
	batch := export.BatchID(date, xmlSize, opts)
	if err := w.start(ctx, j, batch, xmlSize); err != nil {
		return export.Stats{}, err
	}

	deps := collect.UploadDeps{Pool: w.Store.Pool, Raw: w.Store.Raw, Device: w.Device, Allowed: w.Allowed,
		MaxDecompressedBytes: w.MaxDecompressedBytes, Vault: w.Store.Vault}
	var stats export.Stats
	err = w.withHeartbeat(ctx, j, p, e.XMLRead, func(cctx context.Context) error {
		var err error
		stats, err = export.Convert(cctx, e, opts, func(part export.Part) error {
			body, err := export.GzipPart(part)
			if err != nil {
				return err
			}
			day, err := time.Parse(time.DateOnly, part.Day)
			if err != nil {
				return fmt.Errorf("part %d: day: %w", part.Number, err)
			}
			b, n := export.PartAddress(batch, part.Number)
			resp, err := collect.StorePart(cctx, deps, collect.Part{Tenant: j.tenant, User: j.user, Type: part.Type,
				Day: day, Batch: b, Part: n, Body: body})
			if err != nil {
				return err
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			p.parts++
			if resp.Duplicate {
				p.dups++
			}
			p.lines += part.Lines
			p.byType[part.Type] += part.Lines
			p.records = max(p.records, part.RecordsRead)
			return nil
		})
		return err
	})
	return stats, err
}

// start writes the batch and the size of an import that begins, and resets
// its counts (a retry starts over). errStopped means it was cancelled.
func (w *Worker) start(ctx context.Context, j job, batch string, total int64) error {
	tag, err := w.Store.Pool.Exec(ctx, `UPDATE ohs_sync.imports
		SET batch = $4, bytes_total = $5, bytes_read = 0, records_read = 0, lines = 0, parts_stored = 0,
			parts_duplicate = 0, lines_by_type = '{}', heartbeat_at = now()
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND state = 'running'`,
		j.tenant, j.user, j.id, batch, total)
	if err != nil {
		return fmt.Errorf("start import: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errStopped
	}
	return nil
}

// withHeartbeat runs fn while a heartbeat writes the running totals; read
// reports the bytes read so far. A cancelled import stops fn and returns
// errStopped.
func (w *Worker) withHeartbeat(ctx context.Context, j job, p *progress, read func() int64,
	fn func(context.Context) error) error {
	// The heartbeat runs on its own clock: a stretch of the file with no
	// part to store (types the server does not keep) must not look stale.
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stopped atomic.Bool
	beats := make(chan struct{})
	go func() {
		defer close(beats)
		t := time.NewTicker(w.Heartbeat)
		defer t.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case <-t.C:
			}
			err := w.beat(cctx, j, p, read())
			switch {
			case errors.Is(err, errStopped):
				stopped.Store(true)
				cancel()
				return
			case err != nil && cctx.Err() == nil:
				slog.WarnContext(ctx, "uploads: import heartbeat failed", "import_id", j.id, "error", err)
			}
		}
	}()
	err := fn(cctx)
	cancel()
	<-beats
	if stopped.Load() {
		return errStopped
	}
	return err
}

func (w *Worker) checkActive(ctx context.Context, j job) error {
	var status string
	err := w.Store.Pool.QueryRow(ctx, `SELECT status FROM ohs_core.end_users WHERE tenant_id = $1 AND id = $2`,
		j.tenant, j.user).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != "active") {
		return ErrUserGone
	}
	return err
}

// beat writes the running totals and the heartbeat. It returns errStopped
// once the import is no longer running.
func (w *Worker) beat(ctx context.Context, j job, p *progress, read int64) error {
	p.mu.Lock()
	records, lines, parts, dups, byType := p.records, p.lines, p.parts, p.dups, clone(p.byType)
	p.mu.Unlock()
	tag, err := w.Store.Pool.Exec(ctx, `UPDATE ohs_sync.imports
		SET records_read = $4, lines = $5, parts_stored = $6, parts_duplicate = $7, lines_by_type = $8,
			bytes_read = $9, heartbeat_at = now()
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND state = 'running'`,
		j.tenant, j.user, j.id, records, lines, parts, dups, byType, read)
	if err != nil {
		return fmt.Errorf("import heartbeat: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errStopped
	}
	return nil
}

// finish writes the end of an import. A row no longer running (cancelled
// meanwhile) is left as it is.
func (w *Worker) finish(ctx context.Context, j job, state, code string, p *progress, stats export.Stats) {
	ctx = context.WithoutCancel(ctx)
	var errCode *string
	if code != "" {
		errCode = &code
	}
	p.mu.Lock()
	records := max(p.records, stats.Records)
	lines, parts, dups, byType := p.lines, p.parts, p.dups, clone(p.byType)
	p.mu.Unlock()
	skipped, invalid := stats.Skipped, stats.Invalid
	if skipped == nil {
		skipped = map[string]int{}
	}
	if invalid == nil {
		invalid = map[string]int{}
	}
	_, err := w.Store.Pool.Exec(ctx, `UPDATE ohs_sync.imports
		SET state = $4, error_code = $5, records_read = $6, lines = $7, parts_stored = $8, parts_duplicate = $9,
			lines_by_type = $10, skipped_by_type = $11, invalid_by_type = $12,
			bytes_read = CASE WHEN $4 = 'done' THEN bytes_total ELSE bytes_read END,
			finished_at = now(), heartbeat_at = now()
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND state = 'running'`,
		j.tenant, j.user, j.id, state, errCode, records, lines, parts, dups, byType, skipped, invalid)
	if err != nil {
		slog.ErrorContext(ctx, "uploads: could not record the end of an import, it is taken over once stale",
			"import_id", j.id, "tenant_id", j.tenant, "user_id", j.user, "error", err)
	}
}

func clone(m map[string]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Sweep expires the open uploads past their expiry, deletes the chunks of
// every upload done with (cancelled, expired, rejected, or imported), and
// removes the uploads and finished imports older than Retention.
func (w *Worker) Sweep(ctx context.Context) error {
	w.defaults()
	if _, err := w.Store.Pool.Exec(ctx, `UPDATE ohs_sync.uploads SET status = 'expired', updated_at = now()
		WHERE status = 'open' AND expires_at <= now()`); err != nil {
		return fmt.Errorf("expire uploads: %w", err)
	}
	rows, err := w.Store.Pool.Query(ctx, `
		SELECT DISTINCT u.tenant_id, u.user_id, u.id
		FROM ohs_sync.uploads u
		JOIN ohs_sync.upload_chunks c ON c.tenant_id = u.tenant_id AND c.user_id = u.user_id AND c.upload_id = u.id
		WHERE u.status IN ('cancelled', 'expired', 'rejected')
			OR (u.status = 'completed' AND NOT EXISTS (
				SELECT 1 FROM ohs_sync.imports i
				WHERE i.tenant_id = u.tenant_id AND i.user_id = u.user_id AND i.upload_id = u.id
					AND i.state IN ('queued', 'running')))
		LIMIT 100`)
	if err != nil {
		return fmt.Errorf("list uploads to clear: %w", err)
	}
	type ref struct{ tenant, user, id uuid.UUID }
	refs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ref, error) {
		var x ref
		err := r.Scan(&x.tenant, &x.user, &x.id)
		return x, err
	})
	if err != nil {
		return fmt.Errorf("list uploads to clear: %w", err)
	}
	for _, x := range refs {
		w.Store.dropChunks(ctx, x.tenant, x.user, x.id)
	}
	secs := int64(w.Retention / time.Second)
	if _, err := w.Store.Pool.Exec(ctx, `DELETE FROM ohs_sync.imports
		WHERE state IN ('done', 'failed') AND finished_at < now() - $1 * interval '1 second'`, secs); err != nil {
		return fmt.Errorf("prune imports: %w", err)
	}
	if _, err := w.Store.Pool.Exec(ctx, `DELETE FROM ohs_sync.uploads u
		WHERE u.status <> 'open' AND u.updated_at < now() - $1 * interval '1 second'
			AND NOT EXISTS (SELECT 1 FROM ohs_sync.upload_chunks c
				WHERE c.tenant_id = u.tenant_id AND c.user_id = u.user_id AND c.upload_id = u.id)
			AND NOT EXISTS (SELECT 1 FROM ohs_sync.imports i
				WHERE i.tenant_id = u.tenant_id AND i.user_id = u.user_id AND i.upload_id = u.id
					AND i.state IN ('queued', 'running'))`, secs); err != nil {
		return fmt.Errorf("prune uploads: %w", err)
	}
	if len(refs) > 0 {
		slog.InfoContext(ctx, "uploads: cleared the chunks of closed uploads", "uploads", len(refs))
	}
	return nil
}
