// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A list read with order=desc is the same list newest first, paged by a
// cursor that follows that order.
func TestListsNewestFirst(t *testing.T) {
	e := newEnv(t)
	u := e.user(e.tenantA, "o-1")
	sleepID, workoutID := e.seed(e.tenantA, u)
	base := "/v1/users/" + u.String()
	t0 := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)

	// More than one record in every list, two of them sharing a time.
	e.sleepSession(u, "apple_health", t0.Add(14*time.Hour), t0.Add(22*time.Hour))
	e.sleepSession(u, "oura", t0.Add(38*time.Hour), t0.Add(46*time.Hour))
	e.workout(u, "apple_health", t0.Add(26*time.Hour), t0.Add(27*time.Hour))
	e.workout(u, "apple_health", t0.Add(26*time.Hour), t0.Add(27*time.Hour))
	e.category(e.tenantA, u, "apple_health", "mindful_session", "done", t0.Add(time.Hour), "")
	e.category(e.tenantA, u, "apple_health", "mindful_session", "done", t0.Add(2*time.Hour), "")
	e.exec(`INSERT INTO ohs_data.nutrition_logs (tenant_id, user_id, provider, start_date, meal_type, content_hash)
		VALUES ($1, $2, 'apple_health', $3, 'dinner', 'meal-2'), ($1, $2, 'apple_health', $4, 'breakfast', 'meal-3')`,
		e.tenantA, u, t0.Add(10*time.Hour), t0.Add(24*time.Hour))
	for i := range 3 {
		e.seedECG(e.tenantA, u, "apple_health", t0.Add(time.Duration(i)*time.Hour), 1, 1, 10, 3)
	}
	for i := range 3 {
		e.exec(`INSERT INTO ohs_data.daily_summaries (tenant_id, user_id, provider, summary_date, step_count, content_hash)
			VALUES ($1, $2, 'withings', $3, 100, $4)`, e.tenantA, u, t0.AddDate(0, 0, i).Format(time.DateOnly), fmt.Sprintf("o-day-%d", i))
	}

	for _, path := range []string{
		"/samples?type=heart_rate&",
		"/samples?type=heart_rate&view=all&",
		"/samples?type=heart_rate&start=2026-03-01T09:00:00Z&end=2026-03-01T12:00:00Z&",
		"/samples?type=heart_rate&end=2026-03-01T11:00:00Z&",
		"/samples?type=heart_rate&start=2026-03-01T09:00:00Z&",
		"/category-samples?",
		"/category-samples?view=all&",
		"/sleep?",
		"/sleep?view=all&",
		fmt.Sprintf("/sleep/%d/phases?", sleepID),
		"/workouts?",
		"/workouts?view=all&",
		"/workouts?type=running&start=2026-03-01&end=2026-03-03&",
		fmt.Sprintf("/workouts/%d/route?", workoutID),
		"/nutrition?",
		"/daily?",
		"/daily?view=all&",
		"/daily?start=2026-03-02&",
		"/ecg?",
	} {
		asc := e.collectIDs(base + path)
		require.GreaterOrEqual(t, len(asc), 2, path)
		assert.Equal(t, asc, e.collectIDs(base+path+"order=asc&"), "%s: asc is the default", path)
		desc := e.collectIDs(base + path + "order=desc&")
		slices.Reverse(asc)
		assert.Equal(t, asc, desc, "%s: newest first", path)
	}

	// The example of the request: the latest N of a window in one page.
	r := e.do("GET", base+"/samples?type=heart_rate&start=2026-03-01&end=2026-04-01&order=desc&limit=2", e.keyA, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	var pg page[sampleJSON]
	r.json(t, &pg)
	require.Len(t, pg.Data, 2)
	assert.Equal(t, 64.0, pg.Data[0].Value)
	assert.Equal(t, 63.0, pg.Data[1].Value)
	assert.NotNil(t, pg.NextCursor)

	for _, bad := range []string{"DESC", "newest", "1"} {
		r = e.do("GET", base+"/sleep?order="+bad, e.keyA, nil)
		require.Equal(t, http.StatusBadRequest, r.code, bad)
		var p problem
		r.json(t, &p)
		assert.Equal(t, "order must be asc or desc", p.Detail)
	}

	// Menstrual cycles are derived oldest first only.
	r = e.do("GET", base+"/menstrual-cycles?order=desc", e.keyA, nil)
	require.Equal(t, http.StatusBadRequest, r.code, string(r.body))
	var p problem
	r.json(t, &p)
	assert.Contains(t, p.Detail, "order=desc is not supported for menstrual cycles")
	r = e.do("GET", base+"/menstrual-cycles?order=asc", e.keyA, nil)
	assert.Equal(t, http.StatusOK, r.code, string(r.body))
}

// Newest first, records that share a time page by id, descending.
func TestCursorTiesNewestFirst(t *testing.T) {
	e := newEnv(t)
	u := e.user(e.tenantA, "o-1")
	at := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	var want []int64
	for i := range 5 {
		want = append(want, e.sample(u, "apple_health", "apple_health", "", "heart_rate", float64(60+i), at, at))
	}
	slices.Reverse(want)
	base := "/v1/users/" + u.String() + "/samples?type=heart_rate&"
	assert.Equal(t, want, e.collectIDs(base+"view=all&order=desc&"), "every sample once, highest id first")
	merged := e.collectIDs(base)
	slices.Reverse(merged)
	assert.Equal(t, merged, e.collectIDs(base+"order=desc&"), "the merged view, reversed")
}

// An open-ended merged read newest first reaches back past every window:
// records a year apart are all listed, and the merge still leaves out a
// covered copy.
func TestMergedNewestFirstAcrossWindows(t *testing.T) {
	e := newEnv(t)
	u := e.user(e.tenantA, "o-1")
	base := "/v1/users/" + u.String() + "/samples?type=heart_rate&"
	now := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	var want []int64
	for _, ago := range []time.Duration{400 * 24 * time.Hour, 100 * 24 * time.Hour, 10 * 24 * time.Hour, time.Hour, 0} {
		at := now.Add(-ago)
		want = append(want, e.sample(u, "apple_health", "apple_health", "Apple Watch", "heart_rate", 60, at, at))
		// A worse ranked copy a minute later is covered.
		e.sample(u, "oura", "oura", "", "heart_rate", 60, at.Add(time.Minute), at.Add(time.Minute))
	}
	// A sample of another metric after the last one does not stop the read.
	e.sample(u, "apple_health", "apple_health", "", "step_count", 10, now.Add(time.Hour), now.Add(time.Hour))

	assert.Equal(t, want, e.collectIDs(base))
	slices.Reverse(want)
	assert.Equal(t, want, e.collectIDs(base+"order=desc&"))
	assert.Equal(t, want[1:], e.collectIDs(base+"order=desc&end="+now.Format(time.RFC3339)+"&"))
	assert.Equal(t, want[:3], e.collectIDs(base+"order=desc&start="+now.Add(-11*24*time.Hour).Format(time.RFC3339)+"&"))
}
