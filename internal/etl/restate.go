// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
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
// rests after each transaction so that it works for its share of the time at most
// (Restater.Share).

// restateRules is the version of the rules the pass applies. A release that adds or changes a step raises it.
const restateRules = 6

// restateLock is the advisory lock of the process that makes the pass. Losing it
// (its connection dropped) is harmless: see restateStore.
const restateLock = "ohs_sync.restates"

// Defaults of Restater, and how many users one query lists.
const (
	defaultRestateDelay = time.Minute
	defaultRestateEvery = 5 * time.Minute
	defaultRestateShare = 0.5
	// restateMaxRetry bounds the wait before a user who failed is tried again.
	restateMaxRetry = 6 * time.Hour
	restateUsers    = 100
)

// Restater applies the rules of this version to the records stored before it.
type Restater struct {
	Pool  *pgxpool.Pool
	Vault *vault.Vault // nil without a vault
	// Share is the share of the time the pass may work; zero means half.
	Share float64
	// Delay is the wait before the first pass, Every the wait between two, Retry
	// the wait after one that could not go on, and before a user who failed is
	// tried again, doubled each time up to six hours. Zero means a minute, five
	// minutes and five minutes.
	Delay, Every, Retry time.Duration
	// RetentionDays is OHS_RETENTION_DAYS as it is now, nil or zero for everything. The
	// days whose samples retention may have cut keep the figures they have.
	RetentionDays func() int
	// page is how many users one query lists; zero means restateUsers.
	page int
	now  func() time.Time // time.Now when nil
}

// restateStep is one kind of work. run treats what follows after ("" at first) in one transaction and
// returns where it stopped, "" when nothing is left.
type restateStep struct {
	name string
	run  func(ctx context.Context, tx pgx.Tx, sc scope, after string) (next string, err error)
}

// partError is a part of a step whose records do not open (vault.ErrOpen). part
// names it for the operator, next is where the step goes on without it. The pass
// goes past it once the same part has failed for longer than a key stays cached:
// until then the keys can be the ones that are old.
type partError struct {
	part, next string
	err        error
}

func (e *partError) Error() string { return e.err.Error() }
func (e *partError) Unwrap() error { return e.err }

// asideOnOpen makes err a partError when it is a record that does not open.
func asideOnOpen(err error, part, next string) error {
	if errors.Is(err, vault.ErrOpen) {
		return &partError{part: part, next: next, err: err}
	}
	return err
}

// restateSteps are the steps of a pass, in order. The dates come first (restate_dates.go):
// the days are derived from the samples in their place.
var restateSteps = []restateStep{{"dates", restateDates}, {"worn", restateWorn}, {"days", restateDays}}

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

// Pass brings every user who is due up to date and returns how many it did, one
// who asked again meanwhile counted twice. It does nothing while another process is
// at it. It goes on past a user whose records fail, and returns those errors
// together at the end.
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
		// over are the users with no more turn as one who asked: they had it, or
		// failed in this pass. barred are those of them who asked again, the only
		// ones the query must leave out.
		over, broken = map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
		barred       = []uuid.UUID{} // not nil, which is NULL in the query
	)
	visit := func(u restateUser) error {
		done, step, err := r.user(ctx, steps, u, p)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if done {
			users++
		}
		if err == nil {
			return nil
		}
		// The keys or the database out of reach: the next user would fail too.
		if errors.Is(err, vault.ErrProviderUnavailable) || r.Pool.Ping(ctx) != nil {
			return err
		}
		slog.WarnContext(ctx, "restate: user failed; trying again later",
			"tenant_id", u.tenant, "user_id", u.user, "step", step, "error", err)
		over[u.user], broken[u.user] = true, true
		failed = append(failed, fmt.Errorf("user %s: %w", u.user, err))
		return p.rest(ctx)
	}
	// A first pass over everyone can last for days: before each page of it come
	// those who asked for a pass, their turn in it over or still to come. A user
	// has two turns at most, one in the pages and one for asking, so the pass ends.
	// A page goes on after the last user of the one before, so users who fail never
	// keep the others from their turn.
	for {
		asked, err := r.list(ctx, restateAsked, barred)
		if err != nil {
			return users, err
		}
		for _, u := range asked {
			if over[u.user] {
				barred = append(barred, u.user)
				continue
			}
			over[u.user] = true
			if err := visit(u); err != nil {
				return users, err
			}
		}
		// After those who asked, who are in it only when they asked again.
		due, err := r.list(ctx, restateDue, restateRules, last.created, last.user)
		if err != nil {
			return users, err
		}
		if len(asked)+len(due) == 0 {
			break
		}
		for _, u := range due {
			last = u
			if broken[u.user] {
				continue
			}
			if err := visit(u); err != nil {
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

// restateUser is one user of a pass; created orders the list, and step and started
// are where a pass that was cut had got and when it started.
type restateUser struct {
	tenant, user uuid.UUID
	created      time.Time
	step         string
	started      *time.Time
}

// The users to visit: restateDue lists those after one ($2, $3), restateAsked
// those who asked for a pass, without some ($1). The latest request
// comes first: one for everyone (restate.RequestAll) must not hold up the user who
// changes something after it, and restateDue reaches the others in order. They are
// the queries over all users, and read no health table.
const (
	restateFrom = `SELECT u.tenant_id, u.id, u.created_at, coalesce(r.step, ''), r.started_at FROM ohs_core.end_users u
	LEFT JOIN ohs_sync.restates r ON r.tenant_id = u.tenant_id AND r.user_id = u.id
	WHERE u.status = 'active' AND (r.retry_at IS NULL OR r.retry_at <= clock_timestamp())`
	restateDue = restateFrom + ` AND (r.user_id IS NULL OR r.rules < $1 OR r.requested_at IS NOT NULL)
	  AND (u.created_at, u.id) > ($2, $3) ORDER BY u.created_at, u.id LIMIT $4`
	restateAsked = restateFrom + ` AND r.requested_at IS NOT NULL AND u.id <> ALL($1::uuid[])
	ORDER BY r.requested_at DESC, u.id LIMIT $2`
)

// list runs restateDue or restateAsked for one page.
func (r *Restater) list(ctx context.Context, sql string, args ...any) ([]restateUser, error) {
	rows, err := r.Pool.Query(ctx, sql, append(args, cmp.Or(r.page, restateUsers))...)
	if err != nil {
		return nil, fmt.Errorf("etl: restate: list users: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (restateUser, error) {
		var u restateUser
		return u, row.Scan(&u.tenant, &u.user, &u.created, &u.step, &u.started)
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
		set_aside = CASE WHEN r.step <> '' AND r.pass_rules = $3 THEN r.set_aside ELSE '{}' END,
		attempts = CASE WHEN r.pass_rules = $3 THEN r.attempts ELSE 0 END,
		failed_at = CASE WHEN r.pass_rules = $3 THEN r.failed_at END,
		failed_part = CASE WHEN r.pass_rules = $3 THEN r.failed_part ELSE '' END,
		pass_rules = $3
	RETURNING step, after, started_at`
	// restateStore notes how far a pass got, in the transaction of the work. It
	// finds no row when another process, which took the lock this one lost,
	// finished the user or started over: this one then leaves the user to it. Two
	// that go on from the same place only do some work twice.
	restateStore = `UPDATE ohs_sync.restates SET step = $4, after = $5, set_aside = set_aside || $6::text[],
		attempts = 0, retry_at = NULL, failed_at = NULL, failed_part = ''
	WHERE tenant_id = $1 AND user_id = $2 AND started_at = $3`
	// restateFinish ends a pass. A request that came during it stays.
	restateFinish = `UPDATE ohs_sync.restates SET rules = $4, step = '', after = '', started_at = NULL,
		set_aside = set_aside || $5::text[], attempts = 0, retry_at = NULL, failed_at = NULL, failed_part = '',
		requested_at = CASE WHEN requested_at >= started_at THEN requested_at END
	WHERE tenant_id = $1 AND user_id = $2 AND started_at = $3`
	// restateFailed notes a failure and when to try again: $5 later, doubled each
	// time up to $6. $4 is the part whose records do not open, '' for another
	// failure; the statement says whether it is the one that has not opened for
	// longer than $7. It finds no row when the pass is not the one started at $3 any
	// more, as restateStore, and gives a user who is gone none.
	restateFailed = `INSERT INTO ohs_sync.restates AS r (tenant_id, user_id, attempts, retry_at)
	SELECT u.tenant_id, u.id, 1, clock_timestamp() + $5::interval
	FROM ohs_core.end_users u WHERE u.tenant_id = $1 AND u.id = $2 AND u.status = 'active' FOR KEY SHARE OF u
	ON CONFLICT (tenant_id, user_id) DO UPDATE SET attempts = r.attempts + 1,
		retry_at = clock_timestamp() + least($5::interval * power(2, least(r.attempts, 20)), $6::interval),
		failed_at = CASE WHEN $4 = '' THEN NULL WHEN r.failed_part = $4 THEN coalesce(r.failed_at, clock_timestamp())
			ELSE clock_timestamp() END,
		failed_part = $4
	WHERE r.started_at IS NOT DISTINCT FROM $3
	RETURNING coalesce(r.failed_at < now() - $7::interval, false)`
)

// errRestateTaken is a user another process went on with, or who is gone.
var errRestateTaken = errors.New("etl: restate: another process went on with the user")

// user makes the pass of one user and reports whether it ended; when it fails,
// step is the one it was at. A user who is gone, or whose deletion started, is
// left alone.
func (r *Restater) user(ctx context.Context, steps []restateStep, u restateUser, p *pacer) (done bool, step string, err error) {
	var (
		after   string
		started time.Time
	)
	step = cmp.Or(u.step, steps[0].name)
	began := time.Now()
	active, err := r.inTx(ctx, u, func(tx pgx.Tx, sc scope) error {
		return tx.QueryRow(ctx, restateStart, sc.tenant, sc.user, restateRules).Scan(&step, &after, &started)
	})
	if err != nil {
		_, ferr := r.failed(ctx, u, u.started, began, "", err)
		if errors.Is(ferr, errRestateTaken) {
			return false, step, nil
		}
		return false, step, errors.Join(err, ferr)
	}
	if !active {
		return false, step, nil
	}
	i := slices.IndexFunc(steps, func(s restateStep) bool { return s.name == step })
	if i < 0 {
		i, after = 0, ""
	}
	// store notes in tx that the pass got to next in the step, past the part aside
	// names, if any.
	store := func(tx pgx.Tx, sc scope, next string, aside ...string) error {
		sql, args := restateStore, []any{sc.tenant, sc.user, started, step, next, append([]string{}, aside...)}
		switch {
		case next != "":
		case i+1 < len(steps):
			args[3] = steps[i+1].name
		default:
			sql, args = restateFinish, []any{sc.tenant, sc.user, started, restateRules, args[5]}
		}
		tag, err := tx.Exec(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("etl: restate: store the progress: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return errRestateTaken
		}
		return nil
	}
	for i < len(steps) {
		step = steps[i].name
		if err := p.rest(ctx); err != nil {
			return false, step, err
		}
		var next string
		began := time.Now()
		active, err := r.inTx(ctx, u, func(tx pgx.Tx, sc scope) error {
			var err error
			if next, err = steps[i].run(ctx, tx, sc, after); err != nil {
				return err
			}
			return store(tx, sc, next)
		})
		if err != nil && !errors.Is(err, errRestateTaken) {
			var (
				part *partError
				name string
			)
			if errors.As(err, &part) {
				name = step + " " + part.part
			}
			long, ferr := r.failed(ctx, u, &started, began, name, err)
			if errors.Is(ferr, errRestateTaken) {
				return false, step, nil
			}
			if ferr != nil || !long {
				return false, step, errors.Join(err, ferr)
			}
			next = part.next
			active, err = r.inTx(ctx, u, func(tx pgx.Tx, sc scope) error { return store(tx, sc, next, name) })
			if err == nil && active {
				slog.WarnContext(ctx, "restate: part set aside", "tenant_id", u.tenant, "user_id", u.user, "step", step)
			}
		}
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

// failed notes that the pass of u that started at started failed with cause
// (restateFailed) and reports whether part, a part whose records do not open or "",
// can be set aside. It can when the attempt began longer after its first failure
// than a key stays cached: an attempt reads the keys when it begins (began), so how
// long it took says nothing. What is no fault of the user, a stop or the keys or the
// database out of reach, is not noted. It returns errRestateTaken when the user is
// not this process's any more.
func (r *Restater) failed(ctx context.Context, u restateUser, started *time.Time, began time.Time, part string, cause error) (long bool, err error) {
	if ctx.Err() != nil || errors.Is(cause, vault.ErrProviderUnavailable) || r.Pool.Ping(ctx) != nil {
		return false, nil
	}
	var ttl time.Duration
	if r.Vault != nil {
		ttl = r.Vault.CacheTTL()
	}
	retry := cmp.Or(r.Retry, defaultRestateEvery)
	err = r.Pool.QueryRow(ctx, restateFailed, u.tenant, u.user, started, part, retry,
		max(retry, restateMaxRetry), ttl+time.Since(began)).Scan(&long)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errRestateTaken
	}
	if err != nil {
		return false, fmt.Errorf("etl: restate: note a failure: %w", err)
	}
	return long, nil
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
		sc.kept = r.kept()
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

// kept is the instant before which retention may have cut samples, or zero. Its last
// run was before now, so its cutoff was no later, unless the setting was raised since.
func (r *Restater) kept() time.Time {
	if r.RetentionDays == nil {
		return time.Time{}
	}
	days := r.RetentionDays()
	if days <= 0 {
		return time.Time{}
	}
	now := time.Now
	if r.now != nil {
		now = r.now
	}
	return now().UTC().AddDate(0, 0, -days)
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

// The forms of a part of the step in restates.after: a month up to its end, or a
// day of a month that is done in days.
const (
	monthLayout = "2006-01"
	dayLayout   = time.DateOnly
)

// wornDense is how many samples a transaction takes at most, unless one day has
// more: a month with more is done day by day.
var wornDense = 100_000

// restateWorn corrects the worn column of a month of Health Connect records, or of
// a day of a month with many (model.Worn), and the hourly buckets of the samples it
// changed. after is the last month or day done.
func restateWorn(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
	from := time.Time{}
	if after != "" {
		day, err := time.Parse(dayLayout, after)
		if from = day.AddDate(0, 0, 1); err != nil {
			month, err := time.Parse(monthLayout, after)
			if err != nil {
				return "", fmt.Errorf("etl: restate: a part that is neither a month nor a day: %w", err)
			}
			from = month.AddDate(0, 1, 0)
		}
	}
	from, to, part, err := nextWornPart(ctx, tx, sc, from)
	if err != nil || part == "" {
		return "", err
	}
	for _, t := range wornTables {
		if err := restateWornRows(ctx, tx, sc, t.table, t.columns, from, to); err != nil {
			return "", asideOnOpen(err, part, part)
		}
	}
	return part, nil
}

// nextWornPart is the first day from from on with a record to look at, and either
// its end or the end of its month (to), named as after names it; part is "" when
// there is none. It takes no lock: a record that comes in meanwhile follows the new
// rule.
func nextWornPart(ctx context.Context, tx pgx.Tx, sc scope, from time.Time) (lo, to time.Time, part string, err error) {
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
			return lo, to, "", fmt.Errorf("etl: restate: next part of %s: %w", t.table, err)
		}
		if first.IsZero() || at.Before(first) {
			first = at
		}
	}
	if first.IsZero() {
		return lo, to, "", nil
	}
	first = first.UTC()
	lo = time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC)
	to = time.Date(first.Year(), first.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	var many bool
	if err := tx.QueryRow(ctx, `SELECT count(*) > $6 FROM (SELECT 1 FROM ohs_data.quantity_samples
		WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 AND start_date >= $4 AND start_date < $5 LIMIT $6 + 1) s`,
		sc.tenant, sc.user, wornProvider, lo, to, wornDense).Scan(&many); err != nil {
		return lo, to, "", fmt.Errorf("etl: restate: size of a month: %w", err)
	}
	if many {
		return lo, lo.AddDate(0, 0, 1), lo.Format(dayLayout), nil
	}
	return lo, to, lo.Format(monthLayout), nil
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
	// $6 and $7 keep the statement to the chunks between the first and the last of
	// these rows. In a compressed one it decompresses every batch of the user
	// between the two, those without a row to correct included: two rows at the ends
	// of a month of 89,280 took 0.7 s and left them all uncompressed, until the
	// compression policy runs.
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

// --- days ---

// daysDense is how many samples of the daily totals of one provider a transaction reads at
// most, unless one day has more: a month with more is done day by day.
var daysDense = 100_000

// restateDays derives the days of a month again, or a day of a month with many
// samples, for one provider: the rules of the merge and the user's order of
// sources, applied to what is stored. after is "provider|2026-04", or
// "provider|2026-04-14" inside a month that is done in days. It goes month by
// month, and through the providers of a month by name. It writes no sample, so it
// takes the locks of the derived days and no other. The days whose samples retention
// may have cut stay as they are (scope.kept).
func restateDays(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
	// Before the look for a part: an upload under way can hold the first records of
	// one, derived with the order of sources the pass is here to replace.
	if err := lockDays(ctx, tx, sc); err != nil {
		return "", fmt.Errorf("etl: restate: %w", err)
	}
	provider, from, to, part, err := nextDaysPart(ctx, tx, sc, after)
	if err != nil || part == "" {
		return "", err
	}
	days := map[dayKey]*time.Location{}
	for day := from; day.Before(to); day = day.AddDate(0, 0, 1) {
		days[dayKey{provider: provider, day: day}] = sc.location(nil)
	}
	if _, _, err := deriveDailySummaries(ctx, tx, sc, days); err != nil {
		return "", asideOnOpen(fmt.Errorf("etl: restate: %w", err), part, part)
	}
	return part, nil
}

const (
	// daysNext is the first day from $3 on that can have a total: that of the
	// first derived row, of the first additive sample ($4) by its earliest local
	// date, or of the first heart sample ($5) by the earliest date its provider can
	// give it (meanBefore, meanAfter). Any provider will do, so it stops at the first
	// row. The month it leads to can have nothing.
	daysNext = `SELECT least(
		(SELECT summary_date FROM ohs_data.daily_summaries
			WHERE tenant_id = $1 AND user_id = $2 AND derived AND summary_date >= $3::date ORDER BY summary_date LIMIT 1),
		(SELECT greatest($3::date, ((start_date AT TIME ZONE 'UTC') - INTERVAL '12 hours')::date) FROM ohs_data.quantity_samples
			WHERE tenant_id = $1 AND user_id = $2 AND quantity_type = ANY($4)
			  AND start_date >= ($3::date::timestamp AT TIME ZONE 'UTC') - INTERVAL '14 hours' ORDER BY start_date LIMIT 1),
		(SELECT greatest($3::date, ((start_date AT TIME ZONE 'UTC') - INTERVAL '8 days')::date) FROM ohs_data.quantity_samples
			WHERE tenant_id = $1 AND user_id = $2 AND quantity_type = ANY($5)
			  AND start_date >= ($3::date::timestamp AT TIME ZONE 'UTC') - INTERVAL '39 hours' ORDER BY start_date LIMIT 1))`
	// daysProviders are the providers after $5 with a derived row, an additive
	// sample or a heart sample ($7, meanSamples) in [$3, $6).
	daysProviders = `SELECT min(p) FROM (
		SELECT provider COLLATE "C" AS p FROM ohs_data.daily_summaries
			WHERE tenant_id = $1 AND user_id = $2 AND derived AND summary_date >= $3::date AND summary_date < $6::date
		UNION ALL
		SELECT provider COLLATE "C" FROM ohs_data.quantity_samples
			WHERE tenant_id = $1 AND user_id = $2 AND quantity_type = ANY($4)
			  AND start_date >= ($3::date::timestamp AT TIME ZONE 'UTC') - INTERVAL '14 hours'
			  AND start_date < ($6::date::timestamp AT TIME ZONE 'UTC') + INTERVAL '12 hours'
		UNION ALL
		SELECT provider COLLATE "C" FROM ohs_data.quantity_samples
			WHERE tenant_id = $1 AND user_id = $2 AND quantity_type = ANY($7)
			  AND start_date >= ($3::date::timestamp AT TIME ZONE 'UTC') - INTERVAL '39 hours'
			  AND start_date < ($6::date::timestamp AT TIME ZONE 'UTC') + INTERVAL '8 days'
			  AND (summary_date >= $3::date AND summary_date < $6::date OR summary_date IS NULL
			    AND greatest(end_date, start_date) BETWEEN ($3::date::timestamp AT TIME ZONE 'UTC') - INTERVAL '14 hours'
			      AND ($6::date::timestamp AT TIME ZONE 'UTC') + INTERVAL '12 hours')) s
		WHERE p > $5`
	// daysMany says whether a provider has more than $7 additive samples there.
	daysMany = `SELECT count(*) > $7 FROM (SELECT 1 FROM ohs_data.quantity_samples
		WHERE tenant_id = $1 AND user_id = $2 AND quantity_type = ANY($4) AND provider = $5
		  AND start_date >= ($3::date::timestamp AT TIME ZONE 'UTC') - INTERVAL '14 hours'
		  AND start_date < ($6::date::timestamp AT TIME ZONE 'UTC') + INTERVAL '12 hours' LIMIT $7 + 1) s`
)

// nextDaysPart is the part of the step that follows after: the days from from up
// to to of provider, named as after names it; part is "" when nothing is left.
// The caller holds the lock of the user's days.
func nextDaysPart(ctx context.Context, tx pgx.Tx, sc scope, after string) (provider string, from, to time.Time, part string, err error) {
	fail := func(err error) (string, time.Time, time.Time, string, error) {
		return "", from, to, "", fmt.Errorf("etl: restate: next days: %w", err)
	}
	var month time.Time
	if after != "" {
		cut := strings.LastIndexByte(after, '|')
		if cut < 0 {
			return fail(errors.New("a part without a provider"))
		}
		provider = after[:cut]
		if day, err := time.Parse(dayLayout, after[cut+1:]); err == nil {
			from, month = day.AddDate(0, 0, 1), time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
		} else if month, err = time.Parse(monthLayout, after[cut+1:]); err != nil {
			return fail(fmt.Errorf("a part that is neither a month nor a day: %w", err))
		}
	}
	// The rest of a month done in days goes on with the same provider.
	inMonth := !from.IsZero() && from.Month() == month.Month()
	for !inMonth {
		if !month.IsZero() {
			from, to = month, month.AddDate(0, 1, 0)
			var next *string
			if err := tx.QueryRow(ctx, daysProviders, sc.tenant, sc.user, from, dayTypes, provider, to, meanTypes).Scan(&next); err != nil {
				return fail(err)
			}
			if next != nil {
				provider = *next
				break
			}
			month = to
		}
		var day *time.Time
		if err := tx.QueryRow(ctx, daysNext, sc.tenant, sc.user, month, dayTypes, meanTypes).Scan(&day); err != nil {
			return fail(err)
		}
		if day == nil {
			return "", from, to, "", nil
		}
		provider, month = "", time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	to = month.AddDate(0, 1, 0)
	var many bool
	if err := tx.QueryRow(ctx, daysMany, sc.tenant, sc.user, from, dayTypes, provider, to, daysDense).Scan(&many); err != nil {
		return fail(err)
	}
	if many {
		return provider, from, from.AddDate(0, 0, 1), provider + "|" + from.Format(dayLayout), nil
	}
	return provider, from, to, provider + "|" + month.Format(monthLayout), nil
}
