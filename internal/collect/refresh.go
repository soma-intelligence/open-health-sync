// SPDX-License-Identifier: AGPL-3.0-only

package collect

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
)

// RefreshMargin: a token expiring within this margin is refreshed before use.
const RefreshMargin = 5 * time.Minute

// errInactive means the connection is not active (needs_reauth, disconnected
// or gone), or the end user is gone or being deleted: its pull jobs stop and
// uploads get 410.
var errInactive = errors.New("collect: connection is not active")

func needsRefresh(t connector.Tokens, now time.Time) bool {
	return !t.Expiry.IsZero() && t.Expiry.Sub(now) < RefreshMargin
}

// connection loads an active connection with usable tokens, refreshing them
// first when they are about to expire, and the connector of the keys it was
// made with. ErrNeedsReauth from the provider marks the connection
// needs_reauth and parks its pending pull jobs.
func (d Deps) connection(ctx context.Context, tenantID, userID uuid.UUID, provider string) (connector.Connection, connector.OAuthConnector, error) {
	c, err := scanConn(d.Pool.QueryRow(ctx, `SELECT `+connCols+`
		FROM ohs_sync.connections WHERE tenant_id = $1 AND user_id = $2 AND provider = $3`,
		tenantID, userID, provider))
	if errors.Is(err, pgx.ErrNoRows) {
		return connector.Connection{}, nil, errInactive
	}
	if err != nil {
		return connector.Connection{}, nil, fmt.Errorf("load connection: %w", err)
	}
	if c.status != StatusActive {
		return connector.Connection{}, nil, errInactive
	}
	oc, ok := d.oauthOf(c)
	if !ok {
		return connector.Connection{}, nil, errKeysGone
	}
	conn, err := d.open(c)
	if err != nil {
		return connector.Connection{}, nil, err
	}
	if !needsRefresh(conn.Tokens, d.now()) {
		return conn, oc, nil
	}
	conn, err = d.refresh(ctx, tenantID, userID, provider, "")
	return conn, oc, err
}

// errKeysGone: the connection was made with tenant keys that do not run in
// this process (removed, replaced, or refused by the connector). A removal
// sets the connection needs_reauth; until this process reloads the keys, the
// job is retried.
var errKeysGone = errors.New("collect: the provider keys this connection was made with are not available")

// refresh renews the tokens under a row lock, so two workers never spend the
// same refresh token (providers rotate it: the loser would be told the grant
// is revoked). After the lock the row is read again: a token another worker
// just refreshed is used as is.
//
// rejected is empty for a refresh before expiry. Otherwise it is the access
// token the provider just refused: the refresh is forced, unless the stored
// token already differs from it (another worker refreshed meanwhile).
func (d Deps) refresh(ctx context.Context, tenantID, userID uuid.UUID, provider, rejected string) (connector.Connection, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return connector.Connection{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	c, err := scanConn(tx.QueryRow(ctx, `SELECT `+connCols+`
		FROM ohs_sync.connections WHERE tenant_id = $1 AND user_id = $2 AND provider = $3
		FOR UPDATE`, tenantID, userID, provider))
	if errors.Is(err, pgx.ErrNoRows) {
		return connector.Connection{}, errInactive
	}
	if err != nil {
		return connector.Connection{}, fmt.Errorf("lock connection: %w", err)
	}
	if c.status != StatusActive {
		return connector.Connection{}, errInactive
	}
	// From here only the provider call follows ctx. Once the provider rotated
	// the refresh token the stored one is spent: a stop (a deploy, a job past
	// its time) between its answer and the commit would lose the new one, and
	// the next refresh would send the user to connect again.
	store, cancel := outlive(ctx, storeGrace)
	defer cancel()
	conn, err := d.renewLocked(store, ctx, tx, c, rejected)
	if errors.Is(err, connector.ErrNeedsReauth) {
		if cerr := tx.Commit(store); cerr != nil {
			return connector.Connection{}, fmt.Errorf("commit: %w", cerr)
		}
		return connector.Connection{}, err
	}
	if err != nil {
		return connector.Connection{}, err
	}
	if err := tx.Commit(store); err != nil {
		return connector.Connection{}, fmt.Errorf("commit: %w", err)
	}
	return conn, nil
}

// storeGrace bounds the database work that stores refreshed tokens after the
// context of the caller ended. It fits the margin a shutdown leaves after its
// grace period.
const storeGrace = 2 * time.Second

// outlive returns a context that ends d after ctx does.
func outlive(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(d, cancel) })
	return out, func() {
		stop()
		cancel()
	}
}

// renewLocked returns the connection of c, a row the caller locked FOR UPDATE
// in tx, with usable tokens, renewed with the keys c was made with:
// refreshed (and stored in tx) when they expire
// within RefreshMargin, or when rejected names the stored access token. A
// grant the provider refuses marks the connection needs_reauth in tx and
// gives connector.ErrNeedsReauth; the caller commits or rolls back. The
// provider call runs under pctx, the database work under ctx, so a refresh the
// provider granted is stored even when pctx runs out right after.
func (d Deps) renewLocked(ctx, pctx context.Context, tx pgx.Tx, c connRow, rejected string) (connector.Connection, error) {
	tenantID, userID, provider := c.tenant, c.user, c.provider
	conn, err := d.open(c)
	if err != nil {
		return connector.Connection{}, err
	}
	if rejected == "" && !needsRefresh(conn.Tokens, d.now()) {
		return conn, nil
	}
	if rejected != "" && conn.Tokens.Access != rejected {
		return conn, nil
	}
	oc, ok := d.oauthOf(c)
	if !ok {
		return connector.Connection{}, errKeysGone
	}

	fresh, err := oc.Refresh(pctx, conn.Tokens)
	if errors.Is(err, connector.ErrNeedsReauth) {
		if merr := markNeedsReauth(ctx, tx, tenantID, userID, provider, reauthReason(err), d.now()); merr != nil {
			return connector.Connection{}, merr
		}
		return connector.Connection{}, connector.ErrNeedsReauth
	}
	if err != nil {
		return connector.Connection{}, fmt.Errorf("refresh: %w", err)
	}
	// Providers that do not rotate omit the refresh token or the user id.
	if fresh.Refresh == "" {
		fresh.Refresh = conn.Tokens.Refresh
	}
	if fresh.ProviderUserID == "" {
		fresh.ProviderUserID = conn.Tokens.ProviderUserID
	}
	if fresh.Scopes == nil {
		fresh.Scopes = conn.Tokens.Scopes
	}
	s, err := d.seal(tenantID, userID, provider, fresh)
	if err != nil {
		return connector.Connection{}, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ohs_sync.connections SET access_token_enc = $4, refresh_token_enc = $5,
			token_expires_at = $6, scopes = $7,
			provider_user_id = coalesce($8, provider_user_id), updated_at = now()
		WHERE tenant_id = $1 AND user_id = $2 AND provider = $3`,
		tenantID, userID, provider, s.access, s.refresh, s.expiresAt, s.scopes, s.providerUserID); err != nil {
		return connector.Connection{}, fmt.Errorf("store refreshed tokens: %w", err)
	}
	conn.Tokens = fresh
	return conn, nil
}
