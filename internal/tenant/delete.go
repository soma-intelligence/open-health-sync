// SPDX-License-Identifier: AGPL-3.0-only

package tenant

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/audit"
)

// Why a tenant deletion is refused.
var (
	// ErrConfirmName means the name typed as confirmation is not the
	// tenant's (API: 400).
	ErrConfirmName = errors.New("tenant: the confirmation is not the tenant's name")
	// ErrTenantHasUsers means the tenant still has users and the caller did
	// not ask for them to be erased (API: 409).
	ErrTenantHasUsers = errors.New("tenant: the tenant still has users")
	// ErrOwnTenant means an admin key asked to delete its own tenant (API: 409).
	ErrOwnTenant = errors.New("tenant: a key cannot delete its own tenant")
	// ErrProtectedTenant means the tenant is the OHS_BOOTSTRAP_TENANT one,
	// made again at every start (API: 409).
	ErrProtectedTenant = errors.New("tenant: the bootstrap tenant cannot be deleted")
	// ErrLastTenant means no other tenant in use would be left: the
	// first-run setup would open again (API: 409).
	ErrLastTenant = errors.New("tenant: the last tenant of the instance cannot be deleted")
	// ErrLastAdmin means no other instance admin tenant in use would be left
	// (API: 409).
	ErrLastAdmin = errors.New("tenant: the last instance admin tenant cannot be deleted")
	// ErrTenantDeleting means the tenant is being deleted: no user and no
	// key is made in it any more (API: 409).
	ErrTenantDeleting = errors.New("tenant: the tenant is being deleted")
)

// TenantDeletionStatus is where a tenant deletion stands.
type TenantDeletionStatus string

// The statuses of a tenant deletion.
const (
	// TenantPlanned is a dry run: nothing was changed.
	TenantPlanned TenantDeletionStatus = "planned"
	// TenantDeleting is a tenant whose users the deletion worker is
	// erasing; the worker removes the tenant once the last one is gone.
	TenantDeleting TenantDeletionStatus = "deleting"
	// TenantDeleted is a tenant gone.
	TenantDeleted TenantDeletionStatus = "deleted"
)

// DeleteTenantOptions are the safeguards of DeleteTenant.
type DeleteTenantOptions struct {
	// Confirm is the tenant's name, typed again. Required unless DryRun.
	Confirm string
	// EraseUsers erases the tenant's users, as DELETE /v1/users/{id} does.
	// Without it a tenant that has users is refused.
	EraseUsers bool
	// DryRun counts what the deletion would remove and changes nothing.
	DryRun bool
	// Protected is the name of the OHS_BOOTSTRAP_TENANT tenant: a tenant of
	// that name is refused. Empty protects none.
	Protected string
	// Caller is the tenant of the admin key asking; it cannot delete its
	// own tenant. uuid.Nil (a shell) has none.
	Caller uuid.UUID
	// Event is recorded on the tenant, in the transaction that changes it:
	// the store sets its tenant, action and detail. It outlives the tenant,
	// as the audit log outlives the users it names.
	Event audit.Event
}

// TenantDeletion is what DeleteTenant did, or would do in a dry run.
type TenantDeletion struct {
	Tenant Tenant
	Status TenantDeletionStatus
	// Users counts the tenant's users, those already being deleted included.
	Users int
	// Connections counts its users' provider connections, revoked at the
	// provider as each user is erased.
	Connections int
	// RawFiles counts the raw files its users uploaded or pulled.
	RawFiles int
	// KeysRevoked counts the keys this call revoked (in a dry run, the keys
	// it would revoke).
	KeysRevoked int
}

// DeleteTenant deletes a tenant. One with no user goes at once, with its
// keys, webhooks and settings (TenantDeleted). One with users needs
// EraseUsers: it is marked deleting, its keys are revoked, its users are
// marked deleting and one deletion job per user is queued, all in one
// transaction (TenantDeleting); the deletion worker erases the users and
// then removes the tenant (FinishTenantDeletion). Asking again while it is
// being deleted changes nothing and answers TenantDeleting.
//
// It is refused for the caller's own tenant, the bootstrap tenant, the last
// tenant in use and the last instance admin in use, so the instance keeps
// one tenant to manage it and the first-run setup stays closed. A dry run
// is refused for the same reasons. An unknown tenant is ErrNotFound.
func (s *Store) DeleteTenant(ctx context.Context, tenantID uuid.UUID, o DeleteTenantOptions) (TenantDeletion, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return TenantDeletion{}, fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	// The creation lock serializes deletions with each other and with
	// creations: two deletions cannot each count the other as the tenant
	// left behind.
	if err := lockTenantCreation(ctx, tx); err != nil {
		return TenantDeletion{}, err
	}
	var (
		t          Tenant
		deletingAt *time.Time
	)
	err = tx.QueryRow(ctx,
		`SELECT id, name, created_at, admin, deleting_at FROM ohs_core.tenants WHERE id = $1 FOR UPDATE`, tenantID,
	).Scan(&t.ID, &t.Name, &t.CreatedAt, &t.Admin, &deletingAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return TenantDeletion{}, ErrNotFound
	}
	if err != nil {
		return TenantDeletion{}, fmt.Errorf("tenant: lock tenant: %w", err)
	}
	if err := checkDeletable(ctx, tx, t, deletingAt != nil, o); err != nil {
		return TenantDeletion{}, err
	}
	out, err := countTenant(ctx, tx, t)
	if err != nil {
		return TenantDeletion{}, err
	}
	switch {
	case o.DryRun:
		out.Status = TenantPlanned
		return out, nil
	case deletingAt != nil:
		out.Status, out.KeysRevoked = TenantDeleting, 0
		return out, nil
	case out.Users > 0 && !o.EraseUsers:
		return TenantDeletion{}, ErrTenantHasUsers
	}

	if _, err := tx.Exec(ctx,
		`UPDATE ohs_core.api_keys SET revoked_at = now() WHERE tenant_id = $1 AND revoked_at IS NULL`, t.ID); err != nil {
		return TenantDeletion{}, fmt.Errorf("tenant: revoke keys: %w", err)
	}
	if out.Users == 0 {
		out.Status = TenantDeleted
	} else {
		out.Status = TenantDeleting
		if err := queueUserDeletions(ctx, tx, t.ID); err != nil {
			return TenantDeletion{}, err
		}
	}
	ev := o.Event
	ev.Tenant, ev.User, ev.Action = t.ID, nil, audit.TenantDelete
	ev.Detail = map[string]any{"name": t.Name, "status": string(out.Status), "users": out.Users,
		"connections": out.Connections, "raw_files": out.RawFiles, "keys_revoked": out.KeysRevoked}
	maps.Copy(ev.Detail, o.Event.Detail)
	if err := audit.Record(ctx, tx, ev); err != nil {
		return TenantDeletion{}, err
	}
	if out.Status == TenantDeleted {
		if _, err := tx.Exec(ctx, `DELETE FROM ohs_core.tenants WHERE id = $1`, t.ID); err != nil {
			return TenantDeletion{}, fmt.Errorf("tenant: delete tenant: %w", err)
		}
	} else if _, err := tx.Exec(ctx, `UPDATE ohs_core.tenants SET deleting_at = now() WHERE id = $1`, t.ID); err != nil {
		return TenantDeletion{}, fmt.Errorf("tenant: mark tenant deleting: %w", err)
	}
	if err := commit(ctx, tx); err != nil {
		return TenantDeletion{}, err
	}
	return out, nil
}

// checkDeletable applies the safeguards of DeleteTenant. A tenant already
// being deleted passed them when it was asked: only the confirmation is
// checked again.
func checkDeletable(ctx context.Context, tx pgx.Tx, t Tenant, deleting bool, o DeleteTenantOptions) error {
	if o.Caller != uuid.Nil && o.Caller == t.ID {
		return ErrOwnTenant
	}
	if !deleting {
		if o.Protected != "" && t.Name == o.Protected {
			return ErrProtectedTenant
		}
		var others, otherAdmins bool
		if err := tx.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM ohs_core.tenants WHERE id <> $1 AND deleting_at IS NULL),
			EXISTS (SELECT 1 FROM ohs_core.tenants WHERE id <> $1 AND deleting_at IS NULL AND admin)`, t.ID,
		).Scan(&others, &otherAdmins); err != nil {
			return fmt.Errorf("tenant: count other tenants: %w", err)
		}
		if !others {
			return ErrLastTenant
		}
		if t.Admin && !otherAdmins {
			return ErrLastAdmin
		}
	}
	if !o.DryRun && o.Confirm != t.Name {
		return ErrConfirmName
	}
	return nil
}

// countTenant counts what deleting t removes. Each count of ohs_sync goes
// through the tenant's users, so it filters on the tenant and the user.
func countTenant(ctx context.Context, tx pgx.Tx, t Tenant) (TenantDeletion, error) {
	out := TenantDeletion{Tenant: t}
	err := tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM ohs_core.end_users WHERE tenant_id = $1),
		(SELECT count(*) FROM ohs_sync.connections c
			JOIN ohs_core.end_users u ON u.tenant_id = c.tenant_id AND u.id = c.user_id
			WHERE c.tenant_id = $1),
		(SELECT count(*) FROM ohs_sync.raw_objects r
			JOIN ohs_core.end_users u ON u.tenant_id = r.tenant_id AND u.id = r.user_id
			WHERE r.tenant_id = $1),
		(SELECT count(*) FROM ohs_core.api_keys WHERE tenant_id = $1 AND revoked_at IS NULL)`, t.ID,
	).Scan(&out.Users, &out.Connections, &out.RawFiles, &out.KeysRevoked)
	if err != nil {
		return TenantDeletion{}, fmt.Errorf("tenant: count tenant: %w", err)
	}
	return out, nil
}

// queueUserDeletions does for every user of the tenant what
// DELETE /v1/users/{id} does for one: marks it deleting, drops the stored
// idempotent answers and queues a deletion job, unless one is unfinished.
func queueUserDeletions(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) error {
	if _, err := tx.Exec(ctx,
		`UPDATE ohs_core.end_users SET status = 'deleting' WHERE tenant_id = $1 AND status <> 'deleting'`, tenantID); err != nil {
		return fmt.Errorf("tenant: mark users deleting: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM ohs_core.idempotency_keys WHERE tenant_id = $1`, tenantID); err != nil {
		return fmt.Errorf("tenant: delete idempotency keys: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ohs_core.deletion_jobs (tenant_id, user_id)
		SELECT u.tenant_id, u.id FROM ohs_core.end_users u
		WHERE u.tenant_id = $1 AND NOT EXISTS (
			SELECT 1 FROM ohs_core.deletion_jobs j
			WHERE j.tenant_id = u.tenant_id AND j.user_id = u.id AND j.provider IS NULL
			  AND j.status IN ('pending', 'running'))
		ORDER BY u.created_at, u.id`, tenantID); err != nil {
		return fmt.Errorf("tenant: queue user deletions: %w", err)
	}
	return nil
}

// DeletingTenantsWithoutUsers lists the tenants being deleted whose last
// user is gone: what FinishTenantDeletion removes.
func (s *Store) DeletingTenantsWithoutUsers(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.id FROM ohs_core.tenants t
		WHERE t.deleting_at IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM ohs_core.end_users u WHERE u.tenant_id = t.id)
		ORDER BY t.deleting_at, t.id`)
	if err != nil {
		return nil, fmt.Errorf("tenant: list deleting tenants: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// FinishTenantDeletion removes a tenant being deleted once it has no user
// left, with its keys, webhooks and settings, and records ev (its tenant,
// action and detail set here) in the same transaction. It reports false
// when there is nothing to do: the tenant is gone, in use, or still has a
// user.
func (s *Store) FinishTenantDeletion(ctx context.Context, tenantID uuid.UUID, ev audit.Event) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	var name string
	err = tx.QueryRow(ctx, `SELECT name FROM ohs_core.tenants WHERE id = $1 AND deleting_at IS NOT NULL FOR UPDATE`,
		tenantID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("tenant: lock tenant: %w", err)
	}
	var users bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ohs_core.end_users WHERE tenant_id = $1)`,
		tenantID).Scan(&users); err != nil {
		return false, fmt.Errorf("tenant: count users: %w", err)
	}
	if users {
		return false, nil
	}
	ev.Tenant, ev.User, ev.Action = tenantID, nil, audit.TenantErased
	ev.Detail = map[string]any{"name": name}
	if err := audit.Record(ctx, tx, ev); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM ohs_core.tenants WHERE id = $1`, tenantID); err != nil {
		return false, fmt.Errorf("tenant: delete tenant: %w", err)
	}
	if err := commit(ctx, tx); err != nil {
		return false, err
	}
	return true, nil
}

// lockTenantInUse takes the tenant row for share until tx ends, so a
// deletion asked meanwhile waits for what tx makes in the tenant and then
// counts it. An unknown tenant is ErrNotFound, one being deleted
// ErrTenantDeleting.
func lockTenantInUse(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) error {
	var deleting bool
	err := tx.QueryRow(ctx, `SELECT deleting_at IS NOT NULL FROM ohs_core.tenants WHERE id = $1 FOR SHARE`, tenantID).
		Scan(&deleting)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("tenant: lock tenant: %w", err)
	case deleting:
		return ErrTenantDeleting
	}
	return nil
}
