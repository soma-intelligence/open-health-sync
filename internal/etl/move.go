// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// MoveSealed moves up to limit sealed rows of table from one user to
// another of the same tenant, for the unlinking of a deleted person
// (docs/deletion-unlink.md). A sealed row is bound to its user (the user id
// is in its AAD), so each row is opened under from, sealed again under to
// and written back with the new user_id in one UPDATE. The keyed hashes,
// source keys and content MACs are left as they are: to carries from's index
// key (vault.CreateSubject). A row that does not open under from (sealed
// under a key version already gone) cannot move and is deleted: it opens
// nowhere once from's keys are shredded anyway. It returns the rows moved and
// the rows dropped; both 0 means none of from's sealed rows is left in
// table. Rows stored clear are not touched (the caller moves them with a
// plain UPDATE).
func (Sealer) MoveSealed(ctx context.Context, tx pgx.Tx, from, to *vault.UserVault, tenant, fromUser, toUser uuid.UUID, table string, limit int) (moved, dropped int, err error) {
	t, ok := vault.Schema[table]
	if !ok {
		return 0, 0, fmt.Errorf("etl: move: %s is not a sealed table", table)
	}
	q := &queuedTx{Tx: tx, batch: &pgx.Batch{}}
	cols := []string{"sealed"}
	if slices.Contains(t.Clear, "id") {
		cols = append(cols, "id")
	}
	for _, col := range t.Identity {
		if !slices.Contains(cols, col) {
			cols = append(cols, col)
		}
	}
	found, err := tx.Query(ctx, `SELECT `+quoteCols(cols)+` FROM `+qualified(table)+`
		WHERE tenant_id = $1 AND user_id = $2 AND sealed IS NOT NULL LIMIT $3`, tenant, fromUser, limit)
	if err != nil {
		return 0, 0, fmt.Errorf("move %s rows: %w", table, err)
	}
	rows, err := pgx.CollectRows(found, func(r pgx.CollectableRow) (Row, error) {
		vals, err := r.Values()
		if err != nil {
			return nil, err
		}
		row := make(Row, len(cols))
		for i, col := range cols {
			row[col] = vals[i]
		}
		return row, nil
	})
	if err != nil {
		return 0, 0, fmt.Errorf("move %s rows: %w", table, err)
	}
	for _, r := range rows {
		id, err := identityOf(t, r)
		if err != nil {
			return 0, 0, err
		}
		old, _ := r["sealed"].([]byte)
		// The row is located by its id, or its identity on a table without
		// one, and by the value read, after the arguments of the statement.
		locate := func(args ...any) (string, []any) {
			args = append(args, tenant, fromUser, old)
			n := len(args)
			conds := []string{fmt.Sprintf("tenant_id = $%d AND user_id = $%d AND sealed = $%d", n-2, n-1, n)}
			if rid, ok := r["id"]; ok {
				args = append(args, rid)
				conds = append(conds, fmt.Sprintf("id = $%d", len(args)))
			}
			for _, col := range t.Identity {
				if col == "id" {
					continue
				}
				args = append(args, r[col])
				conds = append(conds, fmt.Sprintf("%s = $%d", quoteCols([]string{col}), len(args)))
			}
			return " WHERE " + strings.Join(conds, " AND "), args
		}
		vals, err := from.OpenRow(t, id, old)
		if err != nil {
			where, args := locate()
			if _, err := q.Exec(ctx, `DELETE FROM `+qualified(table)+where, args...); err != nil {
				return 0, 0, fmt.Errorf("move %s row: %w", table, err)
			}
			dropped++
			continue
		}
		sealed, err := to.SealRow(t, id, vals)
		if err != nil {
			return 0, 0, fmt.Errorf("move %s row: %w", table, err)
		}
		where, args := locate(toUser, sealed)
		if _, err := q.Exec(ctx, `UPDATE `+qualified(table)+` SET user_id = $1, sealed = $2`+where, args...); err != nil {
			return 0, 0, fmt.Errorf("move %s row: %w", table, err)
		}
		moved++
	}
	if err := q.flush(ctx); err != nil {
		return 0, 0, fmt.Errorf("move %s rows: %w", table, err)
	}
	return moved, dropped, nil
}
