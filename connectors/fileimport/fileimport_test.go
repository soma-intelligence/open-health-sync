// SPDX-License-Identifier: AGPL-3.0-only

package fileimport

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
)

const user = "00000000-0000-0000-0000-000000000001"

func fieldsOf(t *testing.T, line []byte) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(line, &m))
	return m
}

func TestLineRoundTrip(t *testing.T) {
	at := time.Date(2026, 3, 2, 8, 0, 0, 0, time.FixedZone("x", 3600))
	s := Sample{Type: "body_mass", Start: at, Value: 154, Unit: "lb", Source: "Samsung Health", Format: "samsung_health",
		Device: "Scale"}
	require.NoError(t, s.Normalize())
	assert.Equal(t, "kg", s.Unit)
	assert.InDelta(t, 69.85, s.Value, 0.01)
	assert.Equal(t, time.UTC, s.Start.Location())
	assert.Equal(t, s.Start, s.End)
	line, err := Line(s)
	require.NoError(t, err)

	c := New()
	require.NoError(t, c.ParseUpload(connector.UploadMeta{}, bytes.NewReader(line), nil))
	res, err := c.Map(connector.RawRecord{UserID: user, Provider: Slug, Fields: fieldsOf(t, line)})
	require.NoError(t, err)
	require.Len(t, res.QuantitySamples, 1)
	q := res.QuantitySamples[0]
	assert.Equal(t, Slug, q.Provider)
	assert.Equal(t, "samsung_health", q.SourceSlug)
	assert.Equal(t, "Scale", q.DeviceModel)
	assert.Equal(t, "samsung_health", q.Metadata["import_format"])
	assert.NotContains(t, q.Metadata, "synthetic")
	assert.NotEmpty(t, q.ContentHash)

	again, err := c.Map(connector.RawRecord{UserID: user, Provider: Slug, Fields: fieldsOf(t, line)})
	require.NoError(t, err)
	assert.Equal(t, q.ContentHash, again.QuantitySamples[0].ContentHash)

	s.Synthetic = true
	line, err = Line(s)
	require.NoError(t, err)
	res, err = c.Map(connector.RawRecord{UserID: user, Provider: Slug, Fields: fieldsOf(t, line)})
	require.NoError(t, err)
	assert.Equal(t, true, res.QuantitySamples[0].Metadata["synthetic"])
}

func TestParseUploadRefuses(t *testing.T) {
	c := New()
	for name, body := range map[string]string{
		"empty":         "\n\n",
		"not json":      "hello\n",
		"extra field":   `{"type":"heart_rate","start":"2026-03-02T08:00:00Z","end":"2026-03-02T08:00:00Z","value":60,"unit":"bpm","source":"x","format":"csv","note":"y"}`,
		"unit not kept": `{"type":"body_mass","start":"2026-03-02T08:00:00Z","end":"2026-03-02T08:00:00Z","value":150,"unit":"lb","source":"x","format":"csv"}`,
		"unknown type":  `{"type":"made_up","start":"2026-03-02T08:00:00Z","end":"2026-03-02T08:00:00Z","value":1,"unit":"","source":"x","format":"csv"}`,
		"end first":     `{"type":"heart_rate","start":"2026-03-02T08:00:00Z","end":"2026-03-02T07:00:00Z","value":60,"unit":"bpm","source":"x","format":"csv"}`,
		"no source":     `{"type":"heart_rate","start":"2026-03-02T08:00:00Z","end":"2026-03-02T08:00:00Z","value":60,"unit":"bpm","source":"","format":"csv"}`,
		"too long":      string(bytes.Repeat([]byte("a"), MaxLineBytes+10)),
	} {
		assert.Error(t, c.ParseUpload(connector.UploadMeta{}, bytes.NewReader([]byte(body)), nil), name)
	}
	assert.Contains(t, c.DataTypes(), "heart_rate")
	assert.Equal(t, connector.KindSample, c.DataTypes()[0])
}
