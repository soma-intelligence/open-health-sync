// SPDX-License-Identifier: AGPL-3.0-only

//go:build live

package smartfhir

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
)

// TestLive_SMARTLauncher runs a whole standalone patient launch against the
// public SMART Health IT sandbox (synthetic Synthea patients, no account):
// discovery, authorize (the launcher skips login and consent), PKCE
// exchange, a pull of the whole record and its mapping.
//
//	go test -tags live -run TestLive_SMARTLauncher -v ./connectors/smartfhir/
//
// OHS_LIVE_PATIENT picks the sandbox patient (default a Synthea one with lab reports).
func TestLive_SMARTLauncher(t *testing.T) {
	patient := os.Getenv("OHS_LIVE_PATIENT")
	if patient == "" {
		patient = "fa064acf-b7f1-4279-83d3-7a94686da7ba"
	}
	// The launcher's encoded launch parameters (smart-launcher-v2,
	// src/isomorphic/codec.ts): patient-standalone, the patient, skip login
	// and consent, a public client, PKCE always.
	sim, _ := json.Marshal([]any{3, patient, "", "AUTO", 1, 1, 0, "", "", "", "", "", "", "", 0, 2, ""})
	base := "https://launch.smarthealthit.org/v/r4/sim/" + base64.RawURLEncoding.EncodeToString(sim) + "/fhir"

	ctx := context.Background()
	c := New(Options{})
	require.NoError(t, c.Configure(connector.Config{KeyClientID: "live-test", KeyFHIRBase: base}))

	redirect := "http://localhost:8080/oauth/smart_fhir/callback"
	auth, err := c.AuthorizeURL("live-state", redirect)
	require.NoError(t, err)

	// Follow the launcher's redirects until it sends the browser back to
	// the redirect URI with the code.
	noFollow := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	next, code := auth, ""
	for i := 0; i < 5 && code == ""; i++ {
		resp, err := noFollow.Get(next)
		require.NoError(t, err)
		resp.Body.Close()
		loc, err := resp.Location()
		require.NoError(t, err, "authorize answered %d without a redirect", resp.StatusCode)
		if loc.Host == "localhost:8080" {
			require.Equal(t, "live-state", loc.Query().Get("state"))
			code = loc.Query().Get("code")
			require.NotEmpty(t, code, "redirect without a code: %s", loc.Query().Get("error"))
		}
		next = loc.String()
	}
	require.NotEmpty(t, code)

	tok, err := c.ExchangeState(ctx, code, "live-state", redirect)
	require.NoError(t, err)
	t.Logf("connected: patient %s, %d scopes granted, refresh token: %t, expires %s",
		tok.ProviderUserID, len(tok.Scopes), tok.Refresh != "", tok.Expiry.Format(time.RFC3339))

	var s sink
	now := time.Now().UTC()
	require.NoError(t, c.Fetch(ctx, connector.Connection{Provider: Slug, Tokens: tok}, now.AddDate(-20, 0, 0), now, &s))

	lines, chart := map[string]int{}, map[string]int{}
	samples, observations := map[string]int{}, map[string]int{}
	reported := 0
	for _, o := range s.objects {
		lines[o.dataType] += len(o.lines)
		for _, l := range o.lines {
			var fields map[string]any
			require.NoError(t, json.Unmarshal(l, &fields))
			r, err := c.Map(connector.RawRecord{UserID: "live", Provider: Slug, DataType: o.dataType, Fields: fields})
			require.NoError(t, err)
			for _, q := range r.QuantitySamples {
				samples[q.QuantityType+" ("+q.Unit+")"]++
			}
			for _, ob := range r.Observations {
				kind, _, _ := strings.Cut(ob.CanonicalCode, ":")
				observations[kind]++
				if ob.ReportID != "" {
					reported++
				}
			}
			for _, cr := range r.ClinicalRecords {
				chart[cr.ResourceType+" ("+cr.Category+")"]++
			}
		}
	}
	t.Logf("raw lines by resource: %v", lines)
	t.Logf("quantity samples: %v", samples)
	t.Logf("lab results and other observations: %v, %d named by a report", observations, reported)
	t.Logf("chart: %v", chart)
	require.NotZero(t, lines[DataTypePatient])
	require.NotEmpty(t, samples)
	require.NotZero(t, observations["lab"])
	require.NotZero(t, reported, "a lab report comes with its results")
	require.NotZero(t, chart["DiagnosticReport (labs)"])
	require.NotZero(t, chart["Condition (clinical)"])
}
