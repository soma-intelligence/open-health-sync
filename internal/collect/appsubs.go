// SPDX-License-Identifier: AGPL-3.0-only

package collect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
)

// Application subscriptions. A provider such as Oura takes push subscriptions
// for the whole application, once, and lets them run out. The collect role
// keeps them alive with the provider's own list as the only state: list,
// create what is missing, renew what runs out. A restart, a second instance
// or a subscription made by hand all lead to the same next step.
const (
	// appSubsEvery is how often one set of keys is looked at.
	appSubsEvery = 12 * time.Hour
	// appSubsRenewBefore is how long before it ends a subscription is renewed.
	appSubsRenewBefore = 14 * 24 * time.Hour
	// appSubsTargetBudget bounds the provider calls for one set of keys, so
	// that one that hangs leaves time for the others.
	appSubsTargetBudget = 2 * time.Minute
	// appSubsBudget bounds the provider calls of one pass.
	appSubsBudget = 5 * time.Minute
)

// appSubsLock is the advisory lock that lets one instance at a time call the
// provider, so that two do not create the same subscription.
const appSubsLock = "ohs_sync.app_subscriptions"

// appSubsKey names one set of keys of one provider: the instance's (the zero
// uuid) or a tenant's own.
type appSubsKey struct {
	slug string
	keys uuid.UUID
}

// appSubsDue is when a set of keys is looked at next, and how many passes in
// a row failed.
type appSubsDue struct {
	at    time.Time
	fails int
}

// appSubsState is the schedule of the loop. Only the loop uses it.
type appSubsState struct {
	mu  sync.Mutex
	due map[appSubsKey]appSubsDue
	// target and pass bound the provider calls (appSubsTargetBudget,
	// appSubsBudget; shorter in tests).
	target, pass time.Duration
}

// appTarget is one set of keys with application subscriptions to keep.
type appTarget struct {
	key  appSubsKey
	subs connector.AppSubscriber
}

// querier is what slugs needs: a transaction or the pool.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// publicHTTPS reports whether raw is an https address a provider on the
// internet can reach: not plain http, not localhost, not a loopback, private,
// link local or unspecified address.
func publicHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		return !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() &&
			!ip.IsUnspecified() && !ip.IsMulticast()
	}
	return true
}

// appTargets lists the sets of keys with application subscriptions to keep:
// the providers with an active connection, whose connector is an
// AppSubscriber with topics. A tenant's own keys count only while the
// provider is on for that tenant.
func (s *Scheduler) appTargets(ctx context.Context) ([]appTarget, error) {
	slugs, err := s.slugs(ctx, s.d.Pool)
	if err != nil {
		return nil, err
	}
	var out []appTarget
	for _, slug := range slugs {
		for _, t := range s.d.pushTargets(slug) {
			as, ok := t.c.(connector.AppSubscriber)
			if !ok || len(as.AppTopics()) == 0 {
				continue
			}
			k := appSubsKey{slug: slug}
			if t.tenant != nil {
				if !s.d.allowed(*t.tenant, slug) {
					continue
				}
				k.keys = *t.keys
			}
			out = append(out, appTarget{key: k, subs: as})
		}
	}
	return out, nil
}

// MaintainAppSubscriptions keeps the application subscriptions of every provider
// that has them (connector.AppSubscriber) and returns how many it created or
// renewed. A set of keys is looked at every appSubsEvery, sooner after a failure.
// The collect role runs it in its own loop; tests call it directly.
func (s *Scheduler) MaintainAppSubscriptions(ctx context.Context) (int, error) {
	n, failed, err := s.maintainAppSubs(ctx)
	return n, errors.Join(failed, err)
}

// maintainAppSubs is MaintainAppSubscriptions with its two kinds of failure
// apart: failed is what the providers answered, logged here once per set of
// keys, and err is what kept the pass from running, for the caller to log.
func (s *Scheduler) maintainAppSubs(ctx context.Context) (n int, failed, err error) {
	// A provider cannot call back an address that is not public https.
	if !publicHTTPS(s.d.PublicURL) {
		return 0, nil, nil
	}
	targets, err := s.appTargets(ctx)
	if err != nil {
		return 0, nil, err
	}
	due := s.dueAppTargets(targets)
	if len(due) == 0 {
		return 0, nil, nil
	}

	pctx, cancel := context.WithTimeout(ctx, s.appSubs.pass)
	defer cancel()
	// The transaction stays open for the provider calls: its lock keeps a
	// second instance from creating the same subscription.
	tx, err := s.d.Pool.Begin(pctx)
	if err != nil {
		return 0, nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var locked bool
	if err := tx.QueryRow(pctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, appSubsLock).Scan(&locked); err != nil {
		return 0, nil, fmt.Errorf("app subscriptions lock: %w", err)
	}
	if !locked {
		return 0, nil, nil // another instance is at it; look again on the next tick
	}

	var errs []error
	for _, t := range due {
		if pctx.Err() != nil {
			break // out of time: the sets of keys not tried stay due
		}
		tctx, cancel := context.WithTimeout(pctx, s.appSubs.target)
		changed, err := s.maintainTarget(tctx, t, s.d.now())
		cancel()
		n += changed
		if changed > 0 {
			slog.InfoContext(ctx, "collect: application subscriptions changed", "provider", t.key.slug, "count", changed)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.key.slug, err))
			if ctx.Err() != nil {
				break // the process stops: no failure of the provider
			}
			slog.WarnContext(ctx, "collect: application subscriptions", "provider", t.key.slug, "error", safeErr(err))
		}
		s.noteAppSubs(t.key, err)
	}
	return n, errors.Join(errs...), nil
}

// dueAppTargets returns the targets to look at now, the one that waited
// longest first, so that sets of keys that hang never keep the others out of
// a pass for good.
func (s *Scheduler) dueAppTargets(targets []appTarget) []appTarget {
	now := s.d.now()
	s.appSubs.mu.Lock()
	defer s.appSubs.mu.Unlock()
	var due []appTarget
	for _, t := range targets {
		if !s.appSubs.due[t.key].at.After(now) {
			due = append(due, t)
		}
	}
	slices.SortStableFunc(due, func(a, b appTarget) int {
		return s.appSubs.due[a.key].at.Compare(s.appSubs.due[b.key].at)
	})
	return due
}

// noteAppSubs sets when a set of keys is looked at next.
func (s *Scheduler) noteAppSubs(k appSubsKey, err error) {
	now := s.d.now()
	s.appSubs.mu.Lock()
	defer s.appSubs.mu.Unlock()
	if s.appSubs.due == nil {
		s.appSubs.due = map[appSubsKey]appSubsDue{}
	}
	if err == nil {
		s.appSubs.due[k] = appSubsDue{at: now.Add(appSubsEvery)}
		return
	}
	fails := s.appSubs.due[k].fails + 1
	wait := subscribeDelay(fails)
	if rl, ok := connector.AsRateLimit(err); ok {
		wait = max(wait, rl.RetryAfter)
	}
	s.appSubs.due[k] = appSubsDue{at: now.Add(wait), fails: fails}
}

// maintainTarget lists the subscriptions of one set of keys and creates or
// renews what is missing or about to end. Only entries that name this
// server's callback address are looked at, so those of another server are
// never touched. An error on one topic does not stop the others; a rate limit
// or the end of ctx stops the target.
func (s *Scheduler) maintainTarget(ctx context.Context, t appTarget, now time.Time) (int, error) {
	callback := s.d.InboundURL(t.key.slug)
	list, err := t.subs.ListAppSubscriptions(ctx)
	if err != nil {
		return 0, err
	}
	// The entry that lasts longest, per topic, among those still running.
	best := map[string]connector.AppSubscription{}
	for _, sub := range list {
		if sub.CallbackURL != callback || (!sub.ExpiresAt.IsZero() && !sub.ExpiresAt.After(now)) {
			continue
		}
		if cur, ok := best[sub.Topic]; !ok || sub.ExpiresAt.After(cur.ExpiresAt) {
			best[sub.Topic] = sub
		}
	}
	n := 0
	var errs []error
	for _, topic := range t.subs.AppTopics() {
		if ctx.Err() != nil {
			// Out of time: the topics left are for the next pass.
			errs = append(errs, ctx.Err())
			break
		}
		var err error
		cur, ok := best[topic]
		switch {
		case !ok:
			err = t.subs.CreateAppSubscription(ctx, topic, callback)
		case cur.ExpiresAt.IsZero() || cur.ExpiresAt.Before(now.Add(appSubsRenewBefore)):
			err = t.subs.RenewAppSubscription(ctx, cur.ID)
		default:
			continue
		}
		if err == nil {
			n++
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %w", topic, err))
		if _, limited := connector.AsRateLimit(err); limited {
			break
		}
	}
	return n, errors.Join(errs...)
}
