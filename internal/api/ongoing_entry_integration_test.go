// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/applehealth/export"
	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/collect"
)

// ongoingEntry is a server with one user and the two ways an Apple Health entry
// reaches it: the lines of an app and a Health app export.
type ongoingEntry struct {
	t        *testing.T
	url, key string
	user     string
	token    string
	drain    func()
	parts    int
}

func newOngoingEntry(t *testing.T) *ongoingEntry {
	t.Helper()
	url, key, user, drain := biomarkerServer(t)
	code, body := biomarkerCall(t, "POST", url+"/v1/users/"+user.String()+"/tokens", key,
		[]byte(`{"scopes":["upload"]}`), "Content-Type", "application/json")
	require.Equal(t, http.StatusCreated, code, string(body))
	var tok struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(body, &tok))
	return &ongoingEntry{t: t, url: url, key: key, user: user.String(), token: tok.Token, drain: drain}
}

// line uploads one line as a part of its own, as the SDK does, and processes it.
func (o *ongoingEntry) line(line string) {
	o.t.Helper()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, err := zw.Write([]byte(line + "\n"))
	require.NoError(o.t, err)
	require.NoError(o.t, zw.Close())
	code, body := biomarkerCall(o.t, "POST", o.url+"/v1/ingest/apple-health", o.token, gz.Bytes(),
		"Content-Type", "application/gzip", collect.HeaderType, appleC+"Pregnancy", collect.HeaderDay, "2026-01-10",
		collect.HeaderBatch, "ongoing", collect.HeaderPart, strconv.Itoa(o.parts))
	require.Equal(o.t, http.StatusOK, code, string(body))
	o.parts++
	o.drain()
}

// importExport converts and uploads an export made on date by the given iOS
// version that holds the entry with the given end, as `ohs import apple-health`
// does.
func (o *ongoingEntry) importExport(date, version, end string) {
	o.t.Helper()
	name := filepath.Join(o.t.TempDir(), "export.xml")
	require.NoError(o.t, os.WriteFile(name, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<HealthData locale="en_US">
 <ExportDate value="`+date+`"/>
 <Record type="HKCategoryTypeIdentifierPregnancy" sourceName="Health" sourceVersion="`+version+`" startDate="2026-01-10 15:30:00 +0100" endDate="`+end+`" value="HKCategoryValueNotApplicable"/>
</HealthData>`), 0o600))
	e, err := export.Open(name)
	require.NoError(o.t, err)
	defer e.Close()
	size, err := e.XMLSize()
	require.NoError(o.t, err)
	u := export.Uploader{Endpoint: o.url + "/v1/ingest/apple-health", Token: o.token, Batch: export.BatchID(date, size, export.Options{})}
	_, err = export.Convert(context.Background(), e, export.Options{}, func(p export.Part) error {
		dup, err := u.Upload(context.Background(), p)
		assert.False(o.t, dup, "the server must process every export of this test")
		return err
	})
	require.NoError(o.t, err)
	o.drain()
}

// check asserts that the entry is stored once, and open (end "") or closed.
func (o *ongoingEntry) check(end string) {
	o.t.Helper()
	var page struct {
		Data []read.CategorySample `json:"data"`
	}
	getJSON(o.t, o.url+"/v1/users/"+o.user+"/category-samples?type=pregnancy&view=all", o.key, &page)
	require.Len(o.t, page.Data, 1)
	got := page.Data[0]
	assert.Equal(o.t, time.Date(2026, 1, 10, 14, 30, 0, 0, time.UTC), got.StartDate)
	var md map[string]any
	require.NoError(o.t, json.Unmarshal(got.Metadata, &md))
	if end == "" {
		assert.Nil(o.t, got.EndDate, "an open entry has no end")
		assert.Equal(o.t, true, md["ongoing"])
		return
	}
	require.NotNil(o.t, got.EndDate)
	assert.Equal(o.t, end, got.EndDate.Format(time.RFC3339))
	assert.NotContains(o.t, md, "ongoing")
}

const (
	ongoingLine = `{"categoryType":"HKCategoryTypeIdentifierPregnancy","value":0,"startDate":"2026-01-10T14:30:00.000Z",`
	openLine    = ongoingLine + `"endDate":"4001-01-01T00:00:00.000Z","uuid":"entry-open"}`
	closedLine  = ongoingLine + `"endDate":"2026-03-01T09:00:00.000Z","uuid":"entry-closed"}`
	deleteOpen  = `{"deletedUuid":"entry-open"}`
)

// A pregnancy the person has not closed has an end in the year 4001 in
// HealthKit. When she closes it the phone sends the closed copy under a new
// UUID and the deletion of the open one, in two parts that can be processed in
// either order. One entry stays, closed.
func TestAppleBiomarkersEntryStillRunning(t *testing.T) {
	for name, parts := range map[string][]string{
		"closed copy first": {closedLine, deleteOpen},
		"deletion first":    {deleteOpen, closedLine},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOngoingEntry(t)
			o.line(openLine)
			o.check("")
			for _, l := range parts {
				o.line(l)
			}
			o.check("2026-03-01T09:00:00Z")
		})
	}
}

// Two exports, one made while the entry runs and one after: an export has no
// UUID and no deletion, so the closed copy itself replaces the open one. An
// older export imported last does not open the entry again.
func TestAppleBiomarkersEntryClosedInALaterExport(t *testing.T) {
	const running, over = "4001-01-01 01:00:00 +0100", "2026-03-01 10:00:00 +0100"
	o := newOngoingEntry(t)
	o.importExport("2026-02-01 09:00:00 +0100", "26.1", running)
	o.check("")
	o.importExport("2026-03-15 09:00:00 +0100", "26.2", over)
	o.check("2026-03-01T09:00:00Z")
	o.importExport("2026-01-20 09:00:00 +0100", "26.0", running)
	o.check("2026-03-01T09:00:00Z")
}
