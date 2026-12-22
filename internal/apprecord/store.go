// SPDX-License-Identifier: AGPL-3.0-only

package apprecord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// Querier runs the reads (a *pgxpool.Pool or a pgx.Tx).
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// DB runs the writes, each in a transaction of its own (a *pgxpool.Pool).
type DB interface {
	Querier
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Under a vault (the Vault the request context carries, see vault.NewContext)
// the document is sealed in the row's sealed column and payload is NULL. The
// collection, the id, the revision and the deleted flag stay clear: reads
// filter and page on them. A tombstone is sealed too, with no document, so a
// row without a sealed value is always one written before the vault.

// recordSel reads a record, sealed or clear.
var recordSel = vault.Select("app_records", `id, revision, deleted, payload, updated_at`)

func scan(ctx context.Context, keys *vault.Reader, row vault.Scanner) (Record, error) {
	var (
		r  Record
		at time.Time
	)
	err := recordSel.Scan(ctx, keys, row, []any{&r.ID, &r.Revision, &r.Deleted, &r.Payload, &at})
	if errors.Is(err, vault.ErrNoKeys) {
		// The user's keys are gone (an erasure shredded them): the user
		// reads as an absent one.
		return Record{}, ErrUserNotFound
	}
	if err != nil {
		return Record{}, err
	}
	at = at.UTC()
	r.UpdatedAt = &at
	return r, nil
}

// seal seals the document of a record under the user's keys, nil for a
// tombstone. It returns nil when the request carries no vault: the record is
// then written clear, as on an instance with no vault configured. A user with
// no keys (erased, or being erased) is refused as an absent user.
func seal(ctx context.Context, keys *vault.Reader, collection string, id uuid.UUID, payload json.RawMessage) ([]byte, error) {
	if !keys.HasVault() {
		return nil, nil
	}
	uv, err := keys.Keys(ctx)
	if errors.Is(err, vault.ErrNoKeys) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("apprecord: user keys: %w", err)
	}
	t := recordSel.Table()
	identity, err := vault.RowIdentity(t, func(column string) any {
		if column == "collection" {
			return collection
		}
		return id
	})
	if err != nil {
		return nil, fmt.Errorf("apprecord: seal: %w", err)
	}
	var doc any
	if payload != nil {
		doc = payload
	}
	sealed, err := uv.SealRow(t, identity, []any{doc})
	if err != nil {
		return nil, fmt.Errorf("apprecord: seal: %w", err)
	}
	return sealed, nil
}

// lockUser holds the user row FOR SHARE until tx ends, like every writer of
// a user's rows: a deletion in flight finishes first, and one that starts
// later waits for this write, then deletes the records with the rest.
func lockUser(ctx context.Context, tx pgx.Tx, tenant, user uuid.UUID) error {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM ohs_core.end_users WHERE tenant_id = $1 AND id = $2 FOR SHARE`,
		tenant, user).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != "active") {
		return ErrUserNotFound
	}
	if err != nil {
		return fmt.Errorf("apprecord: lock user: %w", err)
	}
	return nil
}

// lockCollection holds the collection's row until tx ends and returns the
// last revision given in it.
func lockCollection(ctx context.Context, tx pgx.Tx, tenant, user uuid.UUID, collection string) (int64, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO ohs_data.app_record_collections (tenant_id, user_id, collection)
		VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, tenant, user, collection); err != nil {
		return 0, fmt.Errorf("apprecord: collection: %w", err)
	}
	var revision int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM ohs_data.app_record_collections
		WHERE tenant_id = $1 AND user_id = $2 AND collection = $3 FOR UPDATE`, tenant, user, collection).Scan(&revision); err != nil {
		return 0, fmt.Errorf("apprecord: lock collection: %w", err)
	}
	return revision, nil
}

// Push applies changes to one collection of the user, in order, and answers
// each one:
//
//   - applied, at a new revision, when its base is the record's revision (0
//     for a record the server does not have);
//   - applied, at the record's revision, when the record already is what the
//     change asks for, whatever its base: a push whose answer was lost can be
//     sent again;
//   - conflict, with the current record, otherwise;
//   - rejected when its document cannot be stored. The other changes of the
//     push are not held back by it.
//
// The changes written land together or not at all.
func Push(ctx context.Context, db DB, tenant, user uuid.UUID, collection string, changes []Change) ([]Outcome, error) {
	if err := CheckCollection(collection); err != nil {
		return nil, err
	}
	if len(changes) == 0 || len(changes) > MaxChanges {
		return nil, invalid("changes must hold 1 to %d changes", MaxChanges)
	}
	ids := make([]uuid.UUID, len(changes))
	for i, c := range changes {
		if c.Base < 0 {
			return nil, invalid("changes[%d].base_revision must not be negative", i)
		}
		ids[i] = c.ID
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("apprecord: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := lockUser(ctx, tx, tenant, user); err != nil {
		return nil, err
	}
	last, err := lockCollection(ctx, tx, tenant, user, collection)
	if err != nil {
		return nil, err
	}
	keys := vault.ReaderFor(ctx, tenant, user)
	stored, err := byID(ctx, tx, keys, tenant, user, collection, ids)
	if err != nil {
		return nil, err
	}

	out := make([]Outcome, len(changes))
	writes := &pgx.Batch{}
	revision := last
	for i, c := range changes {
		var payload json.RawMessage
		if !c.Deleted {
			if payload, err = canonical(c.Payload); err != nil {
				out[i] = Outcome{ID: c.ID, Outcome: Rejected, Reason: err.Error()}
				continue
			}
		}
		current, exists := stored[c.ID]
		if c.Base != current.Revision {
			if exists && current.Deleted == c.Deleted && bytes.Equal(vault.JSONBText(current.Payload), payload) {
				out[i] = Outcome{ID: c.ID, Outcome: Applied, Revision: current.Revision}
				continue
			}
			if !exists {
				current = Record{ID: c.ID, Deleted: true}
			}
			out[i] = Outcome{ID: c.ID, Outcome: Conflict, Record: &current}
			continue
		}
		sealed, err := seal(ctx, keys, collection, c.ID, payload)
		if err != nil {
			return nil, err
		}
		revision++
		var clear any
		if sealed == nil && payload != nil {
			clear = payload
		}
		writes.Queue(`INSERT INTO ohs_data.app_records AS r
			(tenant_id, user_id, collection, id, revision, deleted, payload, sealed)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (tenant_id, user_id, collection, id) DO UPDATE SET revision = excluded.revision,
				deleted = excluded.deleted, payload = excluded.payload, sealed = excluded.sealed, updated_at = now()`,
			tenant, user, collection, c.ID, revision, c.Deleted, clear, sealed)
		stored[c.ID] = Record{ID: c.ID, Revision: revision, Deleted: c.Deleted, Payload: payload}
		out[i] = Outcome{ID: c.ID, Outcome: Applied, Revision: revision}
	}
	if revision == last {
		// Nothing to write: the collection's row, when this push created it,
		// goes with the transaction.
		return out, nil
	}
	writes.Queue(`UPDATE ohs_data.app_record_collections SET revision = $4
		WHERE tenant_id = $1 AND user_id = $2 AND collection = $3`, tenant, user, collection, revision)
	if err := tx.SendBatch(ctx, writes).Close(); err != nil {
		return nil, fmt.Errorf("apprecord: write: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("apprecord: commit: %w", err)
	}
	return out, nil
}

// byID reads the records of ids that the collection holds.
func byID(ctx context.Context, db Querier, keys *vault.Reader, tenant, user uuid.UUID, collection string, ids []uuid.UUID) (map[uuid.UUID]Record, error) {
	rows, err := db.Query(ctx, `SELECT `+recordSel.List("")+` FROM ohs_data.app_records
		WHERE tenant_id = $1 AND user_id = $2 AND collection = $3 AND id = ANY($4)`, tenant, user, collection, ids)
	if err != nil {
		return nil, fmt.Errorf("apprecord: read: %w", err)
	}
	found, _, err := collect(ctx, keys, rows, len(ids), 0)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]Record, len(ids))
	for _, r := range found {
		out[r.ID] = r
	}
	return out, nil
}

// collect reads rows up to limit records and, when maxBytes is not 0, until
// their documents add up to it. more tells that a row was left unread.
func collect(ctx context.Context, keys *vault.Reader, rows pgx.Rows, limit, maxBytes int) (out []Record, more bool, err error) {
	defer rows.Close()
	out = []Record{}
	size := 0
	for rows.Next() {
		if len(out) == limit || (maxBytes > 0 && size >= maxBytes) {
			return out, true, nil
		}
		r, err := scan(ctx, keys, rows)
		if errors.Is(err, ErrUserNotFound) {
			return nil, false, err
		}
		if err != nil {
			return nil, false, fmt.Errorf("apprecord: scan: %w", err)
		}
		size += len(r.Payload)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("apprecord: read: %w", err)
	}
	return out, false, nil
}

// Query pages a collection.
type Query struct {
	// After keeps the records of a higher revision; nil reads from the start.
	After *int64
	// Limit is the page size: 0 means DefaultLimit, at most MaxLimit. A page
	// of large documents ends before it.
	Limit int
	// Resync marks a page of a read that began at the start of the
	// collection: its cursor does not expire. The reader drops what it holds
	// and the server no longer lists once the last page is in.
	Resync bool
}

// List returns the records of the collection changed after q.After, deleted
// ones included, by revision. A collection with no record is an empty page.
func List(ctx context.Context, db Querier, tenant, user uuid.UUID, collection string, q Query) (Page, error) {
	if err := CheckCollection(collection); err != nil {
		return Page{}, err
	}
	var after int64
	if q.After != nil {
		if after = *q.After; after < 0 {
			return Page{}, invalid("after must not be negative")
		}
	}
	limit := q.Limit
	switch {
	case limit == 0:
		limit = DefaultLimit
	case limit < 0 || limit > MaxLimit:
		return Page{}, invalid("limit must be between 1 and %d", MaxLimit)
	}
	var active bool
	if err := db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM ohs_core.end_users WHERE tenant_id = $1 AND id = $2 AND status = 'active')`,
		tenant, user).Scan(&active); err != nil {
		return Page{}, fmt.Errorf("apprecord: user: %w", err)
	}
	if !active {
		return Page{}, ErrUserNotFound
	}

	rows, err := db.Query(ctx, `SELECT `+recordSel.List("")+` FROM ohs_data.app_records
		WHERE tenant_id = $1 AND user_id = $2 AND collection = $3 AND revision > $4
		ORDER BY revision LIMIT $5`, tenant, user, collection, after, limit+1)
	if err != nil {
		return Page{}, fmt.Errorf("apprecord: list: %w", err)
	}
	records, more, err := collect(ctx, vault.ReaderFor(ctx, tenant, user), rows, limit, maxPageBytes)
	if err != nil {
		return Page{}, err
	}

	// Read after the records: a purge that ran between the two reads then
	// shows here, never as a deletion left out in silence.
	var revision, purged int64
	err = db.QueryRow(ctx, `SELECT revision, purged_revision FROM ohs_data.app_record_collections
		WHERE tenant_id = $1 AND user_id = $2 AND collection = $3`, tenant, user, collection).Scan(&revision, &purged)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Page{}, fmt.Errorf("apprecord: collection: %w", err)
	}
	if after > revision {
		return Page{}, invalid("after is past the last revision of the collection")
	}
	if q.After != nil && !q.Resync && after < purged {
		return Page{}, ErrCursorExpired
	}

	page := Page{Records: records, NextAfter: after, HasMore: more}
	if n := len(records); n > 0 {
		page.NextAfter = records[n-1].Revision
	}
	return page, nil
}

// Collections names the collections of the user, in order.
func Collections(ctx context.Context, db Querier, tenant, user uuid.UUID) ([]string, error) {
	rows, err := db.Query(ctx, `SELECT collection FROM ohs_data.app_record_collections
		WHERE tenant_id = $1 AND user_id = $2 ORDER BY collection`, tenant, user)
	if err != nil {
		return nil, fmt.Errorf("apprecord: collections: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("apprecord: collections: %w", err)
	}
	return names, nil
}

// purgeBatch is how many collections one statement of a purge names.
const purgeBatch = 500

// PurgeTombstones deletes the tombstones older than TombstoneRetention at now,
// for every user, and returns how many. Each collection remembers the highest
// revision it lost: a device whose cursor is older is told to read it again
// (ErrCursorExpired).
func PurgeTombstones(ctx context.Context, db DB, now time.Time) (int64, error) {
	cutoff := now.Add(-TombstoneRetention)
	type key struct {
		tenant, user uuid.UUID
		collection   string
	}
	var total int64
	for {
		rows, err := db.Query(ctx, `SELECT DISTINCT tenant_id, user_id, collection FROM ohs_data.app_records
			WHERE deleted AND updated_at < $1 LIMIT $2`, cutoff, purgeBatch)
		if err != nil {
			return total, fmt.Errorf("apprecord: purge: %w", err)
		}
		due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (key, error) {
			var k key
			return k, r.Scan(&k.tenant, &k.user, &k.collection)
		})
		if err != nil {
			return total, fmt.Errorf("apprecord: purge: %w", err)
		}
		for _, k := range due {
			n, err := purgeCollection(ctx, db, k.tenant, k.user, k.collection, cutoff)
			total += n
			if err != nil {
				return total, err
			}
		}
		if len(due) < purgeBatch {
			return total, nil
		}
	}
}

// purgeCollection deletes the due tombstones of one collection under its row
// lock, so no push reads a tombstone this deletes.
func purgeCollection(ctx context.Context, db DB, tenant, user uuid.UUID, collection string, cutoff time.Time) (int64, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("apprecord: purge: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM ohs_data.app_record_collections
		WHERE tenant_id = $1 AND user_id = $2 AND collection = $3 FOR UPDATE`, tenant, user, collection); err != nil {
		return 0, fmt.Errorf("apprecord: purge: lock collection: %w", err)
	}
	var n int64
	if err := tx.QueryRow(ctx, `WITH gone AS (
			DELETE FROM ohs_data.app_records
			WHERE tenant_id = $1 AND user_id = $2 AND collection = $3 AND deleted AND updated_at < $4
			RETURNING revision
		), kept AS (
			UPDATE ohs_data.app_record_collections
			SET purged_revision = greatest(purged_revision, (SELECT max(revision) FROM gone))
			WHERE tenant_id = $1 AND user_id = $2 AND collection = $3
		)
		SELECT count(*) FROM gone`, tenant, user, collection, cutoff).Scan(&n); err != nil {
		return 0, fmt.Errorf("apprecord: purge: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("apprecord: purge: commit: %w", err)
	}
	return n, nil
}
