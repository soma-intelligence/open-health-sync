// SPDX-License-Identifier: AGPL-3.0-only

package demo

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
)

// SeedOptions selects what Seed writes.
type SeedOptions struct {
	// Days, Seed and Persona are those of Options. Callers pass the
	// persona's own seed (PersonaInfo.Seed) unless asked for another.
	Days    int
	Seed    int64
	Persona string
	// ExternalRef names the user: the tenant's user with this ref, created
	// when the tenant has none.
	ExternalRef string
	// Written, when set, is called after each provider's records are
	// written, with what the write stored.
	Written func(provider string, c etl.Counts)
}

// SeedResult is what Seed did.
type SeedResult struct {
	User tenant.User
	// Created is true when Seed created the user.
	Created bool
	// Written counts the rows stored, Skipped the rows that were already
	// there.
	Written, Skipped int
}

// Seed writes the records of Generate for one user of a tenant, through the
// ETL writer: `ohs seed --demo` and the admin API's demo user. It is safe to
// run again: the days already written add nothing. An unknown tenant is
// tenant.ErrNotFound; a user with that ref being deleted is
// tenant.ErrConflict, or etl.ErrUserNotActive when the deletion starts
// during the write. The rows are sealed when the store has a vault
// (tenant.Store.WithVault).
func Seed(ctx context.Context, store *tenant.Store, tenantID uuid.UUID, o SeedOptions) (SeedResult, error) {
	// Generated first: options Generate refuses create no user.
	batches, err := Generate(Options{Days: o.Days, Seed: o.Seed, Persona: o.Persona})
	if err != nil {
		return SeedResult{}, err
	}
	u, created, err := store.EnsureUser(ctx, tenantID, o.ExternalRef)
	if err != nil {
		return SeedResult{}, err
	}
	// The user's data is generated: it is a synthetic user from now on.
	if u, err = store.MarkSynthetic(ctx, tenantID, u.ID); err != nil {
		return SeedResult{}, err
	}
	res := SeedResult{User: u, Created: created}
	for _, b := range batches {
		c, err := etl.WriteSynthetic(ctx, store.Pool(), store.Vault(), tenantID, u.ID, b.Provider, b.Records)
		if err != nil {
			return res, fmt.Errorf("%s: %w", b.Provider, err)
		}
		res.Written += c.TotalWritten()
		res.Skipped += c.TotalSkipped()
		if o.Written != nil {
			o.Written(b.Provider, c)
		}
	}
	return res, nil
}
