// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// UserLocation is the user's stored time zone, UTC when there is none or it does not load.
// It is ErrNotFound for a user who does not exist or is being deleted.
func UserLocation(ctx context.Context, db Querier, tenantID, userID uuid.UUID) (*time.Location, error) {
	h := hoist(ctx, tenantID, userID)
	if h != nil {
		defer h.mu.Unlock()
		if h.location != nil {
			return h.location, nil
		}
	}
	var name string
	err := db.QueryRow(ctx, `SELECT coalesce(timezone, '') FROM ohs_core.end_users
		WHERE tenant_id = $1 AND id = $2 AND status = 'active'`, tenantID, userID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read: user: time zone: %w", err)
	}
	// An empty name is UTC, as is one this server's zone data does not hold.
	loc, err := time.LoadLocation(name)
	if err != nil {
		loc = time.UTC
	}
	if h != nil {
		h.user, h.location = true, loc
	}
	return loc, nil
}
