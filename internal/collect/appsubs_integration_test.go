// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package collect_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/collect"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
)

// appFake is the fake provider with application subscriptions, kept in memory.
type appFake struct {
	fakeConnector
	mu    sync.Mutex
	subs  []connector.AppSubscription
	calls []string
	fail  error
	clock func() time.Time
}

func (a *appFake) AppTopics() []string { return []string{"steps.create", "steps.delete"} }

func (a *appFake) ListAppSubscriptions(context.Context) ([]connector.AppSubscription, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, "list")
	return slices.Clone(a.subs), a.fail
}

func (a *appFake) CreateAppSubscription(_ context.Context, topic, callback string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, "create "+topic)
	a.subs = append(a.subs, connector.AppSubscription{ID: "new-" + topic, Topic: topic, CallbackURL: callback,
		ExpiresAt: a.clock().Add(60 * 24 * time.Hour)})
	return nil
}

func (a *appFake) RenewAppSubscription(_ context.Context, id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, "renew "+id)
	for i := range a.subs {
		if a.subs[i].ID == id {
			a.subs[i].ExpiresAt = a.clock().Add(60 * 24 * time.Hour)
		}
	}
	return nil
}

func (a *appFake) take() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.calls
	a.calls = nil
	return out
}

func newAppEnv(t *testing.T, tweak func(*collect.Deps)) (*connEnv, *appFake) {
	t.Helper()
	a := &appFake{}
	e := newConnEnvTweaked(t, collect.SchedulerConfig{Concurrency: 2}, func(c fakeConnector) connector.Connector {
		a.fakeConnector = c
		return a
	}, tweak)
	a.clock = e.deps.Now
	return e, a
}

func TestAppSubscriptionsAreCreatedThenRenewed(t *testing.T) {
	e, a := newAppEnv(t, nil)
	ctx := context.Background()
	t0 := time.Now()
	maintain := func(after time.Duration, want int, calls ...string) {
		t.Helper()
		e.setNow(t0.Add(after))
		n, err := e.sched.MaintainAppSubscriptions(ctx)
		require.NoError(t, err)
		assert.Equal(t, want, n)
		assert.Equal(t, calls, a.take())
	}
	maintain(0, 0) // nobody connected this provider: no call at all

	e.connect(t, e.keyA, e.userA, "pu-1")
	maintain(time.Minute, 2, "list", "create steps.create", "create steps.delete")
	maintain(2*time.Minute, 0) // not due
	maintain(13*time.Hour, 0, "list")
	maintain(47*24*time.Hour, 2, "list", "renew new-steps.create", "renew new-steps.delete")
}

func TestAppSubscriptionsAdoptAndLeaveAlone(t *testing.T) {
	e, a := newAppEnv(t, nil)
	now := time.Now()
	e.setNow(now)
	a.subs = []connector.AppSubscription{
		{ID: "by-hand", Topic: "steps.create", CallbackURL: fakeInboundURL, ExpiresAt: now.Add(24 * time.Hour)},
		{ID: "staging", Topic: "steps.delete", CallbackURL: "https://staging.example.test/inbound/" + fakeSlug,
			ExpiresAt: now.Add(time.Hour)},
		{ID: "lapsed", Topic: "steps.delete", CallbackURL: fakeInboundURL, ExpiresAt: now.Add(-time.Hour)},
	}
	e.connect(t, e.keyA, e.userA, "pu-1")
	n, err := e.sched.MaintainAppSubscriptions(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, []string{"list", "renew by-hand", "create steps.delete"}, a.take())
}

func TestAppSubscriptionsBackOff(t *testing.T) {
	e, a := newAppEnv(t, nil)
	ctx := context.Background()
	t0 := time.Now()
	e.setNow(t0)
	e.connect(t, e.keyA, e.userA, "pu-1")
	a.fail = errors.New("fakefit: HTTP 500")
	_, err := e.sched.MaintainAppSubscriptions(ctx)
	require.Error(t, err)
	assert.Equal(t, []string{"list"}, a.take())
	e.setNow(t0.Add(30 * time.Second))
	_, err = e.sched.MaintainAppSubscriptions(ctx)
	require.NoError(t, err)
	assert.Empty(t, a.take(), "waits a minute after the first failure")
	a.fail = nil
	e.setNow(t0.Add(2 * time.Minute))
	n, err := e.sched.MaintainAppSubscriptions(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}

func TestAppSubscriptionsNeedAPublicAddress(t *testing.T) {
	e, a := newAppEnv(t, nil)
	e.connect(t, e.keyA, e.userA, "pu-1") // the connect flow wants the test address
	d := e.deps
	d.PublicURL = "http://localhost:8080"
	n, err := collect.NewScheduler(d, collect.SchedulerConfig{Concurrency: 2}).MaintainAppSubscriptions(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, a.take())
}

// appServer is a provider with application subscriptions that several OAuth
// applications use, one per set of keys. Its calls are "<client id> <call>".
type appServer struct {
	mu     sync.Mutex
	calls  []string
	hang   map[string]bool // the application's calls answer only once the caller gives up
	limit  error           // what the next create answers, once
	onHang func()
}

func (a *appServer) call(ctx context.Context, app, what string) error {
	a.mu.Lock()
	a.calls = append(a.calls, app+" "+what)
	hang, hook := a.hang[app], a.onHang
	var err error
	if what != "list" {
		err, a.limit = a.limit, nil
	}
	a.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if hang {
		if hook != nil {
			hook()
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return err
}

func (a *appServer) take() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.calls
	a.calls = nil
	return out
}

// keyedApp is keyedFake with application subscriptions.
type keyedApp struct {
	*keyedFake
	srv *appServer
}

func (k *keyedApp) NewInstance() connector.Connector {
	return &keyedApp{keyedFake: k.keyedFake.NewInstance().(*keyedFake), srv: k.srv}
}

func (k *keyedApp) AppTopics() []string { return []string{"steps.create", "steps.delete"} }

func (k *keyedApp) ListAppSubscriptions(ctx context.Context) ([]connector.AppSubscription, error) {
	id, _ := k.creds()
	return nil, k.srv.call(ctx, id, "list")
}

func (k *keyedApp) CreateAppSubscription(ctx context.Context, topic, _ string) error {
	id, _ := k.creds()
	return k.srv.call(ctx, id, "create "+topic)
}

func (k *keyedApp) RenewAppSubscription(context.Context, string) error {
	return errors.New("fakefit: nothing to renew")
}

// newKeyedAppEnv has two sets of keys to keep, the instance's then tenant A's,
// and one connection.
func newKeyedAppEnv(t *testing.T) (*connEnv, *appServer) {
	t.Helper()
	srv := &appServer{hang: map[string]bool{}}
	e := newConnEnvTweaked(t, collect.SchedulerConfig{Concurrency: 2}, func(c fakeConnector) connector.Connector {
		k := &keyedApp{keyedFake: &keyedFake{fakeConnector: c, log: &appLog{}}, srv: srv}
		require.NoError(t, k.Configure(instanceKeys))
		return k
	}, nil)
	e.setTenantKeys(t, e.tenantA, "tenant-app", "tenant-secret")
	e.connect(t, e.keyA, e.userA, "pu-1")
	return e, srv
}

var (
	instanceCalls = []string{"instance-app list", "instance-app create steps.create", "instance-app create steps.delete"}
	tenantCalls   = []string{"tenant-app list", "tenant-app create steps.create", "tenant-app create steps.delete"}
)

// captureLog keeps what is logged at level and above until the test ends.
func captureLog(t *testing.T, level slog.Level) *logBuffer {
	t.Helper()
	b := &logBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return b
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Another instance holds the lock: no call. The pass after its release creates.
func TestAppSubscriptionsWaitForTheLock(t *testing.T) {
	e, a := newAppEnv(t, nil)
	ctx := context.Background()
	e.connect(t, e.keyA, e.userA, "pu-1")
	tx, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ohs_sync.app_subscriptions', 0))`)
	require.NoError(t, err)

	n, err := e.sched.MaintainAppSubscriptions(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, a.take())

	require.NoError(t, tx.Rollback(ctx))
	n, err = e.sched.MaintainAppSubscriptions(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, []string{"list", "create steps.create", "create steps.delete"}, a.take())
}

// A rate limit stops its set of keys for as long as the provider asks, and
// no other.
func TestAppSubscriptionsRateLimit(t *testing.T) {
	e, srv := newKeyedAppEnv(t)
	ctx := context.Background()
	t0 := time.Now()
	e.setNow(t0)
	srv.limit = &connector.RateLimitError{RetryAfter: 2 * time.Hour}
	n, err := e.sched.MaintainAppSubscriptions(ctx)
	require.Error(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, append(slices.Clone(instanceCalls[:2]), tenantCalls...), srv.take(), "no second create after the limit")

	e.setNow(t0.Add(time.Hour))
	n, err = e.sched.MaintainAppSubscriptions(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, srv.take())

	e.setNow(t0.Add(2 * time.Hour))
	n, err = e.sched.MaintainAppSubscriptions(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, instanceCalls, srv.take())
}

// A set of keys whose calls hang uses up its own time, not that of the next.
func TestAppSubscriptionsHangingTarget(t *testing.T) {
	e, srv := newKeyedAppEnv(t)
	e.sched.SetAppSubsLimits(200*time.Millisecond, 3*time.Second)
	srv.hang["instance-app"] = true
	n, err := e.sched.MaintainAppSubscriptions(context.Background())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, 2, n)
	assert.Equal(t, append([]string{"instance-app list"}, tenantCalls...), srv.take())
}

// A pass out of time leaves the sets of keys it did not try due, with no
// backoff, and the next pass takes them first even when the one that hangs is
// due again.
func TestAppSubscriptionsOutOfTime(t *testing.T) {
	e, srv := newKeyedAppEnv(t)
	ctx := context.Background()
	t0 := time.Now()
	e.setNow(t0)
	e.sched.SetAppSubsLimits(time.Minute, 300*time.Millisecond)
	srv.hang["instance-app"] = true
	n, err := e.sched.MaintainAppSubscriptions(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Zero(t, n)
	assert.Equal(t, []string{"instance-app list"}, srv.take())

	e.setNow(t0.Add(2 * time.Minute))
	e.sched.SetAppSubsLimits(time.Minute, 5*time.Second)
	n, err = e.sched.MaintainAppSubscriptions(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, 2, n)
	assert.Equal(t, append(slices.Clone(tenantCalls), "instance-app list"), srv.take())
}

// A stop in the middle of a call is no failure: nothing is logged, and the
// set of keys is still due.
func TestAppSubscriptionsShutdown(t *testing.T) {
	e, srv := newKeyedAppEnv(t)
	log := captureLog(t, slog.LevelWarn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.hang["instance-app"], srv.onHang = true, cancel
	_, err := e.sched.MaintainAppSubscriptions(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{"instance-app list"}, srv.take())
	assert.Empty(t, log.String())

	srv.hang["instance-app"] = false
	n, err := e.sched.MaintainAppSubscriptions(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 4, n)
}

// The loop says when a pass could not start, once per pass.
func TestAppSubscriptionsLoopLogsADatabaseError(t *testing.T) {
	e, _ := newAppEnv(t, nil)
	log := captureLog(t, slog.LevelError)
	e.pool.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.sched.AppSubsLoop(ctx) }()
	assert.Eventually(t, func() bool { return log.String() != "" }, 10*time.Second, 10*time.Millisecond)
	cancel()
	<-done
	assert.Equal(t, 1, bytes.Count([]byte(log.String()), []byte("\n")), log.String())
	assert.Contains(t, log.String(), "collect: maintain application subscriptions")
	assert.Contains(t, log.String(), "closed pool")
}
