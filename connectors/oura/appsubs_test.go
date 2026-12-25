// SPDX-License-Identifier: AGPL-3.0-only

package oura

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/oura/ourafake"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
)

var _ connector.AppSubscriber = (*Connector)(nil)

const testCallback = "https://ohs.example.test/inbound/oura"

func TestAppTopics(t *testing.T) {
	topics := inboundConnector("").AppTopics()
	assert.Len(t, topics, 21, "create and update of nine types, delete of three")
	assert.Contains(t, topics, "vo2_max.create")
	assert.Contains(t, topics, "sleep.delete")
	assert.NotContains(t, topics, "daily_sleep.delete", "that delete is not applied")
	assert.NotContains(t, topics, "heartrate.update", "Oura has no webhook for it")

	off := New(Options{ClientID: "test-client-id", ClientSecret: testSecret, Subscriptions: "off"})
	assert.Empty(t, off.AppTopics())
	assert.Empty(t, New(Options{}).AppTopics(), "no keys, nothing to subscribe")
	offWithToken := New(Options{ClientID: "test-client-id", ClientSecret: testSecret, Subscriptions: "off", VerificationToken: testVerify})
	assert.Empty(t, offWithToken.AppTopics(), "off wins over a token")
}

func TestListAppSubscriptions(t *testing.T) {
	f := newFakeOura(t)
	f.Intercept = func(r *http.Request) *ourafake.Fault {
		assert.Equal(t, "/v2/webhook/subscription", r.URL.Path)
		assert.Equal(t, "test-client-id", r.Header.Get("x-client-id"))
		assert.Equal(t, "test-client-secret", r.Header.Get("x-client-secret"))
		assert.Empty(t, r.Header.Get("Authorization"))
		return &ourafake.Fault{Status: 200, Body: `[
			{"id":"s-1","callback_url":"` + testCallback + `","event_type":"create","data_type":"sleep","expiration_time":"2026-05-01T10:00:00Z"},
			{"id":"s-2","callback_url":"https://other.example.test/x","event_type":"delete","data_type":"workout","expiration_time":"2026-05-01T10:00:00.250000"},
			{"id":"s-3","callback_url":"` + testCallback + `","event_type":"update","data_type":"sleep","expiration_time":"soon"}]`}
	}
	subs, err := f.connector().ListAppSubscriptions(context.Background())
	require.NoError(t, err)
	at := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, []connector.AppSubscription{
		{ID: "s-1", Topic: "sleep.create", CallbackURL: testCallback, ExpiresAt: at},
		{ID: "s-2", Topic: "workout.delete", CallbackURL: "https://other.example.test/x", ExpiresAt: at.Add(250 * time.Millisecond)},
		{ID: "s-3", Topic: "sleep.update", CallbackURL: testCallback},
	}, subs)
}

// The token sent at creation is the one the challenge is checked with, although
// the operator set none.
func TestCreateAppSubscriptionAnswersItsOwnChallenge(t *testing.T) {
	f := newFakeOura(t)
	c := f.connector()
	var sent map[string]string
	f.Intercept = func(r *http.Request) *ourafake.Fault {
		b, _ := io.ReadAll(r.Body)
		assert.NoError(t, json.Unmarshal(b, &sent))
		return &ourafake.Fault{Status: 201, Body: `{"id":"s-9"}`}
	}
	require.NoError(t, c.CreateAppSubscription(context.Background(), "sleep.delete", testCallback))
	assert.Equal(t, testCallback, sent["callback_url"])
	assert.Equal(t, "delete", sent["event_type"])
	assert.Equal(t, "sleep", sent["data_type"])
	require.NotEmpty(t, sent["verification_token"])
	assert.NotContains(t, sent["verification_token"], "test-client-secret")
	_, body, err := c.AnswerChallenge(challengeRequest(sent["verification_token"], "chal-1"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"challenge":"chal-1"}`, string(body))

	assert.Error(t, c.CreateAppSubscription(context.Background(), "sleep", testCallback), "not a topic")
}

func TestRenewAppSubscription(t *testing.T) {
	f := newFakeOura(t)
	f.Intercept = func(r *http.Request) *ourafake.Fault {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/v2/webhook/subscription/renew/s%2F1", r.URL.EscapedPath())
		return &ourafake.Fault{Status: 200, Body: `{}`}
	}
	require.NoError(t, f.connector().RenewAppSubscription(context.Background(), "s/1"))
}

func TestAppSubscriptionErrors(t *testing.T) {
	f := newFakeOura(t)
	f.Intercept = func(*http.Request) *ourafake.Fault {
		return &ourafake.Fault{Status: 429, Header: http.Header{"Retry-After": {"60"}}}
	}
	_, err := f.connector().ListAppSubscriptions(context.Background())
	var limited *connector.RateLimitError
	require.ErrorAs(t, err, &limited)
	assert.Equal(t, time.Minute, limited.RetryAfter)

	f.Intercept = func(*http.Request) *ourafake.Fault {
		return &ourafake.Fault{Status: 403, Body: `{"detail":"bad client test-client-secret"}`}
	}
	_, err = f.connector().ListAppSubscriptions(context.Background())
	require.ErrorContains(t, err, "403")
	assert.NotContains(t, err.Error(), "test-client-secret")
}

// The client secret is a header of these calls, and Go sends such a header on
// to the host a redirect names: a redirect is an error, never followed.
func TestAppSubscriptionsRefuseRedirects(t *testing.T) {
	var reached atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer other.Close()
	f := newFakeOura(t)
	f.Intercept = func(*http.Request) *ourafake.Fault {
		return &ourafake.Fault{Status: http.StatusTemporaryRedirect, Header: http.Header{"Location": {other.URL}}}
	}
	c := f.connector()
	_, err := c.ListAppSubscriptions(context.Background())
	require.ErrorContains(t, err, "HTTP 307")
	require.ErrorContains(t, c.CreateAppSubscription(context.Background(), "sleep.delete", testCallback), "HTTP 307")
	require.ErrorContains(t, c.RenewAppSubscription(context.Background(), "s-1"), "HTTP 307")
	assert.Zero(t, reached.Load(), "the other host saw no call")
}
