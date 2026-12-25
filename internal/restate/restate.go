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
// the rest: a pass that starts later waits for the caller to commit.
const request = `INSERT INTO ohs_sync.restates AS r (tenant_id, user_id, requested_at)
	SELECT u.tenant_id, u.id, clock_timestamp() FROM ohs_core.end_users u
	WHERE u.tenant_id = $1 AND u.id = $2 AND u.status = 'active'
	ON CONFLICT (tenant_id, user_id) DO UPDATE SET requested_at = clock_timestamp()`

// Request marks a user's derived records for a new pass: the order of sources or
// the time zone changed. Call it in the transaction of that change. A pass under
// way ends first, then the user gets another one. For a user who is gone or being
// deleted it does nothing.
func Request(ctx context.Context, db Execer, tenantID, userID uuid.UUID) error {
	if _, err := db.Exec(ctx, request, tenantID, userID); err != nil {
		return fmt.Errorf("restate: request: %w", err)
	}
	return nil
}
