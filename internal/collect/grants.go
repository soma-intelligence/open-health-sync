// SPDX-License-Identifier: AGPL-3.0-only

package collect

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
)

// applyGrants acts on the notices a provider sent about the grant itself
// (connector.InboundEvent.Grant), for every connection of the provider user
// made with the keys of t, in one transaction. No new status or reason exists:
//
//   - revoked: an active connection, or one paused for a missing permission,
//     becomes needs_reauth (reason needs_reauth), its pending pulls are parked
//     and the usual webhooks go out.
//   - paused: an active connection becomes needs_reauth with reason
//     missing_scope, tokens kept.
//   - resumed: a connection paused that way and still holding tokens becomes
//     active, connection.restored goes out and one pull of the time it was
//     paused (30 days at most) is queued.
//
// Everything else is left alone: a disconnected connection, a connection a
// notice does not change, an unknown user. A repeated notice changes nothing
// and announces nothing, and a revoked connection is never brought back by a
// permission notice. A provider turned off for a tenant still records a fact
// (revoked, paused); for resumed only the pull is skipped. The user rows are
// held FOR SHARE until the transaction ends, so a deletion cannot start in
// between.
func (h *Handlers) applyGrants(ctx context.Context, provider string, t pushTarget, events []connector.InboundEvent) error {
	if len(events) == 0 {
		return nil
	}
	tx, err := h.d.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	now := h.d.now()
	for _, ev := range sortGrantEvents(events) {
		if ev.ProviderUserID == "" {
			continue
		}
		switch ev.Grant {
		case connector.GrantRevoked, connector.GrantPaused, connector.GrantResumed:
		default:
			slog.DebugContext(ctx, "collect: unknown grant notice ignored", "provider", provider, "grant", string(ev.Grant))
			continue
		}
		owners, err := ownersIn(ctx, tx, provider, t, ev.ProviderUserID,
			[]string{StatusActive, StatusNeedsReauth}, " FOR SHARE OF u FOR UPDATE OF c")
		if err != nil {
			return err
		}
		for _, o := range owners {
			switch ev.Grant {
			case connector.GrantRevoked:
				if err := markNeedsReauth(ctx, tx, o.tenant, o.user, provider, BrokenNeedsReauth, now); err != nil {
					return err
				}
				// A connection paused for a missing permission is already
				// needs_reauth: its reason gets worse.
				if err := markBroken(ctx, tx, o.tenant, o.user, provider, BrokenNeedsReauth, now, nil); err != nil {
					return err
				}
			case connector.GrantPaused:
				if err := markNeedsReauth(ctx, tx, o.tenant, o.user, provider, BrokenMissingScope, now); err != nil {
					return err
				}
			case connector.GrantResumed:
				if err := h.resume(ctx, tx, o, provider, now); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit(ctx)
}

// sortGrantEvents orders the notices by provider user id, so that two bodies
// that name the same people always lock them in the same order and cannot wait
// for each other. The sort is stable: one user's notices keep the order they
// came in. The caller's slice is left as it is.
func sortGrantEvents(events []connector.InboundEvent) []connector.InboundEvent {
	out := slices.Clone(events)
	slices.SortStableFunc(out, func(a, b connector.InboundEvent) int {
		return cmp.Compare(a.ProviderUserID, b.ProviderUserID)
	})
	return out
}

// resume gives back a connection that a provider notice paused, and pulls what
// happened while it was paused. A first backfill that the pause parked is
// asked for again (initial_backfill_at is cleared, so the scheduler queues it
// afresh). Only the jobs a pause or a refused grant parked count (their outcome
// says so): a window that failed for good would otherwise queue the whole
// history at each pause. initial_backfill_at comes from the server's clock and
// finished_at from the database's, so the comparison keeps a minute of margin
// for the two to differ. A push subscription that was dropped meanwhile is
// queued again.
func (h *Handlers) resume(ctx context.Context, tx pgx.Tx, o inboundOwner, provider string, now time.Time) error {
	var since *time.Time
	err := tx.QueryRow(ctx, `
		UPDATE ohs_sync.connections c SET status = 'active', schedule_after = '-infinity', updated_at = now(),
			initial_backfill_at = CASE WHEN EXISTS (
				SELECT 1 FROM ohs_sync.pull_jobs j
				WHERE j.tenant_id = c.tenant_id AND j.user_id = c.user_id AND j.provider = c.provider
				  AND j.status = 'parked' AND j.trigger = 'backfill'
				  AND j.outcome IN ('`+queue.OutcomeInactive+`', '`+queue.OutcomeNeedsReauth+`', '`+queue.OutcomeMissingScope+`')
				  AND j.finished_at >= c.initial_backfill_at - interval '1 minute')
			THEN NULL ELSE c.initial_backfill_at END
		WHERE c.tenant_id = $1 AND c.user_id = $2 AND c.provider = $3 AND c.status = 'needs_reauth'
		  AND c.broken_reason = 'missing_scope' AND c.access_token_enc IS NOT NULL
		RETURNING c.broken_since`, o.tenant, o.user, provider).Scan(&since)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resume connection: %w", err)
	}
	if err := markRestored(ctx, tx, o.tenant, o.user, provider, now); err != nil {
		return err
	}
	if _, ok := h.d.subscriber(provider); ok {
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM ohs_sync.inbound_subscriptions
			WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 AND topic = $4`,
			o.tenant, o.user, provider, subscriptionTopic).Scan(&status)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("look up subscription: %w", err)
		}
		if err != nil || status == subRemoved {
			if err := h.d.enqueueSubscription(ctx, tx, o.tenant, o.user, provider); err != nil {
				return err
			}
		}
	}
	if !h.d.allowed(o.tenant, provider) {
		return nil
	}
	ev := connector.InboundEvent{To: now}
	if since != nil {
		ev.From = *since
	}
	from, to := inboundWindow(ev, now)
	return coalescePull(ctx, tx, queue.PullJob{
		TenantID: o.tenant, UserID: o.user, Provider: provider, From: from, To: to, Inbound: true,
	})
}
