// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package collect_test

import (
	"context"
	"errors"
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
