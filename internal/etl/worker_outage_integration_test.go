// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// flakyStore refuses every read while down, and every Get while broken: a
// broken store still answers a listing, so its objects are what is wrong.
type flakyStore struct {
	rawstore.Store
	down, broken atomic.Bool
}

func (s *flakyStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if s.down.Load() || s.broken.Load() {
		return nil, errors.New("dial tcp: connection refused")
	}
	return s.Store.Get(ctx, key)
}

func (s *flakyStore) List(ctx context.Context, prefix string) ([]string, error) {
	if s.down.Load() {
		return nil, errors.New("dial tcp: connection refused")
	}
	return s.Store.List(ctx, prefix)
}

// flakyKeys is a key provider that cannot be reached while down.
type flakyKeys struct {
	vault.KeyProvider
	down atomic.Bool
}

func (p *flakyKeys) Unwrap(ctx context.Context, wrapped, aad []byte, version string) ([]byte, error) {
	if p.down.Load() {
		return nil, fmt.Errorf("unwrap: %w", vault.ErrProviderUnavailable)
	}
	return p.KeyProvider.Unwrap(ctx, wrapped, aad, version)
}

// startWorker runs w until the test ends.
func startWorker(t *testing.T, w *Worker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("worker: %v", err)
		}
	})
}

// settles counts the outcomes of a queue's jobs.
func settles(q *queue.ETL) func(outcome string) int64 {
	counts := map[string]*atomic.Int64{}
	for _, o := range []string{"completed", "failed", "deferred", "claim_lost", "settle_error"} {
		counts[o] = &atomic.Int64{}
	}
	q.Hooks.Settled = func(_ queue.ETLJob, outcome string) { counts[outcome].Add(1) }
	return func(outcome string) int64 { return counts[outcome].Load() }
}

// While the raw store does not answer, a job is put off as often as it takes
// and never parked: an outage longer than the retry schedule used to park
// every job due meanwhile, until an operator retried them. Once the store is
// back the job runs.
func TestWorker_StoreOutageParksNothing(t *testing.T) {
	e := newEnv(t)
	e.register("apple_health", quantityMap)
	e.enqueue(e.upload(e.tenant, e.user, "apple_health", "heart_rate", q("heart_rate", 60, "bpm", recent())))
	rs := &flakyStore{Store: e.rs}
	rs.down.Store(true)
	jobs := queue.NewETL(e.pool)
	settled := settles(jobs)
	startWorker(t, NewWorkerWith(e.pool, rs, jobs, queue.TierStandard, 1,
		WithLookup(e.reg.Get), WithVault(e.v), WithOutageDelay(10*time.Millisecond)))

	require.Eventually(t, func() bool { return settled("deferred") > queue.MaxAttempts }, 60*time.Second, 20*time.Millisecond)
	require.Zero(t, settled("failed"))
	require.Zero(t, e.jobStates()["attempted"])

	rs.down.Store(false)
	require.Eventually(t, func() bool { return e.jobStates()["done"] == 1 }, 30*time.Second, 50*time.Millisecond)
	require.Equal(t, 1, e.count("quantity_samples"))
}

// An object that cannot be read from a store that answers is that object's
// trouble: it burns attempts, so it ends parked and seen.
func TestWorker_UnreadableObjectBurnsAttempts(t *testing.T) {
	e := newEnv(t)
	e.register("apple_health", quantityMap)
	e.enqueue(e.upload(e.tenant, e.user, "apple_health", "heart_rate", q("heart_rate", 60, "bpm", recent())))
	rs := &flakyStore{Store: e.rs}
	rs.broken.Store(true)
	jobs := queue.NewETL(e.pool)
	settled := settles(jobs)
	startWorker(t, NewWorkerWith(e.pool, rs, jobs, queue.TierStandard, 1,
		WithLookup(e.reg.Get), WithVault(e.v), WithOutageDelay(10*time.Millisecond)))

	require.Eventually(t, func() bool { return settled("failed") == 1 }, 30*time.Second, 20*time.Millisecond)
	require.Zero(t, settled("deferred"))
	require.Equal(t, 1, e.jobStates()["attempted"])
}

// A key provider that cannot be reached fails every job alike, so it puts
// them off too.
func TestWorker_KeyProviderOutageParksNothing(t *testing.T) {
	e := newEnv(t)
	e.register("apple_health", quantityMap)
	e.enqueue(e.upload(e.tenant, e.user, "apple_health", "heart_rate", q("heart_rate", 60, "bpm", recent())))
	p, err := vault.OpenProvider(context.Background(), config.Vault{Provider: "local", RootKey: bytes.Repeat([]byte{7}, 32)})
	require.NoError(t, err)
	kp := &flakyKeys{KeyProvider: p}
	kp.down.Store(true)
	jobs := queue.NewETL(e.pool)
	settled := settles(jobs)
	startWorker(t, NewWorkerWith(e.pool, e.rs, jobs, queue.TierStandard, 1, WithLookup(e.reg.Get),
		WithVault(vault.New(e.pool, kp, vault.Options{CanOpen: true})), WithOutageDelay(10*time.Millisecond)))

	require.Eventually(t, func() bool { return settled("deferred") > queue.MaxAttempts }, 60*time.Second, 20*time.Millisecond)
	require.Zero(t, settled("failed"))
	kp.down.Store(false)
	require.Eventually(t, func() bool { return e.jobStates()["done"] == 1 }, 30*time.Second, 50*time.Millisecond)
}
