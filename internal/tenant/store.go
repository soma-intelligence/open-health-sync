// SPDX-License-Identifier: AGPL-3.0-only

// Package tenant stores tenants, API keys, end users, user tokens and idempotency
// records. It is the only package that touches the ohs_core auth tables.
package tenant

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/audit"
	"github.com/soma-intelligence/open-health-sync/internal/auth"
	"github.com/soma-intelligence/open-health-sync/internal/pgtext"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

var (
	// ErrNotFound means the row does not exist or belongs to another tenant.
	ErrNotFound = errors.New("tenant: not found")
	// ErrConflict means a uniqueness rule was hit (for example a duplicate external ref).
	ErrConflict = errors.New("tenant: conflict")
	// ErrInvalidCursor means a list cursor could not be decoded.
	ErrInvalidCursor = errors.New("tenant: invalid cursor")
	// ErrInvalidScopes means a token was requested with no scope or an unknown one.
	ErrInvalidScopes = errors.New("tenant: invalid scopes")
	// ErrTTLTooLong means the requested token lifetime exceeds the maximum for its scopes.
	ErrTTLTooLong = errors.New("tenant: ttl too long")
	// ErrIdempotencyMismatch means an Idempotency-Key was reused with a different request.
	ErrIdempotencyMismatch = errors.New("tenant: idempotency key reused with a different request")
	// ErrIdempotencyInProgress means another call with the same key is still running (API: 409).
	ErrIdempotencyInProgress = errors.New("tenant: idempotent request in progress")
	// ErrIdempotencyKeyInvalid means the key is empty, longer than 255 bytes,
	// or not text Postgres stores (invalid UTF-8 or a NUL).
	ErrIdempotencyKeyInvalid = errors.New("tenant: invalid idempotency key")
	// ErrTTLInvalid means a positive token lifetime shorter than one second.
	ErrTTLInvalid = errors.New("tenant: ttl too short")
	// ErrSetupDone means the instance already has a tenant, so the first-run
	// setup is closed (API: 409).
	ErrSetupDone = errors.New("tenant: setup already done")
)

// Token lifetimes.
const (
	DefaultTokenTTL   = time.Hour
	MaxTokenTTL       = 24 * time.Hour
	MaxReadTokenTTL   = 2592000 * time.Second // 30 days, tokens whose only scope is read
	idempotencyTTL    = 24 * time.Hour
	pendingTakeover   = 5 * time.Minute
	maxIdempotencyKey = 255
	touchEvery        = time.Minute
	keyPrefixLen      = auth.KeyPrefixLen
	maxListLimit      = 1000
	defaultListLimit  = 100
)

// Tenant is one customer of the deployment.
type Tenant struct {
	ID        uuid.UUID
	Name      string
	CreatedAt time.Time
	// Admin marks the instance admin tenant: its API keys may change
	// instance-wide settings (the /v1/admin routes). The first tenant of an
	// instance is the admin.
	Admin bool
}

// User is an end user of a tenant.
type User struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	ExternalRef string
	Status      string
	CreatedAt   time.Time
	// Timezone is the user's IANA time zone, "" when none is known: the zone
	// of the local day of a sample that carries none of its own.
	Timezone string
	// TimezoneSource says where Timezone came from: TimezoneExplicit (set
	// through the API) or TimezoneLearnt (taken by the ETL from a device
	// upload that carried a zone). "" when Timezone is.
	TimezoneSource string
	// Synthetic marks a demo user whose data is generated, never a real
	// person: its records carry metadata synthetic=true and it is counted
	// apart from real users.
	Synthetic bool
}

// The values of User.TimezoneSource.
const (
	TimezoneExplicit = "explicit"
	TimezoneLearnt   = "learnt"
)

// ErrInvalidTimezone is a time zone that is not an IANA name this host knows.
var ErrInvalidTimezone = errors.New("tenant: not an IANA time zone name")

// ValidTimezone reports whether name is an IANA time zone name
// (time.LoadLocation takes it). "Local", the server's own zone, is not one.
func ValidTimezone(name string) bool {
	if name == "" || name == "Local" {
		return false
	}
	_, err := time.LoadLocation(name)
	return err == nil
}

// userColumns is what scanUser reads, from ohs_core.end_users without an
// alias. synthetic is read through to_jsonb so a schema before migration
// 0063 (an instance upgraded from a release without the vault seals on one)
// still reads users: no column there is a real user.
const userColumns = `id, tenant_id, coalesce(external_ref, ''), status, created_at,
	coalesce(timezone, ''), coalesce(timezone_source, ''),
	coalesce((to_jsonb(end_users) ->> 'synthetic')::boolean, false)`

// Store is the Postgres backed tenant store.
type Store struct {
	pool  *pgxpool.Pool
	vault *vault.Vault
}

// New wraps an open pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// WithVault returns a copy of the store that gives every user it creates
// keys, in the transaction that creates them. Without a vault a user is
// created with none, and gets them at the next start of a process that can
// open keys.
func (s *Store) WithVault(v *vault.Vault) *Store {
	c := *s
	c.vault = v
	return &c
}

// Vault is the vault of WithVault, nil without one.
func (s *Store) Vault() *vault.Vault { return s.vault }

// Pool exposes the pool for tests and sibling stores.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// CreateTenant creates a tenant with its first API key. The plaintext key is
// returned once and never stored.
func (s *Store) CreateTenant(ctx context.Context, name string) (Tenant, string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Tenant{}, "", fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	t, full, _, err := insertTenant(ctx, tx, name)
	if err != nil {
		return Tenant{}, "", err
	}
	if err := commit(ctx, tx); err != nil {
		return Tenant{}, "", err
	}
	return t, full, nil
}

// CreateTenantAudited is CreateTenant that also describes the first key and
// records ev in the audit log in the same transaction, for the new tenant and
// with the key's id and prefix added to its detail: a failed audit write
// leaves no tenant behind. The new tenant is an instance admin only when it
// is the instance's first.
func (s *Store) CreateTenantAudited(ctx context.Context, name string, ev audit.Event) (Tenant, string, APIKey, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Tenant{}, "", APIKey{}, fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	t, full, k, err := insertTenant(ctx, tx, name)
	if err != nil {
		return Tenant{}, "", APIKey{}, err
	}
	if err := audit.Record(ctx, tx, keyEvent(ev, t.ID, k)); err != nil {
		return Tenant{}, "", APIKey{}, err
	}
	if err := commit(ctx, tx); err != nil {
		return Tenant{}, "", APIKey{}, err
	}
	return t, full, k, nil
}

// EnsureTenant returns the oldest tenant named name, creating it with a first
// API key when none exists. The plaintext key is non-empty only when the
// tenant was created by this call. Concurrent callers (several instances
// starting at once) are serialized by an advisory lock on the name, so one
// tenant is created.
func (s *Store) EnsureTenant(ctx context.Context, name string) (Tenant, string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Tenant{}, "", fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ohs_core.tenants:' || $1, 0))`, name); err != nil {
		return Tenant{}, "", fmt.Errorf("tenant: lock name: %w", err)
	}
	var t Tenant
	err = tx.QueryRow(ctx,
		`SELECT id, name, created_at, admin FROM ohs_core.tenants WHERE name = $1 ORDER BY created_at, id LIMIT 1`, name,
	).Scan(&t.ID, &t.Name, &t.CreatedAt, &t.Admin)
	if err == nil {
		return t, "", nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, "", fmt.Errorf("tenant: find tenant: %w", err)
	}
	t, full, _, err := insertTenant(ctx, tx, name)
	if err != nil {
		return Tenant{}, "", err
	}
	if err := commit(ctx, tx); err != nil {
		return Tenant{}, "", err
	}
	return t, full, nil
}

// tenantCreationLock is the advisory lock key that serializes every tenant
// creation with CreateFirstTenant, across every instance sharing the
// database: the first-run check never misses a tenant being created by
// another path (`ohs admin`, the bootstrap tenant).
const tenantCreationLock = "ohs_core.tenant-creation"

// CreateFirstTenant creates a tenant with its first API key only while the
// instance has no tenant at all, and ErrSetupDone otherwise. Concurrent
// callers are serialized by an advisory lock, so exactly one of them creates
// it. When ev is not nil it is recorded in the audit log in the same
// transaction, for the new tenant and with the key's prefix in its detail:
// a failed audit write leaves no tenant behind. The plaintext key is
// returned once and never stored.
func (s *Store) CreateFirstTenant(ctx context.Context, name string, ev *audit.Event) (Tenant, string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Tenant{}, "", fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := lockTenantCreation(ctx, tx); err != nil {
		return Tenant{}, "", err
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ohs_core.tenants)`).Scan(&exists); err != nil {
		return Tenant{}, "", fmt.Errorf("tenant: count tenants: %w", err)
	}
	if exists {
		return Tenant{}, "", ErrSetupDone
	}
	t, full, _, err := insertTenant(ctx, tx, name)
	if err != nil {
		return Tenant{}, "", err
	}
	if ev != nil {
		e := *ev
		e.Tenant = t.ID
		e.Detail = map[string]any{"key_prefix": full[:keyPrefixLen] + "..."}
		if err := audit.Record(ctx, tx, e); err != nil {
			return Tenant{}, "", err
		}
	}
	if err := commit(ctx, tx); err != nil {
		return Tenant{}, "", err
	}
	return t, full, nil
}

// SetAdmin marks the tenant as the instance admin, or clears the mark. An
// unknown tenant is ErrNotFound. Several tenants may be admins.
func (s *Store) SetAdmin(ctx context.Context, tenantID uuid.UUID, admin bool) error {
	tag, err := s.pool.Exec(ctx, `UPDATE ohs_core.tenants SET admin = $2 WHERE id = $1`, tenantID, admin)
	if err != nil {
		return fmt.Errorf("tenant: set admin: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// GetTenant returns one tenant. An unknown id is ErrNotFound.
func (s *Store) GetTenant(ctx context.Context, tenantID uuid.UUID) (Tenant, error) {
	var t Tenant
	err := s.pool.QueryRow(ctx, `SELECT id, name, created_at, admin FROM ohs_core.tenants WHERE id = $1`, tenantID).
		Scan(&t.ID, &t.Name, &t.CreatedAt, &t.Admin)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	if err != nil {
		return Tenant{}, fmt.Errorf("tenant: get tenant: %w", err)
	}
	return t, nil
}

// HasTenants reports whether the instance has at least one tenant.
func (s *Store) HasTenants(ctx context.Context) (bool, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ohs_core.tenants)`).Scan(&exists); err != nil {
		return false, fmt.Errorf("tenant: count tenants: %w", err)
	}
	return exists, nil
}

// lockTenantCreation takes the transaction's tenant creation lock. Advisory
// locks stack within a session, so taking it twice in one transaction is fine.
func lockTenantCreation(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantCreationLock); err != nil {
		return fmt.Errorf("tenant: lock tenant creation: %w", err)
	}
	return nil
}

// insertTenant creates a tenant and its first API key, and describes the
// key. The first tenant of the instance is its admin: creations are
// serialized by the tenant creation lock, so exactly one tenant is ever
// created first.
func insertTenant(ctx context.Context, tx pgx.Tx, name string) (Tenant, string, APIKey, error) {
	if err := lockTenantCreation(ctx, tx); err != nil {
		return Tenant{}, "", APIKey{}, err
	}
	full, hash, err := auth.NewSecret(auth.PrefixSecretKey)
	if err != nil {
		return Tenant{}, "", APIKey{}, err
	}
	var t Tenant
	if err := tx.QueryRow(ctx,
		`INSERT INTO ohs_core.tenants (name, admin) VALUES ($1, NOT EXISTS (SELECT 1 FROM ohs_core.tenants))
		 RETURNING id, name, created_at, admin`, name,
	).Scan(&t.ID, &t.Name, &t.CreatedAt, &t.Admin); err != nil {
		return Tenant{}, "", APIKey{}, fmt.Errorf("tenant: insert tenant: %w", err)
	}
	k := APIKey{Prefix: full[:keyPrefixLen]}
	if err := tx.QueryRow(ctx,
		`INSERT INTO ohs_core.api_keys (tenant_id, key_prefix, key_hash) VALUES ($1, $2, $3)
		 RETURNING id, created_at, scopes`,
		t.ID, k.Prefix, hash,
	).Scan(&k.ID, &k.CreatedAt, &k.Scopes); err != nil {
		return Tenant{}, "", APIKey{}, fmt.Errorf("tenant: insert key: %w", err)
	}
	return t, full, k, nil
}

// CreateUser adds an end user, with its keys when the store has a vault: a
// user whose keys cannot be made is not created. An empty externalRef is
// stored as NULL, so unreferenced users never collide.
func (s *Store) CreateUser(ctx context.Context, tenantID uuid.UUID, externalRef string) (User, error) {
	return s.CreateUserIn(ctx, tenantID, externalRef, "")
}

// CreateUserIn is CreateUser for a user whose time zone the caller knows:
// timezone is an IANA name, stored as the user's explicit zone, or "" for
// none. A name that is not a zone is ErrInvalidTimezone.
func (s *Store) CreateUserIn(ctx context.Context, tenantID uuid.UUID, externalRef, timezone string) (User, error) {
	return s.CreateUserWith(ctx, tenantID, NewUser{ExternalRef: externalRef, Timezone: timezone})
}

// NewUser is what CreateUserWith creates.
type NewUser struct {
	ExternalRef string
	Timezone    string
	// Synthetic creates a demo user whose data is generated.
	Synthetic bool
}

// CreateUserWith is CreateUserIn with every field of a new user.
func (s *Store) CreateUserWith(ctx context.Context, tenantID uuid.UUID, n NewUser) (User, error) {
	externalRef, timezone := n.ExternalRef, n.Timezone
	var ref, zone *string
	if externalRef != "" {
		ref = &externalRef
	}
	if timezone != "" {
		if !ValidTimezone(timezone) {
			return User{}, ErrInvalidTimezone
		}
		zone = &timezone
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return User{}, fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// The column is named only for a synthetic user, so a real one is
	// created on a schema before migration 0063 too.
	insert := `INSERT INTO ohs_core.end_users (tenant_id, external_ref, timezone, timezone_source)
		 VALUES ($1, $2, $3, CASE WHEN $3::text IS NOT NULL THEN 'explicit' END)
		 RETURNING ` + userColumns
	args := []any{tenantID, ref, zone}
	if n.Synthetic {
		insert = `INSERT INTO ohs_core.end_users (tenant_id, external_ref, timezone, timezone_source, synthetic)
		 VALUES ($1, $2, $3, CASE WHEN $3::text IS NOT NULL THEN 'explicit' END, true)
		 RETURNING ` + userColumns
	}
	row := tx.QueryRow(ctx, insert, args...)
	u, err := scanUser(row)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return User{}, ErrConflict
		case "23503":
			return User{}, ErrNotFound
		}
	}
	if err != nil {
		return User{}, err
	}
	if s.vault != nil {
		if err := s.vault.EnsureUser(ctx, tx, tenantID, u.ID); err != nil {
			return User{}, fmt.Errorf("tenant: user keys: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, fmt.Errorf("tenant: commit: %w", err)
	}
	return u, nil
}

// GetUser returns a user of the tenant. A user of another tenant is ErrNotFound.
func (s *Store) GetUser(ctx context.Context, tenantID, userID uuid.UUID) (User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx,
		`SELECT `+userColumns+`
		 FROM ohs_core.end_users WHERE tenant_id = $1 AND id = $2`, tenantID, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// SetUserTimezone sets the time zone of an active user of the tenant, as the
// developer's explicit choice, and returns the user. timezone is an IANA
// name; "" clears the zone, explicit or learnt, and the ETL may then learn
// one again from the user's device uploads. A name that is not a zone is
// ErrInvalidTimezone; a user of another tenant, or one being deleted, is
// ErrNotFound.
//
// The zone applies to what the ETL writes from then on. Stored samples keep
// the day they were attributed to.
func (s *Store) SetUserTimezone(ctx context.Context, tenantID, userID uuid.UUID, timezone string) (User, error) {
	var zone *string
	if timezone != "" {
		if !ValidTimezone(timezone) {
			return User{}, ErrInvalidTimezone
		}
		zone = &timezone
	}
	u, err := scanUser(s.pool.QueryRow(ctx,
		`UPDATE ohs_core.end_users
		 SET timezone = $3, timezone_source = CASE WHEN $3::text IS NOT NULL THEN 'explicit' END,
		     timezone_seen_at = NULL
		 WHERE tenant_id = $1 AND id = $2 AND status = 'active'
		 RETURNING `+userColumns, tenantID, userID, zone))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("tenant: set user time zone: %w", err)
	}
	return u, nil
}

// GetActiveUser is GetUser for the API: a user being deleted is ErrNotFound.
func (s *Store) GetActiveUser(ctx context.Context, tenantID, userID uuid.UUID) (User, error) {
	u, err := s.GetUser(ctx, tenantID, userID)
	if err != nil {
		return User{}, err
	}
	if u.Status != "active" {
		return User{}, ErrNotFound
	}
	return u, nil
}

// EnsureUser returns the tenant's user with this external ref, creating it
// when none exists, and whether this call created it. A user with that ref
// being deleted is ErrConflict: the ref is free again once the deletion ends.
func (s *Store) EnsureUser(ctx context.Context, tenantID uuid.UUID, externalRef string) (User, bool, error) {
	if externalRef == "" {
		return User{}, false, errors.New("tenant: EnsureUser needs an external ref")
	}
	find := func() (User, error) {
		return scanUser(s.pool.QueryRow(ctx,
			`SELECT `+userColumns+`
			 FROM ohs_core.end_users WHERE tenant_id = $1 AND external_ref = $2`, tenantID, externalRef))
	}
	u, err := find()
	if errors.Is(err, pgx.ErrNoRows) {
		u, err = s.CreateUser(ctx, tenantID, externalRef)
		if err == nil {
			return u, true, nil
		}
		if !errors.Is(err, ErrConflict) {
			return User{}, false, err
		}
		u, err = find() // created by a concurrent call
	}
	if err != nil {
		return User{}, false, fmt.Errorf("tenant: find user: %w", err)
	}
	if u.Status != "active" {
		return User{}, false, ErrConflict
	}
	return u, false, nil
}

// MarkSynthetic marks an active user of the tenant synthetic and returns it.
// The mark is one way: nothing turns a synthetic user back into a real one.
func (s *Store) MarkSynthetic(ctx context.Context, tenantID, userID uuid.UUID) (User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx,
		`UPDATE ohs_core.end_users SET synthetic = true
		 WHERE tenant_id = $1 AND id = $2 AND status = 'active'
		 RETURNING `+userColumns, tenantID, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// UserFilter narrows ListUsers. The zero value keeps every user.
type UserFilter struct {
	ExternalRef string // exact match; empty means no filter
}

// ListUsers pages through a tenant's active users, oldest first. A user being
// deleted is not listed. The returned cursor is empty on the last page.
// limit <= 0 means 100; it is capped at 1000. A filter with an ExternalRef
// keeps only the user whose external_ref is exactly that.
func (s *Store) ListUsers(ctx context.Context, tenantID uuid.UUID, f UserFilter, cursor string, limit int) ([]User, string, error) {
	if limit <= 0 {
		limit = defaultListLimit
	}
	limit = min(limit, maxListLimit)

	afterTime := time.Time{}
	afterID := uuid.Nil
	if cursor != "" {
		var err error
		if afterTime, afterID, err = decodeCursor(cursor); err != nil {
			return nil, "", err
		}
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+userColumns+`
		 FROM ohs_core.end_users
		 WHERE tenant_id = $1 AND status = 'active' AND (created_at, id) > ($2, $3)
		   AND ($5 = '' OR external_ref = $5)
		 ORDER BY created_at, id LIMIT $4`,
		tenantID, afterTime, afterID, limit+1, f.ExternalRef)
	if err != nil {
		return nil, "", fmt.Errorf("tenant: list users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("tenant: list users: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = encodeCursor(last.CreatedAt, last.ID)
	}
	return out, next, nil
}

func encodeCursor(t time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(t.UTC().Format(time.RFC3339Nano) + "|" + id.String()))
}

func decodeCursor(c string) (time.Time, uuid.UUID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, uuid.Nil, ErrInvalidCursor
	}
	ts, idStr, ok := strings.Cut(string(raw), "|")
	if !ok {
		return time.Time{}, uuid.Nil, ErrInvalidCursor
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, uuid.Nil, ErrInvalidCursor
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return time.Time{}, uuid.Nil, ErrInvalidCursor
	}
	return t, id, nil
}

type scanner interface{ Scan(dest ...any) error }

func scanUser(r scanner) (User, error) {
	var u User
	err := r.Scan(&u.ID, &u.TenantID, &u.ExternalRef, &u.Status, &u.CreatedAt, &u.Timezone, &u.TimezoneSource,
		&u.Synthetic)
	return u, err
}

// MintUserToken issues an opaque ohs_ut_ token for an active user of the tenant.
// ttl <= 0 means one hour. Scopes must be a non-empty subset of upload, connect,
// read. The lifetime is capped at 24 hours, or 30 days when read is the only scope.
func (s *Store) MintUserToken(ctx context.Context, tenantID, userID uuid.UUID, scopes []string, ttl time.Duration) (string, time.Time, error) {
	return s.MintUserTokenBy(ctx, tenantID, userID, scopes, ttl, nil)
}

// MintUserTokenBy is MintUserToken that remembers the API key that minted
// the token (mintedBy, its id): revoking that key revokes the token. Nil
// ties the token to no key.
func (s *Store) MintUserTokenBy(ctx context.Context, tenantID, userID uuid.UUID, scopes []string, ttl time.Duration, mintedBy *uuid.UUID) (string, time.Time, error) {
	scopes, err := normalizeScopes(scopes)
	if err != nil {
		return "", time.Time{}, err
	}
	if ttl > 0 && ttl < time.Second {
		return "", time.Time{}, ErrTTLInvalid
	}
	if ttl <= 0 {
		ttl = DefaultTokenTTL
	}
	limit := MaxTokenTTL
	if len(scopes) == 1 && scopes[0] == string(auth.UserRead) {
		limit = MaxReadTokenTTL
	}
	if ttl > limit {
		return "", time.Time{}, ErrTTLTooLong
	}

	full, hash, err := auth.NewSecret(auth.PrefixUserToken)
	if err != nil {
		return "", time.Time{}, err
	}
	var exp time.Time
	err = s.pool.QueryRow(ctx,
		`INSERT INTO ohs_core.user_tokens (hash, tenant_id, user_id, scopes, expires_at, minted_by_key)
		 SELECT $1, u.tenant_id, u.id, $4, now() + $5::interval, $6::uuid
		 FROM ohs_core.end_users u
		 WHERE u.tenant_id = $2 AND u.id = $3 AND u.status = 'active'
		 RETURNING expires_at`,
		hash, tenantID, userID, scopes, fmt.Sprintf("%d microseconds", ttl.Microseconds()), mintedBy,
	).Scan(&exp)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, ErrNotFound
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("tenant: mint token: %w", err)
	}
	return full, exp.UTC(), nil
}

func normalizeScopes(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, ErrInvalidScopes
	}
	var out []string
	for _, sc := range in {
		switch auth.Scope(sc) {
		case auth.UserUpload, auth.UserConnect, auth.UserRead:
		default:
			return nil, ErrInvalidScopes
		}
		if !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	return out, nil
}

// LookupKey resolves the hash of an API key or user token. It satisfies auth.Lookup.
// The Principal carries the scopes of the key, or of the key that minted the token.
// Unknown, revoked and expired secrets, tokens minted by a key that is revoked or
// expired, and tokens of users being deleted, return auth.ErrUnauthenticated.
func (s *Store) LookupKey(ctx context.Context, hash string) (auth.Principal, error) {
	var (
		tenantID uuid.UUID
		keyID    uuid.UUID
		stale    bool
		admin    bool
		granted  []string
	)
	err := s.pool.QueryRow(ctx,
		`SELECT k.tenant_id, k.id,
		        k.last_used_at IS NULL OR k.last_used_at < now() - $2::interval, t.admin, k.scopes
		 FROM ohs_core.api_keys k JOIN ohs_core.tenants t ON t.id = k.tenant_id
		 WHERE k.key_hash = $1 AND k.revoked_at IS NULL
		   AND (k.expires_at IS NULL OR k.expires_at > now())`,
		hash, fmt.Sprintf("%d microseconds", touchEvery.Microseconds()),
	).Scan(&tenantID, &keyID, &stale, &admin, &granted)
	if err == nil {
		if stale {
			// Best effort, and at most once a minute per key.
			if _, terr := s.pool.Exec(ctx, `UPDATE ohs_core.api_keys SET last_used_at = now() WHERE key_hash = $1`, hash); terr != nil {
				slog.DebugContext(ctx, "tenant: touch api key", "error", terr)
			}
		}
		return auth.Principal{TenantID: tenantID, KeyID: keyID.String(), Admin: admin, KeyScopes: granted}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return auth.Principal{}, fmt.Errorf("tenant: lookup key: %w", err)
	}

	var (
		userID uuid.UUID
		scopes []string
	)
	err = s.pool.QueryRow(ctx,
		`SELECT t.tenant_id, t.user_id, t.scopes,
		        (SELECT k.scopes FROM ohs_core.api_keys k WHERE k.id = t.minted_by_key)
		 FROM ohs_core.user_tokens t
		 JOIN ohs_core.end_users u ON u.tenant_id = t.tenant_id AND u.id = t.user_id
		 WHERE t.hash = $1 AND t.revoked_at IS NULL AND t.expires_at > now() AND u.status = 'active'
		   AND NOT EXISTS (SELECT 1 FROM ohs_core.api_keys k
		                   WHERE k.id = t.minted_by_key
		                     AND (k.revoked_at IS NOT NULL OR k.expires_at <= now()))`,
		hash,
	).Scan(&tenantID, &userID, &scopes, &granted)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	if err != nil {
		return auth.Principal{}, fmt.Errorf("tenant: lookup token: %w", err)
	}
	// A token is held to the scopes of the key that minted it, read on each
	// request like the key's revocation and expiry. A token tied to no key
	// (minted from a shell, or before keys were remembered) has no such
	// limit: granted is nil.
	return auth.Principal{TenantID: tenantID, UserID: &userID, Scopes: scopes, KeyID: audit.TokenID(hash), KeyScopes: granted}, nil
}

// RevokeKey revokes an API key or user token of the tenant by hash. Revoking an
// already revoked secret succeeds; an unknown one, or another tenant's, is ErrNotFound.
// The user tokens a revoked key minted are revoked with it.
func (s *Store) RevokeKey(ctx context.Context, tenantID uuid.UUID, hash string) error {
	var id uuid.UUID
	err := s.pool.QueryRow(ctx,
		`UPDATE ohs_core.api_keys SET revoked_at = coalesce(revoked_at, now()) WHERE tenant_id = $1 AND key_hash = $2
		 RETURNING id`, tenantID, hash).Scan(&id)
	if err == nil {
		if _, err := s.pool.Exec(ctx, revokeTokensOfKey, id); err != nil {
			return fmt.Errorf("tenant: revoke tokens of key: %w", err)
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("tenant: revoke: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE ohs_core.user_tokens SET revoked_at = coalesce(revoked_at, now()) WHERE tenant_id = $1 AND hash = $2`,
		tenantID, hash)
	if err != nil {
		return fmt.Errorf("tenant: revoke: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// tokenIDLen is the length of a token id (audit.TokenID).
const tokenIDLen = 16

// ValidTokenID reports whether id has the form of a token id: the first 16
// hex characters of the token's hash, as the mint response and the audit log
// give it.
func ValidTokenID(id string) bool {
	if len(id) != tokenIDLen {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// RevokeUserToken revokes one token of the user, named by its token id. An
// id of no token of the user, or a user of another tenant, is ErrNotFound;
// revoking a revoked or expired token succeeds.
func (s *Store) RevokeUserToken(ctx context.Context, tenantID, userID uuid.UUID, tokenID string) error {
	if !ValidTokenID(tokenID) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE ohs_core.user_tokens SET revoked_at = coalesce(revoked_at, now())
		 WHERE tenant_id = $1 AND user_id = $2 AND left(hash, 16) = $3`,
		tenantID, userID, tokenID)
	if err != nil {
		return fmt.Errorf("tenant: revoke token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RevokeUserTokens revokes every token of the user that is still valid and
// returns how many. A user of another tenant, or none, is ErrNotFound.
func (s *Store) RevokeUserTokens(ctx context.Context, tenantID, userID uuid.UUID) (int64, error) {
	var n int64
	var exists bool
	err := s.pool.QueryRow(ctx,
		`WITH revoked AS (
		     UPDATE ohs_core.user_tokens SET revoked_at = now()
		     WHERE tenant_id = $1 AND user_id = $2 AND revoked_at IS NULL AND expires_at > now()
		     RETURNING 1)
		 SELECT (SELECT count(*) FROM revoked),
		        EXISTS (SELECT 1 FROM ohs_core.end_users WHERE tenant_id = $1 AND id = $2)`,
		tenantID, userID).Scan(&n, &exists)
	if err != nil {
		return 0, fmt.Errorf("tenant: revoke tokens: %w", err)
	}
	if !exists {
		return 0, ErrNotFound
	}
	return n, nil
}

// Refused is why LookupKey refuses a credential, for the audit log.
type Refused struct {
	// Tenant owns the credential. The nil id when the credential is unknown.
	Tenant uuid.UUID
	// Reason is "unknown", "revoked", "expired" or, for a token that is
	// neither but whose user is being deleted, "user_inactive".
	Reason string
	// KeyID is the id of a known API key, empty otherwise.
	KeyID string
}

// WhyRefused tells why the credential of this hash is refused: an API key
// or user token that is revoked or expired (itself, or the key that minted
// the token), or a token of a user who is no longer active, names its
// tenant; anything else is unknown. It is one read for the audit log, never
// part of a decision.
func (s *Store) WhyRefused(ctx context.Context, hash string) (Refused, error) {
	var (
		r                      Refused
		keyID                  *uuid.UUID
		revoked, expired, user bool
	)
	err := s.pool.QueryRow(ctx,
		`SELECT tenant_id, id, revoked_at IS NOT NULL, coalesce(expires_at <= now(), false), true
		 FROM ohs_core.api_keys WHERE key_hash = $1
		 UNION ALL
		 SELECT t.tenant_id, NULL::uuid,
		        t.revoked_at IS NOT NULL OR EXISTS (
		            SELECT 1 FROM ohs_core.api_keys k WHERE k.id = t.minted_by_key AND k.revoked_at IS NOT NULL),
		        t.expires_at <= now() OR EXISTS (
		            SELECT 1 FROM ohs_core.api_keys k WHERE k.id = t.minted_by_key AND k.expires_at <= now()),
		        EXISTS (SELECT 1 FROM ohs_core.end_users u
		                WHERE u.tenant_id = t.tenant_id AND u.id = t.user_id AND u.status = 'active')
		 FROM ohs_core.user_tokens t WHERE t.hash = $1
		 LIMIT 1`, hash).Scan(&r.Tenant, &keyID, &revoked, &expired, &user)
	if errors.Is(err, pgx.ErrNoRows) {
		return Refused{Reason: "unknown"}, nil
	}
	if err != nil {
		return Refused{}, fmt.Errorf("tenant: refused credential: %w", err)
	}
	switch {
	case revoked:
		r.Reason = "revoked"
	case expired || user:
		// Also a credential that became valid again since the lookup
		// refused it: there is no better word for it.
		r.Reason = "expired"
	default:
		r.Reason = "user_inactive"
	}
	if keyID != nil {
		r.KeyID = keyID.String()
	}
	return r, nil
}

// Idempotent runs do once per (tenant, key) within 24 hours and replays the stored
// status and body afterwards. requestHash fingerprints the request: the same key
// with another hash returns ErrIdempotencyMismatch (the API answers 422).
//
// Protocol: a short transaction claims the key with a pending row (status_code 0),
// the connection is released, do runs with no connection or lock held, and a second
// statement stores the result. A concurrent call with the same key while the first
// is running gets ErrIdempotencyInProgress (the API answers 409); a pending row
// older than 5 minutes is taken over, so a crashed caller does not block the key.
// An error from do, or a status of 500 and above, deletes the claim so a retry runs
// again. Semantics are at-least-once: if the process dies mid do, or a takeover
// races a slow first call, do may run twice for one key. Keys longer than 255
// bytes, and keys that are not valid UTF-8 or hold a NUL, are refused.
func (s *Store) Idempotent(ctx context.Context, tenantID uuid.UUID, key, requestHash string, do func() (int, []byte, error)) (int, []byte, error) {
	if key == "" || len(key) > maxIdempotencyKey || !pgtext.Valid(key) {
		return 0, nil, ErrIdempotencyKeyInvalid
	}
	status, body, done, err := s.claim(ctx, tenantID, key, requestHash)
	if err != nil {
		return status, body, err
	}
	if done {
		// Opened once the claim's transaction is over: an unwrap by the
		// key provider never runs under the row lock.
		if body, err = s.openResponse(ctx, tenantID, key, requestHash, body); err != nil {
			return 0, nil, err
		}
		return status, body, nil
	}

	// The caller's context may be cancelled by the time we settle the claim.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	release := func() {
		if _, derr := s.pool.Exec(settle,
			`DELETE FROM ohs_core.idempotency_keys WHERE tenant_id = $1 AND key = $2 AND status_code = 0 AND request_hash = $3`,
			tenantID, key, requestHash); derr != nil {
			slog.ErrorContext(ctx, "tenant: release idempotency claim", "error", derr)
		}
	}

	status, body, err = do()
	if err != nil {
		release()
		return 0, nil, err
	}
	if status >= 500 || status <= 0 {
		release()
		return status, body, nil
	}
	if body == nil {
		body = []byte{}
	}
	stored, err := s.sealResponse(ctx, tenantID, key, requestHash, body)
	if err != nil {
		release()
		return 0, nil, err
	}
	var user *uuid.UUID
	if sub, ok := ctx.Value(idemSubjectKey{}).(*idemSubject); ok && sub.set {
		user = &sub.user
	}
	// A response that names a user is stored only while that user is active
	// (FOR SHARE waits for a deletion in flight): a deleted user's response
	// must never be replayed. The response is still sent this once.
	tag, err := s.pool.Exec(settle,
		`UPDATE ohs_core.idempotency_keys SET status_code = $4, response_body = $5, user_id = $6, created_at = now()
		 WHERE tenant_id = $1 AND key = $2 AND request_hash = $3 AND status_code = 0
		   AND ($6::uuid IS NULL OR EXISTS (
			SELECT 1 FROM ohs_core.end_users
			WHERE tenant_id = $1 AND id = $6 AND status = 'active' FOR SHARE))`,
		tenantID, key, requestHash, status, stored, user)
	if err != nil {
		return 0, nil, fmt.Errorf("tenant: idempotency store: %w", err)
	}
	if tag.RowsAffected() == 0 && user != nil {
		release()
	}
	return status, body, nil
}

// idempotencyIdentity binds a stored response to its row: the key, which
// holds no NUL (Idempotent refuses one), then the request hash.
func idempotencyIdentity(key, requestHash string) []byte {
	return vault.IdempotencyIdentity(key, requestHash)
}

// sealResponse is the response_body stored for a response: sealed under the
// tenant key when the store has a vault (a tag's label and note, a lab's
// code, are health data), as it is without one.
func (s *Store) sealResponse(ctx context.Context, tenantID uuid.UUID, key, requestHash string, body []byte) ([]byte, error) {
	if s.vault == nil {
		return body, nil
	}
	sealed, err := s.vault.SealTenantValue(ctx, tenantID, vault.PurposeIdempotency, idempotencyIdentity(key, requestHash), body)
	if err != nil {
		return nil, fmt.Errorf("tenant: seal idempotent response: %w", err)
	}
	return sealed, nil
}

// openResponse is the response a stored response_body replays. A body
// stored before responses were sealed is clear JSON (or empty), which never
// starts with the sealed format byte, and is replayed as it is.
func (s *Store) openResponse(ctx context.Context, tenantID uuid.UUID, key, requestHash string, stored []byte) ([]byte, error) {
	if !vault.IsSealedValue(stored) {
		return stored, nil
	}
	if s.vault == nil {
		return nil, fmt.Errorf("tenant: idempotent response: %w", vault.ErrNoVault)
	}
	body, err := s.vault.OpenTenantValue(ctx, tenantID, vault.PurposeIdempotency, idempotencyIdentity(key, requestHash), stored)
	if err != nil {
		return nil, fmt.Errorf("tenant: open idempotent response: %w", err)
	}
	return body, nil
}

// idemSubjectKey carries the *idemSubject of one Idempotent call.
type idemSubjectKey struct{}

type idemSubject struct {
	user uuid.UUID
	set  bool
}

// WithIdempotencySubject returns a context for an Idempotent call in which
// the work may name the end user its response is about (SetIdempotencyUser).
// Pass the returned context both to Idempotent and to the work.
func WithIdempotencySubject(ctx context.Context) context.Context {
	return context.WithValue(ctx, idemSubjectKey{}, &idemSubject{})
}

// SetIdempotencyUser records that the response being produced names userID
// (POST /v1/users), so the stored response is deleted with that user. It is a
// no-op outside a context from WithIdempotencySubject.
func SetIdempotencyUser(ctx context.Context, userID uuid.UUID) {
	if sub, ok := ctx.Value(idemSubjectKey{}).(*idemSubject); ok {
		sub.user, sub.set = userID, true
	}
}

// PurgeIdempotency deletes the stored responses (and abandoned claims) older
// than the 24 hour idempotency window and returns how many went. Expired rows
// are never replayed, so this only keeps the table small and drops personal
// data that has no further use.
func (s *Store) PurgeIdempotency(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM ohs_core.idempotency_keys WHERE created_at < now() - make_interval(secs => $1::double precision)`,
		idempotencyTTL.Seconds())
	if err != nil {
		return 0, fmt.Errorf("tenant: purge idempotency keys: %w", err)
	}
	return tag.RowsAffected(), nil
}

// claim returns done=true with a stored result, an error, or done=false when the
// caller now owns a pending row and must run the work.
func (s *Store) claim(ctx context.Context, tenantID uuid.UUID, key, requestHash string) (status int, body []byte, done bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, nil, false, fmt.Errorf("tenant: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	tag, err := tx.Exec(ctx,
		`INSERT INTO ohs_core.idempotency_keys (tenant_id, key, request_hash, status_code, response_body)
		 VALUES ($1, $2, $3, 0, ''::bytea) ON CONFLICT (tenant_id, key) DO NOTHING`,
		tenantID, key, requestHash)
	if err != nil {
		return 0, nil, false, fmt.Errorf("tenant: idempotency claim: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return 0, nil, false, commit(ctx, tx)
	}

	var (
		hash string
		age  time.Duration
	)
	var ageSec float64
	err = tx.QueryRow(ctx,
		`SELECT status_code, response_body, request_hash, extract(epoch FROM now() - created_at)
		 FROM ohs_core.idempotency_keys WHERE tenant_id = $1 AND key = $2 FOR UPDATE`,
		tenantID, key).Scan(&status, &body, &hash, &ageSec)
	if err != nil {
		return 0, nil, false, fmt.Errorf("tenant: idempotency lookup: %w", err)
	}
	age = time.Duration(ageSec * float64(time.Second))

	takeOver := false
	switch {
	case status == 0 && age >= pendingTakeover:
		takeOver = true
	case status == 0:
		if hash != requestHash {
			return 0, nil, false, ErrIdempotencyMismatch
		}
		return 0, nil, false, ErrIdempotencyInProgress
	case age >= idempotencyTTL:
		takeOver = true
	default:
		if hash != requestHash {
			return 0, nil, false, ErrIdempotencyMismatch
		}
		return status, body, true, nil
	}
	if takeOver {
		if _, err := tx.Exec(ctx,
			`UPDATE ohs_core.idempotency_keys
			 SET request_hash = $3, status_code = 0, response_body = ''::bytea, created_at = now()
			 WHERE tenant_id = $1 AND key = $2`, tenantID, key, requestHash); err != nil {
			return 0, nil, false, fmt.Errorf("tenant: idempotency takeover: %w", err)
		}
	}
	return 0, nil, false, commit(ctx, tx)
}

func commit(ctx context.Context, tx pgx.Tx) error {
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("tenant: commit: %w", err)
	}
	return nil
}

// Store.LookupKey must stay usable as the auth middleware's lookup.
var _ auth.Lookup = (*Store)(nil).LookupKey
