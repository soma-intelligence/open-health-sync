// SPDX-License-Identifier: AGPL-3.0-only

// Package restate asks for a new background pass over a user's derived records
// (etl.Restater, which does the work). It imports nothing of this repository,
// so the packages that change what a pass reads can ask for one.
package restate

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// Execer is a pool, a connection or a transaction.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// The time is the clock's, not the transaction's: a pass that started while the
// caller's transaction was open has not read what it writes. The row lock does
// the rest: a pass that starts later waits for the caller to commit. The lock on
// the user makes a request wait for a deletion under way, which then leaves it
// nobody to write a row for. A user whose pass failed is tried again at once.
const (
	request    = insert + ` AND u.tenant_id = $1 AND u.id = $2` + upsert
	requestAll = insert + upsert

	insert = `INSERT INTO ohs_sync.restates AS r (tenant_id, user_id, requested_at)
	SELECT u.tenant_id, u.id, clock_timestamp() FROM ohs_core.end_users u
	WHERE u.status = 'active'`
	upsert = ` FOR KEY SHARE OF u
	ON CONFLICT (tenant_id, user_id) DO UPDATE SET requested_at = clock_timestamp(), retry_at = NULL`
)

// Request marks a user's derived records for a new pass: the order of sources or
// the time zone changed. Call it in the transaction of that change, before its other
// writes: it waits for a deletion of the user. A pass under
// way ends first, then the user gets another one. For a user who is gone or being
// deleted it does nothing.
func Request(ctx context.Context, db Execer, tenantID, userID uuid.UUID) error {
	if _, err := db.Exec(ctx, request, tenantID, userID); err != nil {
		return fmt.Errorf("restate: request: %w", err)
	}
	return nil
}

// RequestAll is Request for every active user of the instance, and returns how
// many there are.
func RequestAll(ctx context.Context, db Execer) (int64, error) {
	tag, err := db.Exec(ctx, requestAll)
	if err != nil {
		return 0, fmt.Errorf("restate: request for all: %w", err)
	}
	return tag.RowsAffected(), nil
}
