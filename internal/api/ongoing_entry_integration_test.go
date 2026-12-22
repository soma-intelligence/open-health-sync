// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/collect"
)

// TestAppleBiomarkersEntryStillRunning uploads a pregnancy the person has not
// closed, which HealthKit ends in the year 4001, then what the phone sends once
// it is closed: the closed copy under a new UUID and the deletion of the open
// one. Only the closed one remains.
func TestAppleBiomarkersEntryStillRunning(t *testing.T) {
	url, key, user, drain := biomarkerServer(t)
	code, body := biomarkerCall(t, "POST", url+"/v1/users/"+user.String()+"/tokens", key,
		[]byte(`{"scopes":["upload"]}`), "Content-Type", "application/json")
	require.Equal(t, http.StatusCreated, code, string(body))
	var tok struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(body, &tok))
	upload := func(part, line string) {
		t.Helper()
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		_, err := zw.Write([]byte(line + "\n"))
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		code, body := biomarkerCall(t, "POST", url+"/v1/ingest/apple-health", tok.Token, gz.Bytes(),
			"Content-Type", "application/gzip", collect.HeaderType, appleC+"Pregnancy", collect.HeaderDay, "2026-01-10",
			collect.HeaderBatch, "ongoing", collect.HeaderPart, part)
		require.Equal(t, http.StatusOK, code, string(body))
	}
	stored := func() []read.CategorySample {
		t.Helper()
		drain()
		var page struct {
			Data []read.CategorySample `json:"data"`
		}
		getJSON(t, url+"/v1/users/"+user.String()+"/category-samples?type=pregnancy&view=all", key, &page)
		return page.Data
	}
	const entry = `{"categoryType":"HKCategoryTypeIdentifierPregnancy","value":0,"startDate":"2026-01-10T14:30:00.000Z",`

	upload("0", entry+`"endDate":"4001-01-01T00:00:00.000Z","uuid":"entry-open"}`)
	got := stored()
	require.Len(t, got, 1)
	assert.Equal(t, time.Date(2026, 1, 10, 14, 30, 0, 0, time.UTC), got[0].StartDate)
	assert.Nil(t, got[0].EndDate, "an open entry has no end")
	var md map[string]any
	require.NoError(t, json.Unmarshal(got[0].Metadata, &md))
	assert.Equal(t, true, md["ongoing"])

	upload("1", entry+`"endDate":"2026-03-01T09:00:00.000Z","uuid":"entry-closed"}`)
	upload("2", `{"deletedUuid":"entry-open"}`)
	got = stored()
	require.Len(t, got, 1, "the open copy is gone")
	require.NotNil(t, got[0].ExternalID)
	assert.Equal(t, "entry-closed", *got[0].ExternalID)
	require.NotNil(t, got[0].EndDate)
	assert.Equal(t, time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC), *got[0].EndDate)
	md = nil
	require.NoError(t, json.Unmarshal(got[0].Metadata, &md))
	assert.NotContains(t, md, "ongoing")
}
