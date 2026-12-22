// SPDX-License-Identifier: AGPL-3.0-only

// Package hostedmetrics counts how the project keys of a hosted instance
// read samples: response classes and empty or nonempty results by project
// and UTC day, and the first complete read of each project and day. It also
// notes the first live sync of each project (LiveSyncs). It is off unless the
// operator turns it on (OHS_HOSTED_READ_METRICS), it writes to the instance's
// own database and sends nothing.
//
// A request only adds to a map in memory. Every few seconds the map is
// swapped for an empty one and written in one transaction. The run row of
// the process (hosted_runs) says up to when everything it observed is
// stored, and hosted_gaps what was lost and between which instants.
package hostedmetrics

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// flushEvery is how often a run flushes, with something to write or not:
	// the flush is also what says that the process is there.
	flushEvery = 5 * time.Second
	// abandonAfter is how long a run may go without a flush before another
	// one closes it.
	abandonAfter = 2 * time.Minute
	// settleAfter is how long the flushes of a process must have gone through
	// before it takes a silent run for a dead one: when the database was away
	// from everyone, the others are about to flush again.
	settleAfter = 30 * time.Second
	// maxKeys bounds the distinct counters and first reads held in memory.
	maxKeys = 10_000
	// writeTimeout bounds one try of a write, closeTimeout the whole of
	// Close, closeRetry the wait between its tries.
	writeTimeout = 5 * time.Second
	closeTimeout = 3 * time.Second
	closeRetry   = 250 * time.Millisecond
	// retentionDays is how many whole UTC days are kept, besides today.
	retentionDays = 7
)

// options are the knobs tests turn.
type options struct {
	now              func() time.Time
	every            time.Duration
	keys             int
	writeIn, closeIn time.Duration
}

// Recorder counts reads and writes the counts from one goroutine. A nil
// Recorder is disabled.
type Recorder struct {
	pool *pgxpool.Pool
	opts options

	stop chan struct{}
	done chan struct{}
	// cancel ends the write in hand, for Close.
	cancel context.CancelFunc

	dropped atomic.Int64

	mu  sync.Mutex
	cur aggregate
	// held is how many keys the batch being written holds.
	held int
	// floor is the last swap: what is observed from there on counts at that
	// instant or later, so what a flush called complete stays complete.
	floor  time.Time
	closed bool

	// The rest belongs to the goroutine that flushes.
	run run
	// batch is what the last flush did not get an answer for.
	batch *batch
	// failed counts the flushes that failed in a row. unsettled is the last
	// of them, the last one after a pause, or the start.
	failed    int
	unsettled time.Time
	// reported is how much of dropped was logged.
	reported int64
	// expired is the UTC day old rows were last deleted, expiryFailed true
	// since a try that did not go through.
	expired      time.Time
	expiryFailed bool
}

// run is the row of this process in hosted_runs.
type run struct {
	id         uuid.UUID
	registered bool
	started    time.Time
	// seq and through are its last flush.
	seq     int64
	through time.Time
	// cutOff is the gap to record with the row, when it follows a run that
	// was cut off.
	cutOff *gap
}

// gap is what a run lost. dropped is nil when nobody knows how many reads.
type gap struct {
	run           uuid.UUID
	from, through time.Time
	dropped       *int64
}

// batch is one flush.
type batch struct {
	aggregate
	seq     int64
	through time.Time
	// last closes the run.
	last bool
}

// New starts a Recorder on pool, or returns the disabled one. Close it once
// the HTTP server has stopped and before the pool closes. A database that
// does not take the run yet does not fail the start: it is tried again with
// each flush.
func New(pool *pgxpool.Pool, enabled bool) *Recorder {
	if !enabled {
		return nil
	}
	return open(pool, options{now: time.Now, every: flushEvery, keys: maxKeys, writeIn: writeTimeout, closeIn: closeTimeout})
}

func open(pool *pgxpool.Pool, o options) *Recorder {
	r := &Recorder{pool: pool, opts: o, stop: make(chan struct{}), done: make(chan struct{}),
		cur: newAggregate(), run: run{id: uuid.New()}, unsettled: instant(o.now())}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	// Before the first request, so that a process killed at any time leaves
	// a run to close.
	first, stopFirst := context.WithTimeout(ctx, o.writeIn)
	defer stopFirst()
	r.tick(first)
	go r.loop(ctx)
	return r
}

// ObserveRead counts one answer of the samples route: its response class,
// and for a complete 200 to a project key its result and maybe the first
// read of the day. Without a project key there is no project to name and
// tenantID is ignored. It only takes a mutex, whatever the database does.
func (r *Recorder) ObserveRead(tenantID uuid.UUID, at time.Time, status int, complete, externalProjectKey, nonempty bool) {
	if r == nil || status < 200 || status > 599 {
		return
	}
	if !externalProjectKey {
		tenantID = uuid.Nil
	}
	class := [...]string{"2xx", "3xx", "4xx", "5xx"}[status/100-2]
	result := "empty"
	if nonempty {
		result = "nonempty"
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.dropped.Add(1)
		return
	}
	at = later(instant(at), r.floor)
	day, room := utcDay(at), r.opts.keys-r.held
	r.cur.reads++
	fits := r.cur.count(counterKey{day, tenantID, metricRequests, samplesRead, class}, 1, room)
	if status == 200 && complete && tenantID != uuid.Nil {
		fits = r.cur.count(counterKey{day, tenantID, metricResults, samplesRead, result}, 1, room) && fits
		fits = r.cur.first(tenantID, at, room) && fits
	}
	if !fits {
		r.cur.dropped++
		r.dropped.Add(1)
	}
}

// Dropped is how many reads were not counted in full: no room for one more
// key, or a run that another process closed, each inside a gap, and what came
// after Close.
func (r *Recorder) Dropped() int64 {
	if r == nil {
		return 0
	}
	return r.dropped.Load()
}

// Close stops counting, writes what is left and closes the run with it, for
// at most closeTimeout in all. A run it could not close is closed by another
// process later, as a gap. Closing twice is fine.
func (r *Recorder) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		time.AfterFunc(r.opts.closeIn, r.cancel)
		close(r.stop)
	}
	r.mu.Unlock()
	<-r.done
}

func (r *Recorder) loop(ctx context.Context) {
	defer close(r.done)
	defer r.cancel()
	t := time.NewTicker(r.opts.every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			r.tick(ctx)
		case <-r.stop:
			r.finish(ctx)
			return
		}
	}
}

// tick flushes, and once a UTC day deletes what is too old.
func (r *Recorder) tick(ctx context.Context) {
	err := r.flush(ctx, false)
	r.report(err)
	today := utcDay(r.now())
	if err != nil || r.expired.Equal(today) {
		return
	}
	// Not a failed flush: the counts are stored, and this run may go on
	// closing the dead ones.
	err = r.expire(ctx, today.AddDate(0, 0, -retentionDays))
	switch {
	case err == nil:
		if r.expiryFailed {
			slog.Info("hostedmetrics: old rows are deleted again")
		}
		r.expired, r.expiryFailed = today, false
	case !r.expiryFailed:
		slog.Warn("hostedmetrics: old rows are not deleted, tried again with each flush", "cause", cause(err))
		r.expiryFailed = true
	}
}

// finish is the last flush, tried until it is written or ctx ends.
func (r *Recorder) finish(ctx context.Context) {
	for {
		err := r.flush(ctx, true)
		r.report(err)
		if err == nil {
			return
		}
		select {
		case <-time.After(closeRetry):
		case <-ctx.Done():
			reads := r.swap(true).reads
			if r.batch != nil {
				reads += r.batch.reads
			}
			slog.Warn("hostedmetrics: stopped before the last read counts were written", "reads", reads, "cause", cause(err))
			return
		}
	}
}

// flush writes the batch a failed flush left, if any, then what was observed
// since. last closes the run with it. A batch that fails is kept for the
// next call, and what comes in meanwhile is counted apart.
func (r *Recorder) flush(ctx context.Context, last bool) error {
	for {
		if !r.run.registered {
			if err := r.register(ctx); err != nil {
				return err
			}
		}
		fresh := r.batch == nil
		if fresh {
			r.batch = r.swap(last)
		}
		// Nothing failed when every process was paused at once, as on a
		// sleeping laptop, but the others are about to flush again too. They
		// may have flushed a little before this one did.
		if r.batch.through.Sub(r.run.through) > abandonAfter-settleAfter {
			r.unsettled = r.batch.through
		}
		err := r.write(ctx, r.batch)
		var cut cutOffError
		if errors.As(err, &cut) {
			r.restart(cut.stored)
			continue
		}
		if err != nil {
			return err
		}
		written := r.batch
		r.run.seq, r.run.through, r.batch = written.seq, written.through, nil
		r.hold(0)
		if fresh || written.last {
			return nil
		}
	}
}

// swap takes what was observed so far. The instant is read under the mutex:
// everything earlier is in this batch or in one before it.
func (r *Recorder) swap(last bool) *batch {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.floor = later(r.now(), r.floor)
	b := &batch{aggregate: r.cur, seq: r.run.seq + 1, through: r.floor, last: last}
	r.cur, r.held = newAggregate(), b.keys()
	return b
}

func (r *Recorder) hold(keys int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = keys
}

// restart follows a run that was cut off. Either this process was away from
// the database for too long and another one closed its run: its days may be
// published without what it holds. Or the database lost commits, in a failover
// or a restore. What came after stored is lost, inside one gap, and the
// process goes on under a new run.
func (r *Recorder) restart(stored time.Time) {
	lost := r.swap(false)
	reads := r.batch.reads + lost.reads
	// Those that did not fit were counted when they came.
	r.dropped.Add(reads - r.batch.dropped - lost.dropped)
	g := &gap{run: r.run.id, from: stored, through: lost.through}
	if stored.Equal(r.run.through) {
		g.dropped = &reads
	}
	r.run = run{id: uuid.New(), cutOff: g}
	r.batch = nil
	r.hold(0)
}

// report logs when writing starts to fail and when it works again, and what
// was dropped since the last tick. Counts only.
func (r *Recorder) report(err error) {
	switch {
	case err != nil:
		if r.failed == 0 {
			slog.Warn("hostedmetrics: the database does not take the read counts, they are kept and tried again", "cause", cause(err))
		}
		r.failed++
		r.unsettled = r.now()
	case r.failed > 0:
		slog.Info("hostedmetrics: the read counts are written again", "failed_tries", r.failed)
		r.failed = 0
	}
	if n := r.dropped.Load(); n > r.reported {
		slog.Warn("hostedmetrics: reads not counted", "dropped", n-r.reported)
		r.reported = n
	}
}

// cause names a failure without the text of err, which for a connection
// holds the address and user of the database.
func cause(err error) string {
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr):
		return "SQLSTATE " + pgErr.Code
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "no answer in time"
	}
	return "no connection"
}

func (r *Recorder) now() time.Time { return instant(r.opts.now()) }

// instant is t as the database keeps it: UTC wall clock, to the microsecond.
func instant(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }
