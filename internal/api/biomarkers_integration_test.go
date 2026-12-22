// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	// The connectors of the device scores register themselves for the ETL.
	_ "github.com/soma-intelligence/open-health-sync/connectors/garmin"
	_ "github.com/soma-intelligence/open-health-sync/connectors/oura"
	_ "github.com/soma-intelligence/open-health-sync/connectors/ultrahuman"
	_ "github.com/soma-intelligence/open-health-sync/connectors/xiaomi"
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
	url, key, user, drain, _, _ = biomarkerStack(t)
	return url, key, user, drain
}

// biomarkerStack is biomarkerServer with the environment and the raw store
// behind it, for the tests that store raw lines of a provider with no upload
// route.
func biomarkerStack(t *testing.T) (url, key string, user uuid.UUID, drain func(), e *env, raw rawstore.Store) {
	t.Helper()
	e = newEnv(t, func(d *api.Deps) {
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
	return srv.URL, e.keyA, user, drain, e, raw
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

// uploadToken makes a token of the user that can upload.
func uploadToken(t *testing.T, url, key string, user uuid.UUID) (tok struct {
	Token string `json:"token"`
}) {
	t.Helper()
	code, body := biomarkerCall(t, "POST", url+"/v1/users/"+user.String()+"/tokens", key,
		[]byte(`{"scopes":["upload"]}`), "Content-Type", "application/json")
	require.Equal(t, http.StatusCreated, code, string(body))
	require.NoError(t, json.Unmarshal(body, &tok))
	return tok
}

// uploadApple sends each line as a part of its own and drains the ETL.
func uploadApple(t *testing.T, url, key string, user uuid.UUID, drain func(), lines []appleLine) {
	t.Helper()
	tok := uploadToken(t, url, key, user)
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

// hcWant is a record a Health Connect line must give: a quantity sample of
// that name with one of those values (in the storage unit), or a category
// sample with that value and label.
type hcWant struct {
	name     string
	values   []float64
	category bool
	label    string
}

// hcLine is one Health Connect line and what the pipeline must store for it.
type hcLine struct {
	recordType string
	line       string
	want       []hcWant
}

const hcMeta = `"metadata":{"id":"%s","dataOrigin":"com.example.app","recordingMethod":"automatic"}`

func hcRecord(recordType, id, fields string) hcLine {
	return hcLine{recordType: recordType, line: `{"recordType":"` + recordType + `",` +
		strings.Replace(hcMeta, "%s", id, 1) + `,` + fields + `}`}
}

// hcBiomarkerLines is one line of each of the 19 record types added after the
// first 22, with invented values.
func hcBiomarkerLines() []hcLine {
	at := `"time":"2026-03-01T10:00:00Z","zoneOffset":"+01:00"`
	span := `"startTime":"2026-03-01T08:00:00Z","endTime":"2026-03-01T08:25:00Z","startZoneOffset":"+01:00"`
	points := func(field string, a, b float64) string {
		return fmt.Sprintf(`"startTime":"2026-03-01T08:00:00Z","endTime":"2026-03-01T08:02:00Z","samples":[`+
			`{"time":"2026-03-01T08:00:00Z","%[1]s":%[2]v},{"time":"2026-03-01T08:01:00Z","%[1]s":%[3]v}]`, field, a, b)
	}
	with := func(l hcLine, w ...hcWant) hcLine { l.want = w; return l }
	q := func(name string, v ...float64) hcWant { return hcWant{name: name, values: v} }
	c := func(name string, v float64, label string) hcWant {
		return hcWant{name: name, values: []float64{v}, category: true, label: label}
	}
	return []hcLine{
		with(hcRecord("Vo2Max", "hc-vo2", at+`,"vo2MillilitersPerMinuteKilogram":45.5`), q("vo2_max", 45.5)),
		with(hcRecord("LeanBodyMass", "hc-lean", at+`,"massKilograms":55.5`), q("lean_body_mass", 55.5)),
		with(hcRecord("BoneMass", "hc-bone", at+`,"massKilograms":3.1`), q("bone_mass", 3.1)),
		with(hcRecord("BodyWaterMass", "hc-water", at+`,"massKilograms":40.2`), q("water_mass", 40.2)),
		with(hcRecord("BasalBodyTemperature", "hc-bbt", at+`,"temperatureCelsius":36.4,"measurementLocation":"mouth"`),
			q("basal_body_temperature", 36.4)),
		with(hcRecord("FloorsClimbed", "hc-floors", span+`,"floors":12`), q("flights_climbed", 12)),
		with(hcRecord("WheelchairPushes", "hc-push", span+`,"count":240`), q("push_count", 240)),
		with(hcRecord("ElevationGained", "hc-elev", span+`,"elevationMeters":35`), q("elevation_gain", 35)),
		with(hcRecord("StepsCadence", "hc-cad", points("rate", 168, 171)), q("step_cadence", 168, 171)),
		with(hcRecord("CyclingPedalingCadence", "hc-rpm", points("revolutionsPerMinute", 85, 88)), q("cycling_cadence", 85, 88)),
		with(hcRecord("Power", "hc-power", points("powerWatts", 210, 0)), q("exercise_power", 0, 210)),
		with(hcRecord("Speed", "hc-speed", points("speedMetersPerSecond", 3.1, 3.3)), q("exercise_speed", 3.1, 3.3)),
		with(hcRecord("SkinTemperature", "hc-skin", `"startTime":"2026-03-01T01:00:00Z","endTime":"2026-03-01T07:00:00Z",`+
			`"baselineCelsius":33.0,"measurementLocation":"wrist","deltas":[`+
			`{"time":"2026-03-01T02:00:00Z","deltaCelsius":0.2},{"time":"2026-03-01T03:00:00Z","deltaCelsius":0.4}]`),
			q("body_temperature_deviation", 0.3), q("skin_temperature", 33.2, 33.4)),
		with(hcRecord("ActivityIntensity", "hc-intensity", span+`,"activityIntensityType":"moderate"`), q("moderate_activity_time", 25)),
		with(hcRecord("MindfulnessSession", "hc-mind", span+`,"mindfulnessSessionType":"breathing","title":"t","notes":"n"`),
			c("mindful_session", 0, "breathing")),
		with(hcRecord("MenstruationPeriod", "hc-period", `"startTime":"2026-03-01T00:00:00Z","endTime":"2026-03-05T00:00:00Z"`),
			c("menstrual_period", 0, "")),
		with(hcRecord("SexualActivity", "hc-sex", at+`,"protectionUsed":"protected"`), c("sexual_activity", 0, "")),
		with(hcRecord("OvulationTest", "hc-ovu", at+`,"result":"positive"`), c("ovulation_test_result", 2, "luteinizing_hormone_surge")),
		with(hcRecord("CervicalMucus", "hc-mucus", at+`,"appearance":"creamy","sensation":"light"`), c("cervical_mucus_quality", 3, "creamy")),
	}
}

// uploadHealthConnect sends each line as a part of its own and drains the ETL.
func uploadHealthConnect(t *testing.T, url, key string, user uuid.UUID, drain func(), batch string, lines []hcLine) {
	t.Helper()
	tok := uploadToken(t, url, key, user)
	for i, l := range lines {
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		_, err := zw.Write([]byte(l.line + "\n"))
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		code, body := biomarkerCall(t, "POST", url+"/v1/ingest/health-connect", tok.Token, gz.Bytes(),
			"Content-Type", "application/gzip", collect.HeaderType, l.recordType, collect.HeaderDay, "2026-03-01",
			collect.HeaderBatch, batch, collect.HeaderPart, strconv.Itoa(i))
		require.Equal(t, http.StatusOK, code, "%s: %s", l.recordType, body)
	}
	drain()
}

// sortedValues is the values of the samples, smallest first.
func sortedValues(samples []read.Sample) []float64 {
	out := make([]float64, 0, len(samples))
	for _, s := range samples {
		out = append(out, s.Value)
	}
	slices.Sort(out)
	return out
}

func TestHealthConnectBiomarkersRoundTrip(t *testing.T) {
	url, key, user, drain := biomarkerServer(t)
	lines := hcBiomarkerLines()
	require.Len(t, lines, 19)
	uploadHealthConnect(t, url, key, user, drain, "biomarkers", lines)

	cats := map[string]read.CategorySample{}
	for _, c := range categorySamples(t, url, key, user) {
		cats[c.Type] = c
	}
	for _, l := range lines {
		for _, w := range l.want {
			if w.category {
				c, ok := cats[w.name]
				require.True(t, ok, "%s: %s was not stored", l.recordType, w.name)
				require.NotNil(t, c.ValueInt, w.name)
				assert.Equal(t, int(w.values[0]), *c.ValueInt, w.name)
				if w.label == "" {
					assert.True(t, c.ValueLabel == nil || *c.ValueLabel == "", w.name)
				} else {
					require.NotNil(t, c.ValueLabel, w.name)
					assert.Equal(t, w.label, *c.ValueLabel, w.name)
				}
				continue
			}
			got := sortedValues(quantitySamples(t, url, key, user, w.name))
			require.Len(t, got, len(w.values), "%s: %s", l.recordType, w.name)
			assert.InDeltaSlice(t, w.values, got, 1e-6, "%s: %s", l.recordType, w.name)
		}
	}

	// The title and the notes of the mindful session were not kept.
	var md map[string]any
	require.NoError(t, json.Unmarshal(cats["mindful_session"].Metadata, &md))
	require.NotEmpty(t, md)
	for k := range md {
		assert.NotContains(t, k, "title")
		assert.NotContains(t, k, "notes")
	}
}

func TestHealthConnectBiomarkersRespectConsent(t *testing.T) {
	url, key, user, drain := biomarkerServer(t)
	var granted []string
	for _, c := range consent.Categories {
		if c != consent.Respiratory && c != consent.Reproductive {
			granted = append(granted, c)
		}
	}
	body, err := json.Marshal(map[string]any{"granted": granted})
	require.NoError(t, err)
	code, resp := biomarkerCall(t, "PUT", url+"/v1/users/"+user.String()+"/consents/health_connect", key, body,
		"Content-Type", "application/json")
	require.Equal(t, http.StatusOK, code, string(resp))

	lines := hcBiomarkerLines()
	uploadHealthConnect(t, url, key, user, drain, "consent", lines)

	refused := map[string]bool{"menstrual_period": true, "ovulation_test_result": true, "cervical_mucus_quality": true,
		"sexual_activity": true, "basal_body_temperature": true, "vo2_max": true}
	stored := map[string]bool{}
	for _, c := range categorySamples(t, url, key, user) {
		stored[c.Type] = true
	}
	for _, l := range lines {
		for _, w := range l.want {
			if !w.category {
				stored[w.name] = len(quantitySamples(t, url, key, user, w.name)) > 0
			}
		}
	}
	for _, l := range lines {
		for _, w := range l.want {
			if refused[w.name] {
				assert.True(t, consent.Of(w.name) == consent.Respiratory || consent.Of(w.name) == consent.Reproductive, w.name)
				assert.False(t, stored[w.name], "%s is stored although its category is refused", w.name)
			} else {
				assert.True(t, stored[w.name], "%s is lost although its category is allowed", w.name)
			}
		}
	}
}

// TestHealthConnectResend: a series sent again adds no row, and a skin
// temperature edited on the phone leaves one deviation, with the new value.
func TestHealthConnectResend(t *testing.T) {
	url, key, user, drain := biomarkerServer(t)
	var cadence, skin hcLine
	for _, l := range hcBiomarkerLines() {
		switch l.recordType {
		case "StepsCadence":
			cadence = l
		case "SkinTemperature":
			skin = l
		}
	}
	uploadHealthConnect(t, url, key, user, drain, "first", []hcLine{cadence, skin})
	require.Len(t, quantitySamples(t, url, key, user, "step_cadence"), 2)
	deviation := quantitySamples(t, url, key, user, "body_temperature_deviation")
	require.Len(t, deviation, 1)
	assert.InDelta(t, 0.3, deviation[0].Value, 1e-9)

	uploadHealthConnect(t, url, key, user, drain, "second", []hcLine{cadence, skin})
	assert.Len(t, quantitySamples(t, url, key, user, "step_cadence"), 2, "the cadence series sent again")
	assert.Len(t, quantitySamples(t, url, key, user, "skin_temperature"), 2, "the skin points sent again")
	assert.Len(t, quantitySamples(t, url, key, user, "body_temperature_deviation"), 1)

	edited := strings.NewReplacer(`"deltaCelsius":0.2`, `"deltaCelsius":0.6`, `"deltaCelsius":0.4`, `"deltaCelsius":0.8`).Replace(skin.line)
	require.NotEqual(t, skin.line, edited)
	skin.line = edited
	uploadHealthConnect(t, url, key, user, drain, "third", []hcLine{skin})
	deviation = quantitySamples(t, url, key, user, "body_temperature_deviation")
	require.Len(t, deviation, 1, "the edit replaces the stored deviation")
	assert.InDelta(t, 0.7, deviation[0].Value, 1e-9)
	assert.Len(t, quantitySamples(t, url, key, user, "skin_temperature"), 4,
		"the edited points are new rows beside the old ones, as a heart rate series is")
}

// TestHealthConnectPeriodExtended: an app extends a menstruation period day by
// day under the same record id. The stored row keeps the latest end, once.
func TestHealthConnectPeriodExtended(t *testing.T) {
	url, key, user, drain := biomarkerServer(t)
	period := func(end string) hcLine {
		return hcRecord("MenstruationPeriod", "hc-period", `"startTime":"2026-03-01T00:00:00Z","endTime":"`+end+`"`)
	}
	periods := func() []read.CategorySample {
		var out []read.CategorySample
		for _, c := range categorySamples(t, url, key, user) {
			if c.Type == "menstrual_period" {
				out = append(out, c)
			}
		}
		return out
	}
	uploadHealthConnect(t, url, key, user, drain, "day1", []hcLine{period("2026-03-02T00:00:00Z")})
	got := periods()
	require.Len(t, got, 1)
	require.NotNil(t, got[0].EndDate)
	assert.Equal(t, "2026-03-02T00:00:00Z", got[0].EndDate.UTC().Format(time.RFC3339))

	uploadHealthConnect(t, url, key, user, drain, "day5", []hcLine{period("2026-03-06T00:00:00Z")})
	got = periods()
	require.Len(t, got, 1, "the extension replaces the stored period")
	require.NotNil(t, got[0].EndDate)
	assert.Equal(t, "2026-03-06T00:00:00Z", got[0].EndDate.UTC().Format(time.RFC3339))
}

// deviceScoreLines is one raw line of each provider that stores a device score:
// the data type the connector pulls or receives, and the line as stored. A
// line in also is stored in the same raw object: a control reading of the
// provider that no consent state used here refuses. Only Xiaomi has one; an Oura
// object holds a single data type, so its control is an object of its own.
var deviceScoreLines = []struct{ provider, dataType, line, also string }{
	{"garmin", "stressDetails", `{"summaryId":"sd-1","calendarDate":"2026-03-01","startTimeInSeconds":1772319600,` +
		`"startTimeOffsetInSeconds":3600,"timeOffsetStressLevelValues":{"0":25,"180":30,"360":-1},` +
		`"timeOffsetBodyBatteryValues":{"0":70,"180":69}}`, ""},
	{"garmin", "dailies", `{"summaryId":"d-1","calendarDate":"2026-03-01","startTimeInSeconds":1772319600,` +
		`"startTimeOffsetInSeconds":3600,"durationInSeconds":86400,"steps":8000,"restingHeartRateInBeatsPerMinute":55,` +
		`"averageStressLevel":30,"maxStressLevel":80}`, ""},
	{"oura", "daily_spo2", `{"id":"spo2-1","day":"2026-03-01","spo2_percentage":{"average":96.5},"breathing_disturbance_index":4}`, ""},
	{"oura", "heartrate", `{"bpm":61,"source":"rest","timestamp":"2026-03-01T10:00:00+00:00"}`, ""},
	{"ultrahuman", "daily_metrics", `{"date":"2026-03-08","body":{"data":{"metric_data":[` +
		`{"type":"recovery_index","object":{"value":80}},{"type":"movement_index","object":{"value":60}},` +
		`{"type":"metabolic_score","object":{"value":null}}]}}}`, ""},
	{"xiaomi", "fitness_data", `{"table":"fitness_data","sid":"2000000001","key":"stress","time":1772960400,` +
		`"value":{"time":1772960400,"stress":35,"timezone":4}}`,
		`{"table":"fitness_data","sid":"2000000001","key":"heart_rate","time":1772928240,"value":{"bpm":62}}`},
}

// storeDeviceScoreLines stores each raw line of deviceScoreLines for the user
// as the collector would (the file, its raw_objects row and its ETL job) and
// drains the ETL.
func storeDeviceScoreLines(t *testing.T, e *env, raw rawstore.Store, user uuid.UUID, drain func()) {
	t.Helper()
	ctx := context.Background()
	for i, l := range deviceScoreLines {
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		body := l.line + "\n"
		if l.also != "" {
			body += l.also + "\n"
		}
		_, err := zw.Write([]byte(body))
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		batch := fmt.Sprintf("scores%d", i)
		key := rawstore.Key(e.tenantA, user, l.provider, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), batch, 0)
		require.NoError(t, raw.Put(ctx, key, bytes.NewReader(gz.Bytes())))
		sum := sha256.Sum256(gz.Bytes())
		tx, err := e.pool.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `
			INSERT INTO ohs_sync.raw_objects (tenant_id, user_id, provider, key, content_hash, size_bytes, batch, part, data_type)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8)`,
			e.tenantA, user, l.provider, key, hex.EncodeToString(sum[:]), gz.Len(), batch, l.dataType)
		require.NoError(t, err)
		require.NoError(t, queue.EnqueueETL(ctx, tx, queue.ETLJob{TenantID: e.tenantA, UserID: user, Provider: l.provider, Key: key}))
		require.NoError(t, tx.Commit(ctx))
	}
	drain()

	// Every object stored above has a job that finished: a refused or missing score
	// proves nothing about a line that was never processed.
	var done, other, spo2Done int
	require.NoError(t, e.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE j.status = 'done'),
		       count(*) FILTER (WHERE j.status <> 'done'),
		       count(*) FILTER (WHERE j.status = 'done' AND o.data_type = 'daily_spo2')
		FROM ohs_sync.raw_objects o
		JOIN ohs_sync.etl_jobs j ON j.tenant_id = o.tenant_id AND j.user_id = o.user_id AND j.key = o.key
		WHERE o.tenant_id = $1 AND o.user_id = $2`, e.tenantA, user).Scan(&done, &other, &spo2Done))
	assert.Equal(t, len(deviceScoreLines), done, "an ETL job finished for every stored raw object")
	assert.Zero(t, other, "no job is pending, running or parked")
	assert.Equal(t, 1, spo2Done, "the daily_spo2 object was processed")
}

func TestDeviceScoresRoundTrip(t *testing.T) {
	url, key, user, drain, e, raw := biomarkerStack(t)
	storeDeviceScoreLines(t, e, raw, user, drain)

	for name, want := range map[string][]float64{
		"garmin_stress_level":         {25, 30},
		"garmin_body_battery":         {69, 70},
		"xiaomi_stress_level":         {35},
		"ultrahuman_recovery_index":   {80},
		"ultrahuman_movement_index":   {60},
		"breathing_disturbance_index": {4},
		"oxygen_saturation":           {96.5},
	} {
		got := quantitySamples(t, url, key, user, name)
		require.Len(t, got, len(want), name)
		assert.InDeltaSlice(t, want, sortedValues(got), 1e-9, name)
		unit, declared := model.StorageUnit(name)
		require.True(t, declared, name)
		for _, s := range got {
			require.NotNil(t, s.Unit, name)
			assert.Equal(t, unit, *s.Unit, name)
		}
	}
	assert.Empty(t, quantitySamples(t, url, key, user, "ultrahuman_metabolic_score"), "a null score is not stored")
}

func TestDeviceScoresRespectConsent(t *testing.T) {
	url, key, user, drain, e, raw := biomarkerStack(t)
	var granted []string
	for _, c := range consent.Categories {
		if c != consent.Respiratory && c != consent.Mental {
			granted = append(granted, c)
		}
	}
	body, err := json.Marshal(map[string]any{"granted": granted})
	require.NoError(t, err)
	for _, l := range deviceScoreLines {
		code, resp := biomarkerCall(t, "PUT", url+"/v1/users/"+user.String()+"/consents/"+l.provider, key, body,
			"Content-Type", "application/json")
		require.Equal(t, http.StatusOK, code, string(resp))
	}
	storeDeviceScoreLines(t, e, raw, user, drain)

	for _, name := range []string{"garmin_body_battery", "ultrahuman_recovery_index", "ultrahuman_movement_index"} {
		assert.NotEmpty(t, quantitySamples(t, url, key, user, name), "%s is filed under Other, which is allowed", name)
	}
	// Positive controls: an allowed reading of the same provider, stored through the same
	// path, is there. Without them the absences below would also hold for a line that
	// was never processed.
	assert.Len(t, quantitySamples(t, url, key, user, model.QTHeartRate), 2, "the Xiaomi and Oura heart rates are allowed")

	// The Garmin day carries stress figures too. They are samples of their own, refused
	// above; none is left in the metadata of the day's other records.
	var day struct {
		Data []read.DailySummary `json:"data"`
	}
	getJSON(t, url+"/v1/users/"+user.String()+"/daily", key, &day)
	require.NotEmpty(t, day.Data, "the Garmin day is stored")
	steps := quantitySamples(t, url, key, user, model.QTStepCount)
	require.Len(t, steps, 1, "the Garmin day's steps are stored")
	rest := quantitySamples(t, url, key, user, model.QTRestingHeartRate)
	require.NotEmpty(t, rest)
	for _, d := range day.Data {
		assert.NotContains(t, strings.ToLower(string(d.Metadata)), "stress", "daily summary metadata")
	}
	for _, s := range append(steps, rest...) {
		assert.NotContains(t, strings.ToLower(string(s.Metadata)), "stress", "sample metadata")
	}
	for _, name := range []string{"garmin_stress_level", "xiaomi_stress_level", "breathing_disturbance_index",
		"oxygen_saturation", "ultrahuman_metabolic_score"} {
		assert.Empty(t, quantitySamples(t, url, key, user, name), "%s is stored although its category is refused", name)
	}
}
