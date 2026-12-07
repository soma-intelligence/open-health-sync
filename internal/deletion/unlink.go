// SPDX-License-Identifier: AGPL-3.0-only

package deletion

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// The modes of a whole-user deletion (DELETE /v1/users/{id}?mode=).
const (
	// ModeUnlink, the default, removes the person (user row, identifiers,
	// tokens, connections, sync records) and keeps their health data under
	// a new random subject id that nothing stored links back to them.
	ModeUnlink = "unlink"
	// ModeErase removes the person and every record of their data.
	ModeErase = "erase"
)

// RowMover moves the sealed rows of one user to another, sealing each again
// under the new user's keys: etl.Sealer. Without one, an unlink moves the
// rows stored clear only, and the sealed rows are erased with the user.
type RowMover interface {
	MoveSealed(ctx context.Context, tx pgx.Tx, from, to *vault.UserVault, tenant, fromUser, toUser uuid.UUID, table string, limit int) (moved, dropped int, err error)
}

// WithRows sets what moves sealed rows on an unlink (etl.Sealer{}).
func (w *Worker) WithRows(m RowMover) *Worker {
	w.rows = m
	return w
}

// moveBatch is the rows one transaction of an unlink moves.
const moveBatch = 1000

// eraseOnUnlink are the user tables of ohs_data an unlink does not move:
// rows whose content can name the person or their accounts. A rejected
// record keeps the provider's raw line, a time tag the person's own words,
// a deleted record and a device alias the provider's and the device's ids.
// They are erased with the user.
var eraseOnUnlink = map[string]bool{
	"failed_records":  true,
	"time_tags":       true,
	"deleted_records": true,
	"device_aliases":  true,
}

// rawPathColumns are the clear columns of ohs_data that hold a raw store
// key, which names the user: they are rewritten to the subject's key.
var rawPathColumns = []struct{ table, column string }{
	{"ecg_recordings", "voltage_path"},
}

// unlinked is what an unlink moved, for the audit log. It never names the
// subject.
type unlinked struct {
	Rows, Dropped, RawObjects int
}

// unlink moves the user's health data to the job's subject, creating the
// subject first. What it cannot move (no vault keys to open it, no row
// mover, a table in eraseOnUnlink, every ohs_sync table but the raw objects
// and the coverage summary) stays with the user and is erased after it, as
// on an erase. A user already gone is nothing to do.
func (w *Worker) unlink(ctx context.Context, j job) (unlinked, error) {
	var out unlinked
	subject, err := w.subject(ctx, j)
	if err != nil || subject == uuid.Nil {
		return out, err
	}
	from, to, err := w.subjectKeys(ctx, j, subject)
	if err != nil {
		return out, err
	}
	tables, err := w.dataTables(ctx)
	if err != nil {
		return out, err
	}
	for _, tbl := range tables {
		if eraseOnUnlink[tbl] {
			continue
		}
		if _, sealed := vault.Schema[tbl]; sealed && w.rows != nil && from != nil && to != nil {
			for {
				var moved, dropped int
				err := w.inTx(ctx, func(tx pgx.Tx) error {
					var err error
					moved, dropped, err = w.rows.MoveSealed(ctx, tx, from, to, j.tenant, j.user, subject, tbl, moveBatch)
					return err
				})
				if err != nil {
					return out, err
				}
				out.Rows += moved
				out.Dropped += dropped
				if moved+dropped < moveBatch {
					break
				}
			}
		}
		onlyClear := ""
		if _, sealed := vault.Schema[tbl]; sealed {
			onlyClear = " AND sealed IS NULL"
		}
		err := w.inTx(ctx, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET user_id = $3 WHERE tenant_id = $1 AND user_id = $2%s`,
				pgx.Identifier{"ohs_data", tbl}.Sanitize(), onlyClear), j.tenant, j.user, subject)
			out.Rows += int(tag.RowsAffected())
			return err
		})
		if err != nil {
			return out, fmt.Errorf("unlink: move %s: %w", tbl, err)
		}
	}
	oldPrefix, newPrefix := rawPrefix(j.tenant, j.user), rawPrefix(j.tenant, subject)
	err = w.inTx(ctx, func(tx pgx.Tx) error {
		for _, c := range rawPathColumns {
			if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %s = $4 || substr(%[2]s, length($3) + 1)
				WHERE tenant_id = $1 AND user_id = $2 AND starts_with(%[2]s, $3)`,
				pgx.Identifier{"ohs_data", c.table}.Sanitize(), pgx.Identifier{c.column}.Sanitize()),
				j.tenant, subject, oldPrefix, newPrefix); err != nil {
				return fmt.Errorf("unlink: rewrite %s.%s: %w", c.table, c.column, err)
			}
		}
		// The coverage summary is counts per day and metric: it goes with
		// the data it counts.
		if _, err := tx.Exec(ctx, `UPDATE ohs_sync.pull_coverage SET user_id = $3
			WHERE tenant_id = $1 AND user_id = $2`, j.tenant, j.user, subject); err != nil {
			return fmt.Errorf("unlink: move coverage: %w", err)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	out.RawObjects, err = w.moveRaw(ctx, j, subject, from)
	return out, err
}

// subject returns the job's subject, created on the first attempt: a random
// id stored on the job (until the job finishes) so a retry moves to the same
// one, and an end_users row with status unlinked that holds nothing of the
// person but whether they were synthetic. It locks the user row first, so an
// ETL job still writing for the user finishes before anything moves. uuid.Nil
// means the user is gone.
func (w *Worker) subject(ctx context.Context, j job) (uuid.UUID, error) {
	var subject uuid.UUID
	err := w.inTx(ctx, func(tx pgx.Tx) error {
		var synthetic bool
		err := tx.QueryRow(ctx, `SELECT synthetic FROM ohs_core.end_users
			WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, j.tenant, j.user).Scan(&synthetic)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("unlink: lock user: %w", err)
		}
		var stored *uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT subject_id FROM ohs_core.deletion_jobs WHERE id = $1 FOR UPDATE`,
			j.id).Scan(&stored); err != nil {
			return fmt.Errorf("unlink: job: %w", err)
		}
		if stored != nil {
			subject = *stored
		} else {
			subject = uuid.New()
			if _, err := tx.Exec(ctx, `UPDATE ohs_core.deletion_jobs SET subject_id = $2 WHERE id = $1`, j.id, subject); err != nil {
				return fmt.Errorf("unlink: job: %w", err)
			}
		}
		// created_at is the start of the day, not the instant: the subject's
		// row does not time the person's deletion to the second.
		if _, err := tx.Exec(ctx, `INSERT INTO ohs_core.end_users (id, tenant_id, status, synthetic, created_at)
			VALUES ($2, $1, 'unlinked', $3, date_trunc('day', now()))
			ON CONFLICT DO NOTHING`, j.tenant, subject, synthetic); err != nil {
			return fmt.Errorf("unlink: subject: %w", err)
		}
		if w.vault == nil {
			return nil
		}
		err = w.vault.CreateSubject(ctx, tx, j.tenant, j.user, subject)
		if errors.Is(err, vault.ErrNoKeys) || errors.Is(err, vault.ErrCannotOpen) {
			// Nothing sealed can move: what is sealed is erased with the
			// user's keys.
			return nil
		}
		return err
	})
	return subject, err
}

// subjectKeys opens the keys of the user and of the subject. Both are nil
// when the worker has no vault or either has no keys: then only rows stored
// clear move.
func (w *Worker) subjectKeys(ctx context.Context, j job, subject uuid.UUID) (from, to *vault.UserVault, err error) {
	if w.vault == nil {
		return nil, nil, nil
	}
	open := func(user uuid.UUID) (*vault.UserVault, error) {
		uv, err := w.vault.ForUser(ctx, j.tenant, user)
		if errors.Is(err, vault.ErrNoKeys) || errors.Is(err, vault.ErrCannotOpen) {
			return nil, nil
		}
		return uv, err
	}
	if from, err = open(j.user); err != nil || from == nil {
		return nil, nil, err
	}
	if to, err = open(subject); err != nil || to == nil {
		return nil, nil, err
	}
	return from, to, nil
}

// dataTables lists the tables of ohs_data with a user_id column.
func (w *Worker) dataTables(ctx context.Context) ([]string, error) {
	var out []string
	err := w.inTx(ctx, func(tx pgx.Tx) error {
		all, err := userTables(ctx, tx)
		for _, t := range all {
			if t[0] == "ohs_data" {
				out = append(out, t[1])
			}
		}
		return err
	})
	return out, err
}

// inTx runs fn in a transaction that may touch compressed chunks.
func (w *Worker) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET LOCAL timescaledb.max_tuples_decompressed_per_dml_transaction = 0`); err != nil {
		return fmt.Errorf("allow decompression: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func rawPrefix(tenant, user uuid.UUID) string { return fmt.Sprintf("raw/%s/%s/", tenant, user) }

// sealedName is the "v<version>." a sealed object's name starts with when
// vault.Seal or vault.Reseal wrote it.
var sealedName = regexp.MustCompile(`^v[0-9]+\.`)

// moveRaw moves the user's raw objects under the subject's prefix. A sealed
// object is opened under the user's keys and sealed again to the subject's
// public key (its digest, the stored content_hash, changes with the key); a
// clear one is copied as it is. The new object is written, the row pointed
// at it in a transaction, then the old object deleted, so a retry finds
// either the old row and object or the new ones. An object that cannot be
// opened (no keys) stays and is erased with the user.
func (w *Worker) moveRaw(ctx context.Context, j job, subject uuid.UUID, from *vault.UserVault) (int, error) {
	var (
		pub     vault.PublicKey
		version uint32
		sealTo  bool
	)
	if w.vault != nil && from != nil {
		var err error
		pub, version, err = w.vault.PublicKey(ctx, w.pool, j.tenant, subject)
		switch {
		case err == nil:
			sealTo = true
		case !errors.Is(err, vault.ErrNoKeys):
			return 0, fmt.Errorf("unlink: subject public key: %w", err)
		}
	}
	oldPrefix, newPrefix := rawPrefix(j.tenant, j.user), rawPrefix(j.tenant, subject)
	moved := 0
	var after int64
	for {
		rows, err := w.pool.Query(ctx, `SELECT id, key FROM ohs_sync.raw_objects
			WHERE tenant_id = $1 AND user_id = $2 AND id > $3 ORDER BY id LIMIT 100`, j.tenant, j.user, after)
		if err != nil {
			return moved, fmt.Errorf("unlink: raw objects: %w", err)
		}
		type rawRow struct {
			id  int64
			key string
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rawRow, error) {
			var o rawRow
			return o, r.Scan(&o.id, &o.key)
		})
		if err != nil {
			return moved, fmt.Errorf("unlink: raw objects: %w", err)
		}
		if len(list) == 0 {
			return moved, nil
		}
		for _, r := range list {
			after = r.id
			if !strings.HasPrefix(r.key, oldPrefix) {
				continue
			}
			ok, err := w.moveObject(ctx, j, subject, r.id, r.key, oldPrefix, newPrefix, from, pub, version, sealTo)
			if err != nil {
				return moved, fmt.Errorf("unlink: raw object %d: %w", r.id, err)
			}
			if ok {
				moved++
			}
		}
	}
}

func (w *Worker) moveObject(ctx context.Context, j job, subject uuid.UUID, id int64, key, oldPrefix, newPrefix string,
	from *vault.UserVault, pub vault.PublicKey, version uint32, sealTo bool) (bool, error) {
	rc, err := w.raw.Get(ctx, key)
	if errors.Is(err, rawstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	stored, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		return false, err
	}
	_, sealed, err := vault.ReadObjectHeader(bytes.NewReader(stored))
	if err != nil {
		return false, nil // not an object this worker can read: erased with the user
	}
	rel := key[len(oldPrefix):]
	newKey := newPrefix + rel
	var digest *string
	body := stored
	if sealed {
		if !sealTo {
			return false, nil
		}
		_, plain, err := vault.OpenObject(bytes.NewReader(stored), from.Keys)
		if err != nil {
			return false, nil
		}
		clearBody, err := io.ReadAll(plain)
		if err != nil {
			return false, nil
		}
		d := vault.RawDigest(pub, clearBody)
		var out bytes.Buffer
		if err := vault.SealObject(&out, pub, version, d, bytes.NewReader(clearBody)); err != nil {
			return false, err
		}
		body = out.Bytes()
		hexDigest := hex.EncodeToString(d[:])
		digest = &hexDigest
		dir, base := path.Split(rel)
		if sealedName.MatchString(base) {
			newKey = newPrefix + dir + sealedName.ReplaceAllString(base, fmt.Sprintf("v%d.", version))
		}
	}
	err = w.raw.Put(ctx, newKey, bytes.NewReader(body))
	if errors.Is(err, rawstore.ErrExists) {
		// Left by an attempt stopped before its commit: written again.
		if err = w.raw.DeletePrefix(ctx, newKey); err == nil {
			err = w.raw.Put(ctx, newKey, bytes.NewReader(body))
		}
	}
	if err != nil {
		return false, fmt.Errorf("write: %w", err)
	}
	moved := false
	err = w.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE ohs_sync.raw_objects
			SET user_id = $3, key = $4, content_hash = coalesce($5, content_hash), size_bytes = $6
			WHERE id = $1 AND tenant_id = $2 AND key = $7`, id, j.tenant, subject, newKey, digest, len(body), key)
		moved = err == nil && tag.RowsAffected() == 1
		return err
	})
	if err != nil {
		return false, err
	}
	if err := w.raw.DeletePrefix(ctx, key); err != nil {
		return moved, fmt.Errorf("delete: %w", err)
	}
	return moved, nil
}
