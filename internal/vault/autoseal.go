// SPDX-License-Identifier: AGPL-3.0-only

package vault

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
)

// Sealing in the background what an instance stored before the vault.
//
// `ohs vault seal` does it when an operator runs it. A serving process does
// the same work by itself (OHS_VAULT_AUTO_SEAL): one process at a time, resting
// between two batches so the instance keeps most of its database, one user
// after another so a record that does not convert holds nobody else back.
// Everything it does is resumable, so it stops with the process and goes on
// with the next one.

// autoSealLock is the advisory lock of the process that seals. Losing it (its
// connection dropped) is harmless: two runs side by side convert each row
// once, they only do the reading twice.
const autoSealLock = "ohs_core.vault:auto_seal"

// Defaults of AutoSealer.
const (
	defaultAutoSealDelay   = time.Minute
	defaultAutoSealRetry   = 5 * time.Minute
	defaultAutoSealRecheck = clearRowsEvery
	defaultAutoSealShare   = 0.5
)

// ErrSealBusy is a Pass that did nothing: another process is sealing.
var ErrSealBusy = errors.New("vault: another process is sealing")

// AutoSealer seals what is still stored clear, in the background.
type AutoSealer struct {
	Vault *Vault
	Pool  *pgxpool.Pool
	// Raw is the raw store; nil leaves the raw objects.
	Raw rawstore.Store
	// Rows converts the rows: etl.Sealer{}.
	Rows RowSealer
	// Share is the share of the time the run may work (SealOptions.Share);
	// zero means half.
	Share float64
	// Delay is the wait before the first pass, Retry the wait after a pass
	// that failed (doubled each time, up to Recheck) or found another process
	// at work, Recheck the wait after one that left something it cannot
	// convert. Zero means a minute, five minutes and six hours.
	Delay, Retry, Recheck time.Duration
}

// Run makes passes until nothing is stored clear, then returns nil: a user
// with keys gets nothing written clear, so there is nothing to come back for.
// It returns nil when ctx ends too. A pass that fails is logged and tried
// again; what is left shows in the ohs_vault_clear_rows gauge.
func (a *AutoSealer) Run(ctx context.Context) error {
	recheck := cmp.Or(a.Recheck, defaultAutoSealRecheck)
	retry := cmp.Or(a.Retry, defaultAutoSealRetry)
	backoff, wait := retry, cmp.Or(a.Delay, defaultAutoSealDelay)
	for {
		if !sleep(ctx, wait) {
			return nil
		}
		_, err := a.Pass(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, ErrSealBusy):
			wait = retry
		case err != nil:
			slog.WarnContext(ctx, "vault: sealing what is stored clear failed; trying again", "error", err, "retry_in", backoff)
			wait, backoff = backoff, min(2*backoff, max(recheck, retry))
		default:
			if st := a.Vault.metrics.clearStatus(); st != nil && st.Sealed() {
				return nil
			}
			wait, backoff = recheck, retry
		}
	}
}

// Pass converts everything that is stored clear, once, unless another process
// is at it (ErrSealBusy). It goes on past a user whose data does not convert
// and returns those errors together at the end.
func (a *AutoSealer) Pass(ctx context.Context) (SealReport, error) {
	if st := a.Vault.metrics.clearStatus(); st != nil && st.Sealed() {
		return SealReport{}, nil
	}
	unlock, err := a.lock(ctx)
	if err != nil {
		return SealReport{}, err
	}
	defer unlock()
	before, err := Status(ctx, a.Pool)
	if err != nil {
		return SealReport{}, err
	}
	a.Vault.metrics.SetClearRows(before)
	if before.Sealed() {
		return SealReport{}, nil
	}
	s, err := newSealRun(a.Vault, a.Pool, a.Raw, SealOptions{Rows: a.Rows, KeepGoing: true, Share: cmp.Or(a.Share, defaultAutoSealShare)}, "seal")
	if err != nil {
		return SealReport{}, err
	}
	users, err := clearUsers(ctx, a.Pool)
	if err != nil {
		return SealReport{}, err
	}
	start := time.Now()
	slog.InfoContext(ctx, "vault: sealing what was stored before the vault", "users", len(users),
		"rows", before.ClearRows(), "raw_objects", before.RawObjects)
	err = s.all(ctx, users, true)
	if after, serr := Status(ctx, a.Pool); serr == nil {
		a.Vault.metrics.SetClearRows(after)
		slog.InfoContext(ctx, "vault: sealing pass done", "rows", s.report.TotalRows(), "raw_objects", s.report.RawObjects,
			"rows_left", after.ClearRows(), "raw_objects_left", after.RawObjects, "duration_ms", time.Since(start).Milliseconds())
	}
	return s.report, err
}

// lock takes autoSealLock on a connection of its own and returns what gives
// both back.
func (a *AutoSealer) lock(ctx context.Context) (unlock func(), err error) {
	conn, err := a.Pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("vault: seal: %w", err)
	}
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, autoSealLock).Scan(&ok); err != nil {
		conn.Release()
		return nil, fmt.Errorf("vault: seal: %w", err)
	}
	if !ok {
		conn.Release()
		return nil, ErrSealBusy
	}
	return func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(uctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, autoSealLock); err != nil {
			// The lock goes with its session: never back to the pool with it.
			_ = conn.Conn().Close(uctx)
		}
		conn.Release()
	}, nil
}

// clearUsers lists the active users who have something stored clear, so a
// pass over a large instance visits them alone.
func clearUsers(ctx context.Context, pool *pgxpool.Pool) ([]sealUser, error) {
	var parts []string
	tables := statusTables()
	slices.Sort(tables)
	for _, table := range tables {
		where := ` WHERE sealed IS NULL`
		if slices.Contains(PerPoint, table) {
			where = ``
		}
		parts = append(parts, `SELECT DISTINCT tenant_id, user_id FROM `+pgx.Identifier{"ohs_data", table}.Sanitize()+where)
	}
	parts = append(parts, `SELECT DISTINCT r.tenant_id, r.user_id FROM ohs_sync.raw_objects r WHERE `+unsealedRaw,
		`SELECT DISTINCT tenant_id, user_id FROM ohs_sync.shares WHERE `+clearLabel)
	rows, err := pool.Query(ctx, `SELECT u.tenant_id, u.id FROM (`+strings.Join(parts, ` UNION `)+`) c
		JOIN ohs_core.end_users u ON u.tenant_id = c.tenant_id AND u.id = c.user_id
		WHERE u.status = 'active' ORDER BY u.tenant_id, u.id`)
	if err != nil {
		return nil, fmt.Errorf("vault: list the users with something stored clear: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (sealUser, error) {
		var u sealUser
		return u, r.Scan(&u.tenant, &u.user)
	})
}

// sleep waits for d and reports false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
