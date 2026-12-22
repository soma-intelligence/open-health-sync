// SPDX-License-Identifier: AGPL-3.0-only

package hostedmetrics

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Queue owns one background writer. A nil queue is disabled.
type Queue struct {
	pool    *pgxpool.Pool
	runID   uuid.UUID
	pending chan observation
	loss    chan struct{}
	done    chan struct{}
	drain   chan struct{}
	mu      sync.RWMutex
	closed  bool
}

// New starts a writer only when explicitly enabled.
func New(pool *pgxpool.Pool, enabled bool) *Queue {
	if !enabled {
		return nil
	}
	q := &Queue{
		pool: pool, runID: uuid.New(), pending: make(chan observation, 256),
		loss: make(chan struct{}, 1), done: make(chan struct{}), drain: make(chan struct{}),
	}
	go q.run()
	return q
}

// Close drains after HTTP shutdown, before the pool closes.
func (q *Queue) Close() {
	if q == nil {
		return
	}
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.pending)
		time.AfterFunc(2*time.Second, func() { close(q.drain) })
	}
	q.mu.Unlock()
	<-q.done
}

func (q *Queue) exec(sql string, args ...any) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := q.pool.Exec(ctx, sql, args...)
	return err == nil
}

func (q *Queue) run() {
	defer close(q.done)
	const marker = `INSERT INTO ohs_core.hosted_gaps(run_id,reason) VALUES($1,$2) ON CONFLICT DO NOTHING`
	restarted := q.exec(marker, q.runID, "restart")
	lost, marked := !restarted, false
	paused := false
	// Retry idempotent markers even on a quiet API. Never blindly retry an
	// increment whose commit is uncertain; invalidate coverage instead.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-q.loss:
			lost = true
		case <-tick.C:
			paused = false
			if !restarted {
				restarted = q.exec(marker, q.runID, "restart")
			}
		case <-q.drain:
			if !marked {
				q.exec(marker, q.runID, "loss")
			}
			return
		case o, ok := <-q.pending:
			if !ok {
				if !restarted {
					q.exec(marker, q.runID, "restart")
				}
				if !marked && (lost || len(q.loss) > 0) {
					q.exec(marker, q.runID, "loss")
				}
				return
			}
			if paused || !restarted {
				continue
			}
			if !q.exec(record, o.at, o.class, o.result, o.tenant) {
				lost = true
				paused = true
			}
		}
		if lost && !marked && restarted {
			marked = q.exec(marker, q.runID, "loss")
			if !marked {
				paused = true
			}
		}
	}
}

// One statement commits the response class, optional result and milestone
// together. Only publish a milestone once its earliest timestamp is final.
const record = `
WITH input AS (
    SELECT ($1::timestamptz AT TIME ZONE 'UTC')::date AS day
), milestone AS (
    INSERT INTO ohs_core.hosted_read_events AS e (tenant_id,day,occurred_at)
    SELECT $4,day,$1 FROM input WHERE $3::text <> ''
    ON CONFLICT (tenant_id,day) DO UPDATE SET occurred_at=excluded.occurred_at
    WHERE excluded.occurred_at < e.occurred_at
)
INSERT INTO ohs_core.hosted_counters AS c (day,metric,dimension,value)
SELECT day,'api_requests',$2::text,1 FROM input
UNION ALL
SELECT day,'api_sample_results',$3,1 FROM input WHERE $3 <> ''
ON CONFLICT (day,metric,dimension) DO UPDATE SET value=c.value+1`
