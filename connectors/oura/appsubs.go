// SPDX-License-Identifier: AGPL-3.0-only

package oura

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
)

// Application subscriptions. Oura's webhook subscriptions belong to the
// application and expire; the collect role lists, creates and renews them
// through connector.AppSubscriber. The calls carry the client id and secret
// as headers and no bearer token.

const subscriptionPath = "/v2/webhook/subscription"

// maxSubscriptionBytes caps the answer of a subscription call.
const maxSubscriptionBytes = 1 << 20

// subscribedTypes are the data types the application subscribes to, in a
// fixed order, for create and update. Delete is added for deletableTypes.
var subscribedTypes = []string{
	DataTypeSleep, DataTypeDailySleep, DataTypeDailyActivity, DataTypeDailyReadiness,
	DataTypeDailySpO2, DataTypeDailyStress, DataTypeWorkout, DataTypeSession, DataTypeVO2Max,
}

// topics are "<data_type>.<event_type>" of every subscription the connector
// would keep.
var topics = func() []string {
	var out []string
	for _, ev := range []string{EventCreate, EventUpdate} {
		for _, dt := range subscribedTypes {
			out = append(out, dt+"."+ev)
		}
	}
	for _, dt := range subscribedTypes {
		if deletableTypes[dt] {
			out = append(out, dt+"."+EventDelete)
		}
	}
	return out
}()

// AppTopics lists what the application subscribes to: none when
// OHS_OURA_SUBSCRIPTIONS is off or the client keys are not set.
func (c *Connector) AppTopics() []string {
	c.mu.RLock()
	off := c.keys[KeySubscriptions] == "off" || c.keys[KeyClientID] == "" || c.keys[KeyClientSecret] == ""
	c.mu.RUnlock()
	if off {
		return nil
	}
	return append([]string(nil), topics...)
}

// appSubscription is one entry of Oura's list.
type appSubscription struct {
	ID             string `json:"id"`
	CallbackURL    string `json:"callback_url"`
	EventType      string `json:"event_type"`
	DataType       string `json:"data_type"`
	ExpirationTime string `json:"expiration_time"`
}

// ListAppSubscriptions lists the subscriptions of the application.
func (c *Connector) ListAppSubscriptions(ctx context.Context) ([]connector.AppSubscription, error) {
	var list []appSubscription
	if err := c.appCall(ctx, http.MethodGet, subscriptionPath, nil, &list); err != nil {
		return nil, err
	}
	out := make([]connector.AppSubscription, 0, len(list))
	for _, s := range list {
		out = append(out, connector.AppSubscription{
			ID: s.ID, Topic: strings.ToLower(s.DataType) + "." + strings.ToLower(s.EventType),
			CallbackURL: s.CallbackURL, ExpiresAt: parseExpiration(s.ExpirationTime),
		})
	}
	return out, nil
}

// CreateAppSubscription creates the subscription of one topic. The
// verification token sent is the one AnswerChallenge checks.
func (c *Connector) CreateAppSubscription(ctx context.Context, topic, callbackURL string) error {
	dataType, event, ok := strings.Cut(topic, ".")
	if !ok || dataType == "" || event == "" || !isTopic(topic) {
		return fmt.Errorf("oura: %q is not a subscription topic", clip(topic, 64))
	}
	token, _ := c.webhookKeys()
	if token == "" {
		return ErrWebhooksOff
	}
	body := map[string]string{
		"callback_url": callbackURL, "verification_token": token,
		"event_type": event, "data_type": dataType,
	}
	return c.appCall(ctx, http.MethodPost, subscriptionPath, body, nil)
}

// RenewAppSubscription asks Oura to extend a subscription.
func (c *Connector) RenewAppSubscription(ctx context.Context, id string) error {
	return c.appCall(ctx, http.MethodPut, subscriptionPath+"/renew/"+url.PathEscape(id), nil, nil)
}

func isTopic(topic string) bool {
	for _, t := range topics {
		if t == topic {
			return true
		}
	}
	return false
}

// parseExpiration reads Oura's expiration_time: RFC 3339, else the same
// without a zone, read as UTC, else the zero time.
func parseExpiration(v string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t
	}
	if t, err := time.Parse("2006-01-02T15:04:05", v); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

// appCall makes one call with the client keys. A 429 is a connector.RateLimitError,
// any other status outside 2xx an error naming the status only: never the body
// or a header. There is no retry; the loop that keeps the subscriptions comes
// back. out may be nil when the answer is not needed.
func (c *Connector) appCall(ctx context.Context, method, path string, in, out any) error {
	id, secret := c.credentials()
	if id == "" || secret == "" {
		return errNotConfigured
	}
	var body *bytes.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	} else {
		body = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase+path, body)
	if err != nil {
		return fmt.Errorf("oura: %s webhook subscription: bad request", method)
	}
	req.Header.Set("x-client-id", id)
	req.Header.Set("x-client-secret", secret)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Go sends the headers of a request on to the host a redirect names, and
	// the client secret is one of them: a redirect is an answer like any
	// other status outside 2xx.
	hc := *c.httpc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("oura: %s webhook subscription: transport error", method)
	}
	defer resp.Body.Close()
	data, err := readBody(resp.Body, maxSubscriptionBytes)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return connector.RateLimited(resp.Header, c.now())
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return fmt.Errorf("oura: %s webhook subscription: HTTP %d", method, resp.StatusCode)
	case err != nil:
		return fmt.Errorf("oura: %s webhook subscription: read answer: %w", method, err)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("oura: %s webhook subscription: decode answer", method)
	}
	return nil
}
