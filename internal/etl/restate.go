// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// Applying new rules to stored records, in the background.
//
// A release that corrects a rule corrects what the ETL writes from then on. The
// Restater brings the stored records to the same rule: one process at a time, one
// user after another, in short transactions that each store how far they got
// (ohs_sync.restates), so a pass cut anywhere goes on from there. It takes the
// locks of the writer in the writer's order, so it runs beside uploads, and it
// rests between two transactions so the instance keeps most of its database.

// restateRules is the version of the rules the pass applies. A release that adds or changes a step raises it.
const restateRules = 1

// restateLock is the advisory lock of the process that makes the pass. Losing it
// (its connection dropped) is harmless: see restateStore.
const restateLock = "ohs_sync.restates"

// Defaults of Restater, and how many users one query lists.
const (
	defaultRestateDelay = time.Minute
	defaultRestateEvery = 5 * time.Minute
	defaultRestateShare = 0.5
	restateUsers        = 500
)

// Restater applies the rules of this version to the records stored before it.
type Restater struct {
	Pool  *pgxpool.Pool
	Vault *vault.Vault // nil without a vault
	// Share is the share of the time the pass may work; zero means half.
	Share float64
	// Delay is the wait before the first pass, Every the wait between two, Retry
	// the wait after one that failed. Zero means a minute, five minutes and five
	// minutes.
	Delay, Every, Retry time.Duration
}

// restateStep is one kind of work. run treats what follows after ("" at first) in one transaction and
// returns where it stopped, "" when nothing is left.
type restateStep struct {
	name string
	run  func(ctx context.Context, tx pgx.Tx, sc scope, after string) (next string, err error)
}

// restateSteps are the steps of a pass, in order.
var restateSteps = []restateStep{{"worn", restateWorn}}

// errRestateUsers is a pass that reached every user and failed for some, each
// already logged.
var errRestateUsers = errors.New("etl: restate: the records of some users were not brought up to date")

// Run makes a pass, waits, and starts again until ctx ends, then returns nil: a
// request (restate.Request) can come at any time.
func (r *Restater) Run(ctx context.Context) error {
	wait := cmp.Or(r.Delay, defaultRestateDelay)
	for {
		if sleepCtx(ctx, wait) != nil {
			return nil
		}
		_, err := r.Pass(ctx)
		if ctx.Err() != nil {
			return nil
		}
		wait = cmp.Or(r.Every, defaultRestateEvery)
		if err != nil {
			wait = cmp.Or(r.Retry, defaultRestateEvery)
			if !errors.Is(err, errRestateUsers) {
				slog.WarnContext(ctx, "restate: pass failed; trying again", "error", err, "retry_in", wait)
			}
		}
	}
}

// Pass brings every user who is due up to date and returns how many it did. It
// does nothing while another process is at it. It goes on past a user whose
// records fail, and returns those errors together at the end.
func (r *Restater) Pass(ctx context.Context) (users int, err error) {
	return r.pass(ctx, restateSteps)
}

func (r *Restater) pass(ctx context.Context, steps []restateStep) (int, error) {
	unlock, ok, err := r.lock(ctx)
	if err != nil || !ok {
		return 0, err
	}
	defer unlock()
	start := time.Now()
	p := &pacer{share: cmp.Or(r.Share, defaultRestateShare), since: start}
	var (
		users  int
		failed []error
		last   restateUser
	)
	// The list goes on after the last user of the one before, so users who fail
	// again and again never keep the others from their turn.
	for {
		due, err := r.due(ctx, last)
		if err != nil {
			return users, err
		}
		if len(due) == 0 {
			break
		}
		last = due[len(due)-1]
		for _, u := range due {
			done, step, err := r.user(ctx, steps, u, p)
			if ctx.Err() != nil {
				return users, ctx.Err()
			}
			if done {
				users++
			}
			if err == nil {
				continue
			}
			// The keys or the database out of reach: the next user would fail too.
			if errors.Is(err, vault.ErrProviderUnavailable) || r.Pool.Ping(ctx) != nil {
				return users, err
			}
			slog.WarnContext(ctx, "restate: user failed; trying again later",
				"tenant_id", u.tenant, "user_id", u.user, "step", step, "error", err)
			failed = append(failed, fmt.Errorf("user %s: %w", u.user, err))
			if err := p.rest(ctx); err != nil {
				return users, err
			}
		}
	}
	if users+len(failed) > 0 {
		slog.InfoContext(ctx, "restate: pass done", "users", users, "users_failed", len(failed),
			"rules", restateRules, "duration_ms", time.Since(start).Milliseconds())
	}
	if len(failed) > 0 {
		return users, fmt.Errorf("%w: %w", errRestateUsers, errors.Join(failed...))
	}
	return users, nil
}

// lock takes restateLock on a connection of its own and returns what gives both
// back; ok is false when another process has it (as vault.AutoSealer.lock).
func (r *Restater) lock(ctx context.Context) (unlock func(), ok bool, err error) {
	conn, err := r.Pool.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("etl: restate: %w", err)
	}
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, restateLock).Scan(&ok); err != nil {
		conn.Release()
		return nil, false, fmt.Errorf("etl: restate: %w", err)
	}
	if !ok {
		conn.Release()
		return nil, false, nil
	}
	return func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(uctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, restateLock); err != nil {
			// The lock goes with its session: never back to the pool with it.
			_ = conn.Conn().Close(uctx)
		}
		conn.Release()
	}, true, nil
}

// restateUser is one user of a pass; created orders the list.
type restateUser struct {
	tenant, user uuid.UUID
	created      time.Time
}

// restateDue lists the users to visit after one ($2, $3). It is the one query
// over all users, and reads no health table.
const restateDue = `SELECT u.tenant_id, u.id, u.created_at FROM ohs_core.end_users u
	LEFT JOIN ohs_sync.restates r ON r.tenant_id = u.tenant_id AND r.user_id = u.id
	WHERE u.status = 'active' AND (r.user_id IS NULL OR r.rules < $1 OR r.requested_at IS NOT NULL)
	  AND (u.created_at, u.id) > ($2, $3)
	ORDER BY u.created_at, u.id LIMIT $4`

func (r *Restater) due(ctx context.Context, after restateUser) ([]restateUser, error) {
	rows, err := r.Pool.Query(ctx, restateDue, restateRules, after.created, after.user, restateUsers)
	if err != nil {
		return nil, fmt.Errorf("etl: restate: list users: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (restateUser, error) {
		var u restateUser
		return u, row.Scan(&u.tenant, &u.user, &u.created)
	})
	if err != nil {
		return nil, fmt.Errorf("etl: restate: list users: %w", err)
	}
	return out, nil
}

const (
	// restateStart opens the pass of a user and returns where it goes on. A pass
	// that was cut under the same rules keeps its place and its start, so a
	// request that came since is newer than the start and gets a pass of its own.
	restateStart = `INSERT INTO ohs_sync.restates AS r (tenant_id, user_id, pass_rules, started_at)
	VALUES ($1, $2, $3, clock_timestamp())
	ON CONFLICT (tenant_id, user_id) DO UPDATE SET
		started_at = CASE WHEN r.step <> '' AND r.pass_rules = $3 THEN r.started_at ELSE clock_timestamp() END,
		after = CASE WHEN r.step <> '' AND r.pass_rules = $3 THEN r.after ELSE '' END,
		step = CASE WHEN r.pass_rules = $3 THEN r.step ELSE '' END,
		pass_rules = $3
	RETURNING step, after, started_at`
	// restateStore notes how far a pass got, in the transaction of the work. It
	// finds no row when another process, which took the lock this one lost,
	// finished the user or started over: this one then leaves the user to it. Two
	// that go on from the same place only do some work twice.
	restateStore = `UPDATE ohs_sync.restates SET step = $4, after = $5
	WHERE tenant_id = $1 AND user_id = $2 AND started_at = $3`
	// restateFinish ends a pass. A request that came during it stays.
	restateFinish = `UPDATE ohs_sync.restates SET rules = $4, step = '', after = '', started_at = NULL,
		requested_at = CASE WHEN requested_at >= started_at THEN requested_at END
	WHERE tenant_id = $1 AND user_id = $2 AND started_at = $3`
)

// errRestateTaken is a user another process went on with.
var errRestateTaken = errors.New("etl: restate: another process went on with the user")

// user makes the pass of one user and reports whether it ended; when it fails,
// step is the one it was at. A user who is gone, or whose deletion started, is
// left alone.
func (r *Restater) user(ctx context.Context, steps []restateStep, u restateUser, p *pacer) (done bool, step string, err error) {
	var (
		after   string
		started time.Time
	)
	active, err := r.inTx(ctx, u, func(tx pgx.Tx, sc scope) error {
		return tx.QueryRow(ctx, restateStart, sc.tenant, sc.user, restateRules).Scan(&step, &after, &started)
	})
	if err != nil || !active {
		return false, step, err
	}
	i := slices.IndexFunc(steps, func(s restateStep) bool { return s.name == step })
	if i < 0 {
		i, after = 0, ""
	}
	for i < len(steps) {
		step = steps[i].name
		if err := p.rest(ctx); err != nil {
			return false, step, err
		}
		var next string
		active, err := r.inTx(ctx, u, func(tx pgx.Tx, sc scope) error {
			var err error
			if next, err = steps[i].run(ctx, tx, sc, after); err != nil {
				return err
			}
			sql, args := restateStore, []any{sc.tenant, sc.user, started, step, next}
			switch {
			case next != "":
			case i+1 < len(steps):
				args[3] = steps[i+1].name
			default:
				sql, args = restateFinish, []any{sc.tenant, sc.user, started, restateRules}
			}
			tag, err := tx.Exec(ctx, sql, args...)
			if err != nil {
				return fmt.Errorf("etl: restate: store the progress: %w", err)
			}
			if tag.RowsAffected() == 0 {
				return errRestateTaken
			}
			return nil
		})
		if errors.Is(err, errRestateTaken) {
			return false, step, nil
		}
		if err != nil || !active {
			return false, step, err
		}
		if after = next; next == "" {
			i++
		}
	}
	return true, step, p.rest(ctx)
}

// inTx runs fn in a transaction that holds the user's share lock, as an ETL job
// does: a deletion waits for it, and it never writes for a user whose deletion
// started (false). The scope has the user's zone and keys, and no provider. A
// deadlock, with the compression job for one, is tried again.
func (r *Restater) inTx(ctx context.Context, u restateUser, fn func(tx pgx.Tx, sc scope) error) (bool, error) {
	try := func() (bool, error) {
		sc := scope{tenant: u.tenant, user: u.user}
		// The keys before the transaction, which would wait for a second
		// connection with one in hand. A user whose keys are shredded is not
		// active either: the check below tells that case from a user who misses them.
		var keysErr error
		if r.Vault != nil {
			if sc.uv, keysErr = r.Vault.ForUser(ctx, u.tenant, u.user); keysErr != nil && !errors.Is(keysErr, vault.ErrNoKeys) {
				return false, fmt.Errorf("user keys: %w", keysErr)
			}
		}
		tx, err := r.Pool.Begin(ctx)
		if err != nil {
			return false, fmt.Errorf("etl: restate: begin transaction: %w", err)
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		active, zone, err := userState(ctx, tx, sc, true)
		if err != nil || !active {
			return false, err
		}
		if keysErr != nil {
			return false, fmt.Errorf("user keys: %w", keysErr)
		}
		sc.zone = zone
		if err := liftDecompressionCap(ctx, tx); err != nil {
			return false, fmt.Errorf("etl: restate: %w", err)
		}
		if err := fn(tx, sc); err != nil {
			return false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("etl: restate: commit transaction: %w", err)
		}
		return true, nil
	}
	for attempt := 1; ; attempt++ {
		active, err := try()
		if err == nil || attempt == maxWriteAttempts || !retryableWrite(err) {
			return active, err
		}
		if err := sleepCtx(ctx, time.Duration(attempt)*100*time.Millisecond); err != nil {
			return false, err
		}
	}
}

// pacer keeps a pass to its share of the time: a slow database gets longer rests.
type pacer struct {
	share float64
	since time.Time // when it last rested, or started
}

// restPause is the rest after work that took so long. Unlike the pause of
// vault.AutoSealer it has no upper bound: a month of a user can take longer than
// a batch of rows, and the share must hold for it too.
func restPause(share float64, took time.Duration) time.Duration {
	if share <= 0 || share >= 1 || took <= 0 {
		return 0
	}
	return time.Duration(float64(took) * (1 - share) / share)
}

// rest waits after the work done since the last rest.
func (p *pacer) rest(ctx context.Context) error {
	if pause := restPause(p.share, time.Since(p.since)); pause > 0 {
		if err := sleepCtx(ctx, pause); err != nil {
			return err
		}
	}
	p.since = time.Now()
	return ctx.Err()
}

// --- worn ---

// wornProvider is the one provider whose stored worn column cannot be corrected
// when it is read (model.StoredWorn): its records say their device type, in
// metadata, which is sealed.
const wornProvider = "health_connect"

// wornTables are the tables with a worn column, in the order the writer locks
// them (lockMerged), with the columns the rule reads. A sealed row takes the
// sealed ones from its sealed value.
var wornTables = []struct{ table, columns string }{
	{tQuantity, "quantity_type, product_type, device_model, source_name"},
	{tSleep, ""},
	{tWorkouts, ""},
}

// monthLayout is the form of a month in restates.after.
const monthLayout = "2006-01"

// restateWorn corrects the worn column of a month of Health Connect records
// (model.Worn), and the hourly buckets of the samples it changed. after is the
// last month done.
func restateWorn(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
	from := time.Time{}
	if after != "" {
		last, err := time.Parse(monthLayout, after)
		if err != nil {
			return "", fmt.Errorf("etl: restate: month: %w", err)
		}
		from = last.AddDate(0, 1, 0)
	}
	month, ok, err := nextWornMonth(ctx, tx, sc, from)
	if err != nil || !ok {
		return "", err
	}
	for _, t := range wornTables {
		if err := restateWornRows(ctx, tx, sc, t.table, t.columns, month, month.AddDate(0, 1, 0)); err != nil {
			return "", err
		}
	}
	return month.Format(monthLayout), nil
}

// nextWornMonth is the first month from from on with a record to look at. It
// takes no lock: a record that comes in meanwhile follows the new rule.
func nextWornMonth(ctx context.Context, tx pgx.Tx, sc scope, from time.Time) (time.Time, bool, error) {
	var first time.Time
	for _, t := range wornTables {
		var at time.Time
		err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT %[1]s FROM %[2]s
			WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 AND %[1]s >= $4 ORDER BY %[1]s LIMIT 1`,
			sealTime[t.table], qualified(t.table)), sc.tenant, sc.user, wornProvider, from).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return time.Time{}, false, fmt.Errorf("etl: restate: next month of %s: %w", t.table, err)
		}
		if first.IsZero() || at.Before(first) {
			first = at
		}
	}
	first = first.UTC()
	return time.Date(first.Year(), first.Month(), 1, 0, 0, 0, 0, time.UTC), !first.IsZero(), nil
}

// restateWornRows corrects the worn column of the rows of table in [from, to).
func restateWornRows(ctx context.Context, tx pgx.Tx, sc scope, table, columns string, from, to time.Time) error {
	if err := lockUserTable(ctx, tx, table, sc); err != nil {
		return err
	}
	timeCol := sealTime[table]
	sql := fmt.Sprintf(`SELECT id, content_hash, %[1]s, provider, source_slug, worn, sealed, metadata%[2]s FROM %[3]s
		WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 AND %[1]s >= $4 AND %[1]s < $5`,
		timeCol, prefixed(columns), qualified(table))
	if table != tQuantity {
		// Not every writer of a session or a workout takes the table lock.
		sql += ` ORDER BY id FOR NO KEY UPDATE`
	}
	var (
		ids    []int64
		starts []time.Time
		worn   []bool
		lo, hi time.Time
		hours  = hourSet{}
	)
	for r, err := range openRows(ctx, tx, sc.uv, table, sql, []any{sc.tenant, sc.user, wornProvider, from, to}) {
		if err != nil {
			return fmt.Errorf("etl: restate: %w", err)
		}
		get := func(c string) any { return r[c] }
		var is bool
		if table == tQuantity {
			is = quantityWorn(recordSlug(get), r["metadata"], get)
		} else {
			is = parentWorn(recordSlug(get), r["metadata"])
		}
		if stored, ok := r["worn"].(bool); ok && stored == is {
			continue
		}
		id, _ := r.int("id")
		at, _ := r[timeCol].(time.Time)
		if len(ids) == 0 {
			lo, hi = at, at
		}
		lo, hi = minTime(lo, at), maxTime(hi, at)
		ids, starts, worn = append(ids, id), append(starts, at), append(worn, is)
		if table == tQuantity {
			hours.add(r.text("quantity_type"), at)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// $6 and $7 keep the statement to the chunks, and to the compressed batches,
	// that hold these rows.
	if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %[1]s t SET worn = g.worn
		FROM unnest($3::bigint[], $4::timestamptz[], $5::boolean[]) AS g(id, at, worn)
		WHERE t.tenant_id = $1 AND t.user_id = $2 AND t.id = g.id AND t.%[2]s = g.at AND t.%[2]s BETWEEN $6 AND $7`,
		qualified(table), timeCol), sc.tenant, sc.user, ids, starts, worn, lo, hi); err != nil {
		return fmt.Errorf("etl: restate: worn of %s: %w", table, err)
	}
	return recomputeHourSet(ctx, tx, sc, hours)
}

// prefixed is a list of more columns, after a comma when there are any.
func prefixed(columns string) string {
	if columns == "" {
		return ""
	}
	return ", " + columns
}
