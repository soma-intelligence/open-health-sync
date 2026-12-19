// SPDX-License-Identifier: AGPL-3.0-only

// Package audit keeps the append-only audit log (ohs_core.audit_events):
// who read, exported, changed or deleted which user's data, when, with which
// credential and with what outcome. An event never holds a health value, a
// secret or a query string. The api records every authenticated request,
// `ohs admin` its key commands and the deletion worker each erasure; the
// automation job prunes events past the retention period.
package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/soma-intelligence/open-health-sync/internal/pgtext"
)

// ActorType is the kind of credential or process behind an event.
type ActorType string

// Actor types.
const (
	// APIKey is a tenant API key; the actor id is the key's id.
	APIKey ActorType = "api_key"
	// UserToken is a user token; the actor id is TokenID of its hash.
	UserToken ActorType = "user_token"
	// Admin is the instance operator acting on a tenant: the `ohs admin`
	// command line (actor id "ohs admin"), or a key of an instance admin
	// tenant through /v1/admin/tenants (actor id "api_key:" and the key's
	// id), recorded on the tenant it changed.
	Admin ActorType = "admin"
	// System is the instance itself (the deletion worker, for example).
	System ActorType = "system"
	// ShareLink is a share link, used by whoever holds it; the actor id is
	// the share's id.
	ShareLink ActorType = "share_link"
)

// Actions. An API request is classified by Classify; the others are
// recorded by the code that performs them.
const (
	DataRead         = "data.read"
	DataExport       = "data.export"
	DataWrite        = "data.write"
	UserCreate       = "user.create"
	UserRead         = "user.read"
	UserUpdate       = "user.update"
	UserDelete       = "user.delete"
	UserErased       = "user.erased"
	TokenCreate      = "token.create"
	TokenRevoke      = "token.revoke"
	ConnectionRead   = "connection.read"
	ConnectionCreate = "connection.create"
	ConnectionDelete = "connection.delete"
	ConnectionSync   = "connection.sync"
	ConsentRead      = "consent.read"
	ConsentWrite     = "consent.write"
	WebhookRead      = "webhook.read"
	WebhookWrite     = "webhook.write"
	AuditRead        = "audit.read"
	ConfigRead       = "config.read"
	ConfigWrite      = "config.write"
	TenantCreate     = "tenant.create"
	TenantAdmin      = "tenant.admin"
	KeyCreate        = "key.create"
	KeyRevoke        = "key.revoke"
	ShareCreate      = "share.create"
	ShareRead        = "share.read"
	ShareRevoke      = "share.revoke"
	// ShareAccess is a manifest request on a known share link, or a file
	// download; detail has the share id and the outcome.
	ShareAccess = "share.access"
	// AuthFailed is a request refused with 401 because its API key or user
	// token is unknown, revoked or expired. Detail has the client address,
	// the reason and, for a key, its non-secret prefix, never the secret. It
	// is recorded on the tenant of a revoked or expired credential, and on
	// the nil tenant id when the credential is unknown. At most a few events
	// per client address and minute are written; "suppressed" counts the
	// failures that were not.
	AuthFailed = "auth.failed"
	// TenantProvider is a provider turned off or back on for one tenant by
	// an instance admin; detail has the provider and enabled.
	TenantProvider = "tenant.provider"
	// TenantProviderKeys is a tenant's own keys for a provider set,
	// replaced or removed by an instance admin; detail has the provider,
	// whether keys are set after the change and how many connections were
	// set needs_reauth, never a key.
	TenantProviderKeys = "tenant.provider_keys"
	// TenantDelete is a tenant's deletion asked by an instance admin;
	// detail has its name, the status (deleted at once, or deleting while
	// its users are erased) and what it counted. It is recorded on the
	// tenant deleted and outlives it.
	TenantDelete = "tenant.delete"
	// TenantErased is a tenant removed by the deletion worker once its last
	// user was erased; detail has its name.
	TenantErased = "tenant.erased"
	// VaultKeyCreated is a tenant or user key of the vault created; detail
	// has which (tenant or user) and its version, never key material.
	VaultKeyCreated = "vault.key_created"
	// VaultUserShredded is a user's keys deleted at the start of their
	// erasure; detail has the deletion job id, never key material.
	VaultUserShredded = "vault.user_shredded"
	// SessionCreate is a console sign in; detail has the key's key_prefix,
	// never the key or a token.
	SessionCreate = "session.create"
	// SessionRead is GET /console/session.
	SessionRead = "session.read"
	// SessionDelete is a console sign out.
	SessionDelete = "session.delete"
	// SessionTenant is the acting tenant of a console session changed; detail
	// has from_tenant_id and to_tenant_id.
	SessionTenant = "session.tenant"
)

// Event is one entry to record.
type Event struct {
	Tenant    uuid.UUID
	User      *uuid.UUID // the end user whose data the action touched, if one
	ActorType ActorType
	ActorID   string
	Action    string
	Method    string // HTTP method, empty outside a request
	Route     string // route pattern, never the URL
	Status    int    // HTTP status; 0 outside a request
	RequestID string
	// Detail holds identifiers only (a job id, a provider slug), never a
	// value read or written.
	Detail map[string]any
	// ActorTenant is the tenant of the console session behind the request
	// (Principal.Actor); nil otherwise.
	ActorTenant *uuid.UUID
	// At is when the event happened. Zero means the time of the write; the
	// buffered Writer sets it when an event is queued.
	At time.Time
}

// Buffered reports whether an event of this action may wait in the buffered
// Writer: reads, device uploads, immediate pulls and failed authentication,
// the high volume events. Every other action (keys, tokens, deletion,
// exports, consent, shares, session sign in and out, tenants, connections made or removed, webhooks
// and settings changed) is written before the response is over, so it is
// never lost with the queue. An action added later is synchronous until it
// is listed here.
func Buffered(action string) bool {
	switch action {
	case DataRead, DataWrite, UserRead, ConnectionRead, ConnectionSync, ConsentRead,
		WebhookRead, AuditRead, ConfigRead, ShareRead, AuthFailed, SessionRead:
		return true
	}
	return false
}

// TokenID names a user token in the log without revealing it: the first 16
// hex characters of its SHA-256 hash, which is what the database stores.
func TokenID(hash string) string {
	if len(hash) > 16 {
		return hash[:16]
	}
	return hash
}

// Execer is a pool or a transaction.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Record appends ev. In a transaction it is written, or not, with the change
// it describes.
func Record(ctx context.Context, db Execer, ev Event) error {
	if ev.Action == "" || ev.ActorType == "" {
		return errors.New("audit: an event needs an action and an actor type")
	}
	detail := []byte("{}")
	if len(ev.Detail) > 0 {
		var err error
		if detail, err = detailJSON(ev.Detail); err != nil {
			return fmt.Errorf("audit: detail: %w", err)
		}
	}
	_, err := db.Exec(ctx, `
		INSERT INTO ohs_core.audit_events
		    (tenant_id, user_id, actor_type, actor_id, action, method, route, status, request_id, detail, at, actor_tenant_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, coalesce($11::timestamptz, now()), $12)`,
		eventArgs(ev, detail)...)
	if err != nil {
		return fmt.Errorf("audit: record: %w", err)
	}
	return nil
}

// eventColumns is how many columns eventArgs fills.
const eventColumns = 12

// eventArgs are the values of one row, in the column order of Record.
func eventArgs(ev Event, detail []byte) []any {
	var status *int
	if ev.Status != 0 {
		status = &ev.Status
	}
	var at *time.Time
	if !ev.At.IsZero() {
		at = &ev.At
	}
	return []any{ev.Tenant, ev.User, string(ev.ActorType), pgtext.Clean(ev.ActorID), ev.Action, ev.Method,
		pgtext.Clean(ev.Route), status, pgtext.Clean(ev.RequestID), detail, at, ev.ActorTenant}
}

// detailJSON encodes d with every string, member names included, as Postgres
// stores it: an identifier a caller chose (a path value) may hold a NUL or
// invalid UTF-8, which jsonb refuses, and the event must still be written.
// Whatever the value types (strings, slices, structs, a Stringer...), d goes
// through JSON once, so the strings are cleaned where they end up.
func detailJSON(d map[string]any) ([]byte, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	if !bytes.Contains(raw, []byte(`\u0000`)) && !bytes.Contains(raw, []byte(`\ufffd`)) {
		return raw, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // numbers stay as written
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(cleanValue(v))
}

func cleanValue(v any) any {
	switch t := v.(type) {
	case string:
		return pgtext.Clean(t)
	case []any:
		for i, e := range t {
			t[i] = cleanValue(e)
		}
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[pgtext.Clean(k)] = cleanValue(e)
		}
		return out
	}
	return v
}

// adminTenantAreas are the tenant route areas an instance admin also reaches
// under /v1/admin/tenants/{tenant_id} (the API's admin tenant routes).
var adminTenantAreas = []string{"users", "deletions", "pipeline", "webhooks", "audit"}

// Classify names the action of an authenticated API request from its method
// and matched route pattern ("GET /v1/users/{id}/samples").
func Classify(method, pattern string) string {
	_, path, ok := strings.Cut(pattern, " ")
	if !ok {
		path = pattern
	}
	const userPrefix = "/v1/users/{id}"
	// An instance admin running one tenant's API: the action of the tenant
	// route it stands for.
	if rest, ok := strings.CutPrefix(path, "/v1/admin/tenants/{tenant_id}/"); ok {
		for _, area := range adminTenantAreas {
			if rest == area || strings.HasPrefix(rest, area+"/") {
				return Classify(method, "/v1/"+rest)
			}
		}
	}
	switch {
	case strings.HasPrefix(path, "/console/session"):
		switch {
		case path == "/console/session/tenant":
			return SessionTenant
		case method == "POST":
			return SessionCreate
		case method == "DELETE":
			return SessionDelete
		}
		return SessionRead
	case path == "/mcp":
		return DataRead // the MCP server is read only
	case strings.HasPrefix(path, "/v1/ingest/"):
		return DataWrite
	case path == "/v1/audit":
		return AuditRead
	case path == "/v1/admin/tenants" && method == "POST":
		return TenantCreate
	case path == "/v1/admin/tenants/{tenant_id}" && method == "DELETE":
		return TenantDelete
	case path == "/v1/admin/tenants/{tenant_id}/keys" && method == "POST":
		return KeyCreate
	case path == "/v1/admin/tenants/{tenant_id}/keys/{key_id}" && method == "DELETE":
		return KeyRevoke
	case path == "/v1/admin/tenants/{tenant_id}/demo-user":
		return DataWrite // synthetic data for one of the tenant's users
	case path == "/v1/admin/tenants/{tenant_id}/providers/{provider}" && method == "PATCH":
		return TenantProvider
	case path == "/v1/admin/tenants/{tenant_id}/providers/{provider}/keys" && (method == "PUT" || method == "DELETE"):
		return TenantProviderKeys
	case strings.HasPrefix(path, "/v1/keys"):
		switch method {
		case "POST":
			return KeyCreate
		case "DELETE":
			return KeyRevoke
		}
		return ConfigRead
	case strings.HasPrefix(path, "/v1/webhooks"):
		if method == "GET" {
			return WebhookRead
		}
		return WebhookWrite
	case path == "/v1/users":
		if method == "POST" {
			return UserCreate
		}
		return UserRead
	case path == userPrefix:
		switch method {
		case "DELETE":
			return UserDelete
		case "PATCH":
			return UserUpdate
		}
		return UserRead
	case strings.HasPrefix(path, "/v1/deletions/"):
		return UserRead
	case strings.HasPrefix(path, userPrefix+"/tokens"):
		if method == "DELETE" {
			return TokenRevoke
		}
		return TokenCreate
	case path == userPrefix+"/connect-sessions":
		return ConnectionCreate // a hosted connection page link
	case strings.HasPrefix(path, userPrefix+"/sync-runs"):
		if method == "POST" {
			return ConnectionSync // a failed run queued again
		}
		return ConnectionRead
	case strings.HasPrefix(path, userPrefix+"/connections") &&
		(strings.HasSuffix(path, "/sync") || strings.HasSuffix(path, "/sync-runs/retry")):
		return ConnectionSync // an immediate pull, or the failed runs queued again
	case strings.HasPrefix(path, userPrefix+"/connections"):
		switch method {
		case "POST":
			return ConnectionCreate
		case "DELETE":
			return ConnectionDelete
		}
		return ConnectionRead
	case strings.HasPrefix(path, userPrefix+"/consents"):
		if method == "GET" {
			return ConsentRead
		}
		return ConsentWrite
	case strings.HasPrefix(path, userPrefix+"/shares"):
		switch method {
		case "POST":
			return ShareCreate
		case "DELETE":
			return ShareRevoke
		}
		return ShareRead
	case strings.HasPrefix(path, userPrefix+"/exports/") || path == userPrefix+"/archive":
		return DataExport
	case strings.HasPrefix(path, userPrefix+"/"):
		if method == "GET" {
			return DataRead
		}
		return ConfigWrite
	case method == "GET":
		return ConfigRead
	}
	return ConfigWrite
}

// Actor is who an Entry names.
type Actor struct {
	Type ActorType `json:"type"`
	ID   string    `json:"id"`
}

// Entry is a recorded event as GET /v1/audit serves it.
type Entry struct {
	ID        int64          `json:"id"`
	At        time.Time      `json:"at"`
	Actor     Actor          `json:"actor"`
	Action    string         `json:"action"`
	UserID    *uuid.UUID     `json:"user_id"`
	Method    string         `json:"method,omitempty"`
	Route     string         `json:"route,omitempty"`
	Status    *int           `json:"status"`
	RequestID string         `json:"request_id,omitempty"`
	Detail    map[string]any `json:"detail"`
	// ActorTenantID is the tenant of the console session behind the event
	// (Principal.Actor); null when there was none.
	ActorTenantID *uuid.UUID `json:"actor_tenant_id"`
}

// Filter selects entries of one tenant, newest first.
type Filter struct {
	User   *uuid.UUID
	Action string // exact action, or a prefix ending in "." ("data.")
	Since  time.Time
	Until  time.Time
	// ActorType and ActorID keep the events of one credential; ActorID
	// without ActorType is the caller's mistake, checked by the API.
	ActorType ActorType
	ActorID   string
	Before    int64 // cursor: entries with a smaller id
	Limit     int
}

// Querier is a pool or a transaction.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// List returns up to f.Limit entries of the tenant matching f, newest first,
// and the cursor of the next page (0 on the last page).
func List(ctx context.Context, db Querier, tenant uuid.UUID, f Filter) ([]Entry, int64, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	q := `SELECT id, at, actor_type, actor_id, action, user_id, method, route, status, request_id, detail, actor_tenant_id
	      FROM ohs_core.audit_events WHERE tenant_id = $1`
	args := []any{tenant}
	add := func(cond string, v any) {
		args = append(args, v)
		q += fmt.Sprintf(" AND "+cond, len(args))
	}
	if f.User != nil {
		add("user_id = $%d", *f.User)
	}
	if strings.HasSuffix(f.Action, ".") {
		add("starts_with(action, $%d)", f.Action)
	} else if f.Action != "" {
		add("action = $%d", f.Action)
	}
	if f.ActorType != "" {
		add("actor_type = $%d", string(f.ActorType))
	}
	if f.ActorID != "" {
		add("actor_id = $%d", f.ActorID)
	}
	if !f.Since.IsZero() {
		add("at >= $%d", f.Since)
	}
	if !f.Until.IsZero() {
		add("at < $%d", f.Until)
	}
	if f.Before > 0 {
		add("id < $%d", f.Before)
	}
	args = append(args, f.Limit+1)
	q += fmt.Sprintf(" ORDER BY id DESC LIMIT $%d", len(args))

	rows, err := db.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("audit: list: %w", err)
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var (
			e      Entry
			actor  string
			detail []byte
		)
		if err := rows.Scan(&e.ID, &e.At, &actor, &e.Actor.ID, &e.Action, &e.UserID, &e.Method, &e.Route,
			&e.Status, &e.RequestID, &detail, &e.ActorTenantID); err != nil {
			return nil, 0, fmt.Errorf("audit: scan: %w", err)
		}
		e.Actor.Type = ActorType(actor)
		e.At = e.At.UTC()
		if err := json.Unmarshal(detail, &e.Detail); err != nil {
			return nil, 0, fmt.Errorf("audit: detail: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("audit: list: %w", err)
	}
	var next int64
	if len(out) > f.Limit {
		out = out[:f.Limit]
		next = out[len(out)-1].ID
	}
	return out, next, nil
}

// Beginner opens a transaction (a pgxpool.Pool).
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// pruneBatch is how many events one prune transaction deletes.
const pruneBatch = 10000

// Prune deletes the events recorded before cutoff, in batches, and returns
// how many went. It is the only delete the append-only trigger lets through:
// each batch sets ohs.audit_prune for its own transaction.
func Prune(ctx context.Context, db Beginner, cutoff time.Time) (int64, error) {
	var total int64
	for {
		n, err := pruneOnce(ctx, db, cutoff)
		total += n
		if err != nil || n < pruneBatch {
			return total, err
		}
	}
}

func pruneOnce(ctx context.Context, db Beginner, cutoff time.Time) (int64, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("audit: prune: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('ohs.audit_prune', 'on', true)`); err != nil {
		return 0, fmt.Errorf("audit: prune: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM ohs_core.audit_events
		WHERE id IN (SELECT id FROM ohs_core.audit_events WHERE at < $1 ORDER BY id LIMIT $2)`,
		cutoff, pruneBatch)
	if err != nil {
		return 0, fmt.Errorf("audit: prune: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("audit: prune: %w", err)
	}
	return tag.RowsAffected(), nil
}
