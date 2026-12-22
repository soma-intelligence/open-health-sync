// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api"
	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/collect"
	"github.com/soma-intelligence/open-health-sync/internal/consent"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/fhir"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
)

// biomarkerServer serves the API of one new tenant over HTTP, with one user,
// and returns the server's URL, the tenant's API key, the user and drain: a
// function that runs the ETL over every queued job until none is left. The
// tests of the biomarker work packages share it, whatever the connector.
func biomarkerServer(t *testing.T) (url, key string, user uuid.UUID, drain func()) {
	t.Helper()
	var raw rawstore.Store
	e := newEnv(t, func(d *api.Deps) {
		d.PublicURL = publicURL + "/"
		raw = d.Raw
	})
	srv := httptest.NewServer(e.handler)
	t.Cleanup(srv.Close)
	user = e.user(e.tenantA, "biomarkers")
	drain = func() {
		t.Helper()
		ctx := context.Background()
		q := queue.NewETL(e.pool)
		for {
			var jobs []queue.ETLJob
			for _, tier := range []string{queue.TierHighFreq, queue.TierStandard} {
				js, err := q.Claim(ctx, tier, 50)
				require.NoError(t, err)
				jobs = append(jobs, js...)
			}
			if len(jobs) == 0 {
				return
			}
			for _, j := range jobs {
				_, err := etl.ProcessWith(ctx, e.pool, raw, j, etl.Options{})
				require.NoError(t, err)
				require.NoError(t, q.Complete(ctx, j))
			}
		}
	}
	return srv.URL, e.keyA, user, drain
}

// biomarkerCall sends one request to the server and returns the status and body.
func biomarkerCall(t *testing.T, method, url, key string, body []byte, hdr ...string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+key)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, b
}

// appleLine is one line of an Apple Health upload, with what the pipeline
// must store for it.
type appleLine struct {
	hkType string
	unit   string // the unit HealthKit sends, empty for a category
	value  float64
	name   string  // the canonical name
	stored float64 // the value in the storage unit
	label  string  // the label of a category value
}

const appleQ = "HKQuantityTypeIdentifier"
const appleC = "HKCategoryTypeIdentifier"

// appleBiomarkerLines is one line of each of the 26 quantity and 11 category
// types of the iOS 27 SDK that Open Health Sync maps. The percent types are
// sent as the 0 to 1 fraction HealthKit uses.
func appleBiomarkerLines() []appleLine {
	return []appleLine{
		{appleQ + "AtrialFibrillationBurden", "%", 0.05, "atrial_fibrillation_burden", 5, ""},
		{appleQ + "HeartRateRecoveryOneMinute", "count/min", 28, "heart_rate_recovery_one_minute", 28, ""},
		{appleQ + "PeripheralPerfusionIndex", "%", 0.035, "peripheral_perfusion_index", 3.5, ""},
		{appleQ + "AppleSleepingBreathingDisturbances", "count", 12, "apple_sleeping_breathing_disturbances", 12, ""},
		{appleQ + "AppleWalkingSteadiness", "%", 0.9, "apple_walking_steadiness", 90, ""},
		{appleQ + "WalkingAsymmetryPercentage", "%", 0.04, "walking_asymmetry_percentage", 4, ""},
		{appleQ + "WalkingDoubleSupportPercentage", "%", 0.28, "walking_double_support_percentage", 28, ""},
		{appleQ + "WalkingStepLength", "m", 0.7, "walking_step_length", 0.7, ""},
		{appleQ + "SixMinuteWalkTestDistance", "m", 480, "six_minute_walk_test_distance", 480, ""},
		{appleQ + "StairAscentSpeed", "m/s", 0.5, "stair_ascent_speed", 0.5, ""},
		{appleQ + "StairDescentSpeed", "m/s", 0.6, "stair_descent_speed", 0.6, ""},
		{appleQ + "TimeInDaylight", "min", 35, "time_in_daylight", 35, ""},
		{appleQ + "CyclingCadence", "count/min", 85, "cycling_cadence", 85, ""},
		{appleQ + "CyclingSpeed", "m/s", 7.5, "cycling_speed", 7.5, ""},
		{appleQ + "CyclingFunctionalThresholdPower", "W", 210, "cycling_functional_threshold_power", 210, ""},
		{appleQ + "CrossCountrySkiingSpeed", "m/s", 4.2, "cross_country_skiing_speed", 4.2, ""},
		{appleQ + "PaddleSportsSpeed", "m/s", 2.1, "paddle_sports_speed", 2.1, ""},
		{appleQ + "RowingSpeed", "m/s", 3.4, "rowing_speed", 3.4, ""},
		{appleQ + "DistanceCrossCountrySkiing", "m", 5200, "distance_cross_country_skiing", 5200, ""},
		{appleQ + "DistancePaddleSports", "m", 3100, "distance_paddle_sports", 3100, ""},
		{appleQ + "DistanceRowing", "m", 2000, "distance_rowing", 2000, ""},
		{appleQ + "DistanceSkatingSports", "m", 4400, "distance_skating_sports", 4400, ""},
		{appleQ + "SwimmingStrokeCount", "count", 120, "swimming_stroke_count", 120, ""},
		{appleQ + "WorkoutEffortScore", "appleEffortScore", 6.5, "workout_effort_score", 6.5, ""},
		{appleQ + "EstimatedWorkoutEffortScore", "appleEffortScore", 5.5, "estimated_workout_effort_score", 5.5, ""},
		{appleQ + "HeartRateVariabilityRMSSD", "ms", 42, "hrv_rmssd", 42, ""},

		{appleC + "AppleWalkingSteadinessEvent", "", 1, "apple_walking_steadiness_event", 1, "initial_low"},
		{appleC + "SleepApneaEvent", "", 0, "sleep_apnea_event", 0, ""},
		{appleC + "HypertensionEvent", "", 0, "hypertension_event", 0, ""},
		{appleC + "HeadphoneAudioExposureEvent", "", 1, "headphone_audio_exposure_event", 1, "seven_day_limit"},
		{appleC + "Pregnancy", "", 0, "pregnancy", 0, ""},
		{appleC + "Lactation", "", 0, "lactation", 0, ""},
		{appleC + "Contraceptive", "", 6, "contraceptive", 6, "oral"},
		{appleC + "BleedingDuringPregnancy", "", 2, "bleeding_during_pregnancy", 2, "light"},
		{appleC + "BleedingAfterPregnancy", "", 2, "bleeding_after_pregnancy", 2, "light"},
		{appleC + "BleedingAfterMenopause", "", 2, "bleeding_after_menopause", 2, "light"},
		{appleC + "MenopausalState", "", 3, "menopausal_state", 3, "none"},
	}
}

func (l appleLine) isCategory() bool { return strings.HasPrefix(l.hkType, appleC) }

// ndjson is the line as the upload contract carries it.
func (l appleLine) ndjson() []byte {
	rec := map[string]any{
		"value": l.value, "startDate": "2026-03-01T10:00:00Z", "endDate": "2026-03-01T10:05:00Z",
		"sourceName": "Apple Watch", "device": "Apple Watch", "deviceModel": "Watch", "productType": "Watch7,1",
	}
	if l.isCategory() {
		rec["categoryType"] = l.hkType
	} else {
		rec["quantityType"] = l.hkType
		rec["unit"] = l.unit
	}
	b, err := json.Marshal(rec)
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

// uploadApple sends each line as a part of its own and drains the ETL.
func uploadApple(t *testing.T, url, key string, user uuid.UUID, drain func(), lines []appleLine) {
	t.Helper()
	code, body := biomarkerCall(t, "POST", url+"/v1/users/"+user.String()+"/tokens", key,
		[]byte(`{"scopes":["upload"]}`), "Content-Type", "application/json")
	require.Equal(t, http.StatusCreated, code, string(body))
	var tok struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(body, &tok))
	for i, l := range lines {
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		_, err := zw.Write(l.ndjson())
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		code, body := biomarkerCall(t, "POST", url+"/v1/ingest/apple-health", tok.Token, gz.Bytes(),
			"Content-Type", "application/gzip", collect.HeaderType, l.hkType, collect.HeaderDay, "2026-03-01",
			collect.HeaderBatch, "biomarkers", collect.HeaderPart, strconv.Itoa(i))
		require.Equal(t, http.StatusOK, code, "%s: %s", l.hkType, body)
	}
	drain()
}

func getJSON(t *testing.T, url, key string, out any) {
	t.Helper()
	code, body := biomarkerCall(t, "GET", url, key, nil)
	require.Equal(t, http.StatusOK, code, "%s: %s", url, body)
	require.NoError(t, json.Unmarshal(body, out), string(body))
}

func quantitySamples(t *testing.T, url, key string, user uuid.UUID, name string) []read.Sample {
	t.Helper()
	var page struct {
		Data []read.Sample `json:"data"`
	}
	getJSON(t, url+"/v1/users/"+user.String()+"/samples?type="+name, key, &page)
	return page.Data
}

func categorySamples(t *testing.T, url, key string, user uuid.UUID) []read.CategorySample {
	t.Helper()
	var page struct {
		Data []read.CategorySample `json:"data"`
	}
	getJSON(t, url+"/v1/users/"+user.String()+"/category-samples?limit=200", key, &page)
	return page.Data
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestAppleBiomarkersRoundTrip(t *testing.T) {
	url, key, user, drain := biomarkerServer(t)
	lines := appleBiomarkerLines()
	require.Len(t, lines, 37)
	uploadApple(t, url, key, user, drain, lines)

	cats := map[string]read.CategorySample{}
	for _, c := range categorySamples(t, url, key, user) {
		cats[c.Type] = c
	}
	for _, l := range lines {
		if l.isCategory() {
			c, ok := cats[l.name]
			require.True(t, ok, "%s was not stored", l.name)
			require.NotNil(t, c.ValueInt, l.name)
			assert.Equal(t, int(l.value), *c.ValueInt, l.name)
			if l.label == "" {
				assert.True(t, c.ValueLabel == nil || *c.ValueLabel == "", l.name)
			} else {
				require.NotNil(t, c.ValueLabel, l.name)
				assert.Equal(t, l.label, *c.ValueLabel, l.name)
			}
			continue
		}
		got := quantitySamples(t, url, key, user, l.name)
		require.Len(t, got, 1, l.name)
		want, declared := model.StorageUnit(l.name)
		require.True(t, declared, l.name)
		require.NotNil(t, got[0].Unit, l.name)
		assert.Equal(t, want, *got[0].Unit, l.name)
		assert.InDelta(t, l.stored, got[0].Value, 1e-9, l.name)
	}

	// The walking steadiness is also an activity Observation as a percentage.
	var bundle fhir.Bundle
	getJSON(t, url+"/v1/users/"+user.String()+"/fhir/Observation?type=apple_walking_steadiness", key, &bundle)
	require.Len(t, bundle.Entry, 1)
	obs := bundle.Entry[0].Resource
	require.NotEmpty(t, obs.Category)
	assert.Equal(t, fhir.CategoryActivity, obs.Category[0].Coding[0].Code)
	require.NotNil(t, obs.ValueQuantity)
	assert.Equal(t, "%", obs.ValueQuantity.Code, "the UCUM code")
	require.NotNil(t, obs.ValueQuantity.Value)
	assert.InDelta(t, 90, *obs.ValueQuantity.Value, 1e-9)

	// The CSV export carries it, by the columns of the JSON record.
	code, body := biomarkerCall(t, "GET", url+"/v1/users/"+user.String()+"/exports/samples?type=apple_walking_steadiness", key, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	rows, err := csv.NewReader(bytes.NewReader(body)).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 2, "a header and one row")
	col := map[string]int{}
	for i, h := range rows[0] {
		col[h] = i
	}
	assert.Equal(t, "apple_walking_steadiness", rows[1][col["type"]])
	assert.Equal(t, "percent", rows[1][col["unit"]])
	v, err := strconv.ParseFloat(rows[1][col["value"]], 64)
	require.NoError(t, err)
	assert.InDelta(t, 90, v, 1e-9)

	// And the MCP tool reads the same record as REST.
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{key}}, MaxRetries: -1,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "get_samples",
		Arguments: map[string]any{"user_id": user.String(), "type": "apple_walking_steadiness"}})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Len(t, res.Content, 1)
	txt, ok := res.Content[0].(*sdk.TextContent)
	require.True(t, ok)
	var out struct {
		Records []read.Sample `json:"records"`
	}
	require.NoError(t, json.Unmarshal([]byte(txt.Text), &out), txt.Text)
	require.Len(t, out.Records, 1)
	assert.Equal(t, "apple_walking_steadiness", out.Records[0].Type)
	assert.InDelta(t, 90, out.Records[0].Value, 1e-9)
}

func TestAppleBiomarkersRespectConsent(t *testing.T) {
	url, key, user, drain := biomarkerServer(t)
	var granted []string
	for _, c := range consent.Categories {
		if c != consent.Respiratory && c != consent.Reproductive {
			granted = append(granted, c)
		}
	}
	body, err := json.Marshal(map[string]any{"granted": granted})
	require.NoError(t, err)
	code, resp := biomarkerCall(t, "PUT", url+"/v1/users/"+user.String()+"/consents/apple_health", key, body,
		"Content-Type", "application/json")
	require.Equal(t, http.StatusOK, code, string(resp))

	lines := appleBiomarkerLines()
	uploadApple(t, url, key, user, drain, lines)

	refused := map[string]bool{}
	for _, l := range lines {
		if consent.Of(l.name) == consent.Respiratory || consent.Of(l.name) == consent.Reproductive {
			refused[l.name] = true
		}
	}
	for _, n := range []string{"apple_sleeping_breathing_disturbances", "peripheral_perfusion_index", "pregnancy",
		"lactation", "contraceptive", "menopausal_state", "bleeding_during_pregnancy", "bleeding_after_pregnancy",
		"bleeding_after_menopause"} {
		require.True(t, refused[n], "%s is filed under a refused category", n)
	}

	stored := map[string]bool{}
	for _, c := range categorySamples(t, url, key, user) {
		stored[c.Type] = true
	}
	for _, l := range lines {
		if !l.isCategory() {
			stored[l.name] = len(quantitySamples(t, url, key, user, l.name)) > 0
		}
	}
	for _, l := range lines {
		if refused[l.name] {
			assert.False(t, stored[l.name], "%s is stored although its category is refused", l.name)
		} else {
			assert.True(t, stored[l.name], "%s is lost although its category is allowed", l.name)
		}
	}
	assert.True(t, stored["apple_walking_steadiness"])
}
