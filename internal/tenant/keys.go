// SPDX-License-Identifier: AGPL-3.0-only

package tenant

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/audit"
	"github.com/soma-intelligence/open-health-sync/internal/auth"
)

// ErrAmbiguousPrefix means a key prefix matches more than one key of the
// tenant: pass the whole key instead.
var ErrAmbiguousPrefix = errors.New("tenant: key prefix matches several keys")

// APIKey describes one tenant API key, never its secret. ID is what the
// audit log names the key by (auth.Principal.KeyID).
type APIKey struct {
	ID uuid.UUID
	// Name says what the key is for. Empty for a key created without one.
	Name       string
	Prefix     string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
	// ExpiresAt is when the key stops working by itself. Nil means never.
	ExpiresAt *time.Time
	// Scopes are what the key may do (auth.KeyScopes): never empty,
	// auth.ScopeAll alone for a key that does everything.
	Scopes []string
}

// KeyOptions are the choices made when a key is created.
type KeyOptions struct {
	// Name says what the key is for: trimmed, at most MaxKeyName
	// characters (ErrKeyName past it). Empty creates the key without one.
	Name string
	// ExpiresAt is when the key stops working. Nil means it lives until it
	// is revoked. A time that is not in the future is ErrExpiryPast.
	ExpiresAt *time.Time
	// Scopes are what the key may do (auth.KeyScopes). Empty means every
	// scope (auth.ScopeAll). An unknown scope is ErrInvalidKeyScopes.
	Scopes []string
}

// ErrInvalidKeyScopes means the scopes asked for a new key name a scope
// that does not exist.
var ErrInvalidKeyScopes = auth.ErrInvalidKeyScopes

// MaxKeyName bounds the name of a key, in characters.
const MaxKeyName = 100

// ErrKeyName means the name asked for a new key is longer than MaxKeyName.
var ErrKeyName = errors.New("tenant: the key name is longer than 100 characters")

// ErrExpiryPast means the expiry asked for a new key is not in the future.
var ErrExpiryPast = errors.New("tenant: the key expiry is not in the future")

// apiKeyCols are the columns of an APIKey, in the order of scanAPIKey.
const apiKeyCols = `id, coalesce(name, ''), key_prefix, created_at, last_used_at, revoked_at, expires_at, scopes`

func scanAPIKey(r pgx.Row) (APIKey, error) {
	var k APIKey
	err := r.Scan(&k.ID, &k.Name, &k.Prefix, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt, &k.ExpiresAt, &k.Scopes)
	return k, err
}

// revokeTokensOfKey revokes the user tokens the key minted that are still
// valid. LookupKey refuses them as soon as the key is revoked; this states
// it on each token.
const revokeTokensOfKey = `UPDATE ohs_core.user_tokens SET revoked_at = now()
	WHERE minted_by_key = $1 AND revoked_at IS NULL`

// TenantSummary is a tenant with its count of active API keys.
type TenantSummary struct {
	Tenant
	ActiveKeys int
	// DeletingAt is when the tenant's deletion was asked; nil for a tenant
	// in use.
	DeletingAt *time.Time
}

// selectTenantSummary selects tenants with their count of active keys.
const selectTenantSummary = `SELECT t.id, t.name, t.created_at, t.admin,
	(SELECT count(*) FROM ohs_core.api_keys k WHERE k.tenant_id = t.id AND k.revoked_at IS NULL
		AND (k.expires_at IS NULL OR k.expires_at > now())),
	t.deleting_at
	FROM ohs_core.tenants t`

func scanTenantSummary(r pgx.CollectableRow) (TenantSummary, error) {
	var t TenantSummary
	err := r.Scan(&t.ID, &t.Name, &t.CreatedAt, &t.Admin, &t.ActiveKeys, &t.DeletingAt)
	return t, err
}

// ListTenants lists every tenant, oldest first.
func (s *Store) ListTenants(ctx context.Context) ([]TenantSummary, error) {
	rows, err := s.pool.Query(ctx, selectTenantSummary+` ORDER BY t.created_at, t.id`)
	if err != nil {
		return nil, fmt.Errorf("tenant: list tenants: %w", err)
	}
	return pgx.CollectRows(rows, scanTenantSummary)
}

// ListTenantsPage pages through every tenant, oldest first, with the cursor
// of ListUsers. The returned cursor is empty on the last page. limit <= 0
// means 100; it is capped at 1000.
func (s *Store) ListTenantsPage(ctx context.Context, cursor string, limit int) ([]TenantSummary, string, error) {
	if limit <= 0 {
		limit = defaultListLimit
	}
	limit = min(limit, maxListLimit)
	afterTime, afterID := time.Time{}, uuid.Nil
	if cursor != "" {
		var err error
		if afterTime, afterID, err = decodeCursor(cursor); err != nil {
			return nil, "", err
		}
	}
	rows, err := s.pool.Query(ctx, selectTenantSummary+`
		WHERE (t.created_at, t.id) > ($1, $2) ORDER BY t.created_at, t.id LIMIT $3`, afterTime, afterID, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("tenant: list tenants: %w", err)
	}
	out, err := pgx.CollectRows(rows, scanTenantSummary)
	if err != nil {
		return nil, "", fmt.Errorf("tenant: list tenants: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = encodeCursor(last.CreatedAt, last.ID)
	}
	return out, next, nil
}

// GetTenantSummary returns one tenant with its count of active keys. An
// unknown id is ErrNotFound.
func (s *Store) GetTenantSummary(ctx context.Context, tenantID uuid.UUID) (TenantSummary, error) {
	rows, err := s.pool.Query(ctx, selectTenantSummary+` WHERE t.id = $1`, tenantID)
	if err != nil {
		return TenantSummary{}, fmt.Errorf("tenant: get tenant: %w", err)
	}
	t, err := pgx.CollectExactlyOneRow(rows, scanTenantSummary)
	if errors.Is(err, pgx.ErrNoRows) {
		return TenantSummary{}, ErrNotFound
	}
	if err != nil {
		return TenantSummary{}, fmt.Errorf("tenant: get tenant: %w", err)
	}
	return t, nil
}

// CreateKey adds an API key to an existing tenant, for rotation: deploy the
// new key, then revoke the old one. The plaintext key is returned once.
func (s *Store) CreateKey(ctx context.Context, tenantID uuid.UUID) (string, error) {
	full, _, err := s.CreateKeyInfo(ctx, tenantID)
	return full, err
}

// CreateKeyInfo is CreateKey that also describes the new key.
func (s *Store) CreateKeyInfo(ctx context.Context, tenantID uuid.UUID) (string, APIKey, error) {
	return s.createKey(ctx, tenantID, KeyOptions{}, nil)
}

// CreateKeyWith is CreateKeyInfo with options (an expiry, scopes).
func (s *Store) CreateKeyWith(ctx context.Context, tenantID uuid.UUID, o KeyOptions) (string, APIKey, error) {
	return s.createKey(ctx, tenantID, o, nil)
}

// CreateKeyAudited is CreateKeyInfo that records ev in the audit log in the
// same transaction, for the tenant and with the new key's id and prefix added
// to its detail: a failed audit write leaves no key behind.
func (s *Store) CreateKeyAudited(ctx context.Context, tenantID uuid.UUID, ev audit.Event) (string, APIKey, error) {
	return s.createKey(ctx, tenantID, KeyOptions{}, &ev)
}

// CreateKeyAuditedWith is CreateKeyAudited with options (an expiry, scopes).
func (s *Store) CreateKeyAuditedWith(ctx context.Context, tenantID uuid.UUID, o KeyOptions, ev audit.Event) (string, APIKey, error) {
	return s.createKey(ctx, tenantID, o, &ev)
}

func (s *Store) createKey(ctx context.Context, tenantID uuid.UUID, o KeyOptions, ev *audit.Event) (string, APIKey, error) {
	if o.ExpiresAt != nil && !o.ExpiresAt.After(time.Now()) {
		return "", APIKey{}, ErrExpiryPast
	}
	name := strings.TrimSpace(o.Name)
	if utf8.RuneCountInString(name) > MaxKeyName {
		return "", APIKey{}, ErrKeyName
	}
	scopes, err := auth.NormalizeKeyScopes(o.Scopes)
	if err != nil {
		return "", APIKey{}, err
	}
	full, hash, err := auth.NewSecret(auth.PrefixSecretKey)
	if err != nil {
		return "", APIKey{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", APIKey{}, fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := lockTenantInUse(ctx, tx, tenantID); err != nil {
		return "", APIKey{}, err
	}
	k := APIKey{Name: name, Prefix: full[:keyPrefixLen]}
	err = tx.QueryRow(ctx,
		`INSERT INTO ohs_core.api_keys (tenant_id, key_prefix, key_hash, expires_at, scopes, name)
		 VALUES ($1, $2, $3, $4::timestamptz, $5, nullif($6, ''))
		 RETURNING id, created_at, expires_at, scopes`,
		tenantID, k.Prefix, hash, o.ExpiresAt, scopes, name).Scan(&k.ID, &k.CreatedAt, &k.ExpiresAt, &k.Scopes)
	if err != nil {
		return "", APIKey{}, fmt.Errorf("tenant: create key: %w", err)
	}
	if ev != nil {
		if err := audit.Record(ctx, tx, keyEvent(*ev, tenantID, k)); err != nil {
			return "", APIKey{}, err
		}
	}
	if err := commit(ctx, tx); err != nil {
		return "", APIKey{}, err
	}
	return full, k, nil
}

// RevokeKeyByID revokes one API key of the tenant by its id, and the user
// tokens it minted. An id of no key of the tenant is ErrNotFound; revoking an
// already revoked key succeeds.
func (s *Store) RevokeKeyByID(ctx context.Context, tenantID, keyID uuid.UUID) error {
	_, err := s.revokeKeyByID(ctx, tenantID, keyID, nil)
	return err
}

// RevokeKeyAudited is RevokeKeyByID that returns the key and records ev in
// the audit log in the same transaction, for the tenant and with the key's id
// and prefix added to its detail: a failed audit write leaves the key as it
// was. Revoking a revoked key succeeds and is recorded again.
func (s *Store) RevokeKeyAudited(ctx context.Context, tenantID, keyID uuid.UUID, ev audit.Event) (APIKey, error) {
	return s.revokeKeyByID(ctx, tenantID, keyID, &ev)
}

func (s *Store) revokeKeyByID(ctx context.Context, tenantID, keyID uuid.UUID, ev *audit.Event) (APIKey, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return APIKey{}, fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	k, err := scanAPIKey(tx.QueryRow(ctx,
		`UPDATE ohs_core.api_keys SET revoked_at = coalesce(revoked_at, now()) WHERE tenant_id = $1 AND id = $2
		 RETURNING `+apiKeyCols,
		tenantID, keyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return APIKey{}, ErrNotFound
	}
	if err != nil {
		return APIKey{}, fmt.Errorf("tenant: revoke: %w", err)
	}
	if _, err := tx.Exec(ctx, revokeTokensOfKey, k.ID); err != nil {
		return APIKey{}, fmt.Errorf("tenant: revoke tokens of key: %w", err)
	}
	if ev != nil {
		if err := audit.Record(ctx, tx, keyEvent(*ev, tenantID, k)); err != nil {
			return APIKey{}, err
		}
	}
	if err := commit(ctx, tx); err != nil {
		return APIKey{}, err
	}
	return k, nil
}

// keyEvent is ev recorded for tenantID, with the key's id, prefix and scopes
// added to a copy of its detail. The prefix is the one ListKeys shows followed by
// "...", as `ohs admin` writes it; the key itself never reaches the log.
func keyEvent(ev audit.Event, tenantID uuid.UUID, k APIKey) audit.Event {
	detail := make(map[string]any, len(ev.Detail)+2)
	maps.Copy(detail, ev.Detail)
	detail["key_id"] = k.ID.String()
	detail["key_prefix"] = k.Prefix + "..."
	detail["scopes"] = k.Scopes
	if k.Name != "" {
		detail["key_name"] = k.Name
	}
	ev.Tenant, ev.Detail = tenantID, detail
	return ev
}

// ListKeys lists the API keys of a tenant, revoked ones included, oldest
// first. An unknown tenant is ErrNotFound.
func (s *Store) ListKeys(ctx context.Context, tenantID uuid.UUID) ([]APIKey, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+apiKeyCols+` FROM ohs_core.api_keys
		 WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant: list keys: %w", err)
	}
	keys, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (APIKey, error) { return scanAPIKey(r) })
	if err != nil || len(keys) > 0 {
		return keys, err
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ohs_core.tenants WHERE id = $1)`, tenantID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("tenant: list keys: %w", err)
	}
	if !exists {
		return nil, ErrNotFound
	}
	return keys, nil
}

// RevokeKeyByPrefix revokes one API key of the tenant, named by the prefix
// ListKeys shows or by the whole key. A prefix matching no key of the tenant
// is ErrNotFound, one matching several is ErrAmbiguousPrefix. Revoking an
// already revoked key succeeds. The user tokens the key minted are revoked
// with it.
func (s *Store) RevokeKeyByPrefix(ctx context.Context, tenantID uuid.UUID, key string) error {
	if len(key) > keyPrefixLen {
		return s.RevokeKey(ctx, tenantID, auth.Hash(key))
	}
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM ohs_core.api_keys WHERE tenant_id = $1 AND key_prefix = $2`,
		tenantID, key).Scan(&n); err != nil {
		return fmt.Errorf("tenant: revoke: %w", err)
	}
	switch {
	case n == 0:
		return ErrNotFound
	case n > 1:
		return ErrAmbiguousPrefix
	}
	var id uuid.UUID
	err := s.pool.QueryRow(ctx,
		`UPDATE ohs_core.api_keys SET revoked_at = coalesce(revoked_at, now()) WHERE tenant_id = $1 AND key_prefix = $2
		 RETURNING id`,
		tenantID, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("tenant: revoke: %w", err)
	}
	if _, err := s.pool.Exec(ctx, revokeTokensOfKey, id); err != nil {
		return fmt.Errorf("tenant: revoke tokens of key: %w", err)
	}
	return nil
}
