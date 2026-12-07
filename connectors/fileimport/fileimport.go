// SPDX-License-Identifier: AGPL-3.0-only

// Package fileimport is the device connector of the readings a server-side
// import reads out of a file a person uploads: a Samsung Health, Google
// Takeout or Garmin export, a FIT monitoring file, a CSV or a JSON file
// (internal/intake reads them). Each reading becomes one NDJSON line
//
//	{"type":"heart_rate","start":"2026-01-02T08:00:00Z","end":"2026-01-02T08:00:00Z",
//	 "value":61,"unit":"bpm","source":"samsung_health","format":"samsung_health"}
//
// already in the canonical quantity type and its storage unit. The upload
// worker stores the lines as parts of this provider; the ETL hands each
// line back to Map, which checks it again and writes one quantity sample.
// source names the app or device family the file came from, and becomes the
// sample's source_slug; the provider stays file_import.
package fileimport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Slug is the provider name of this connector.
const Slug = "file_import"

// MaxLineBytes bounds one line: a reading is a few hundred bytes.
const MaxLineBytes = 4096

func init() {
	connector.Register(New())
}

// Connector implements connector.DeviceConnector for imported readings.
type Connector struct{}

var _ connector.DeviceConnector = (*Connector)(nil)

// New returns a ready connector.
func New() *Connector { return &Connector{} }

// Slug returns "file_import".
func (c *Connector) Slug() string { return Slug }

// Enabled is always true: the connector needs no operator keys.
func (c *Connector) Enabled(connector.Config) bool { return true }

// Errors of the line codec. Their messages never carry a value.
var (
	ErrInvalidLine = errors.New("file_import: invalid line")
	ErrNoLines     = errors.New("file_import: upload holds no line")
)

// Sample is one reading, as a line carries it.
type Sample struct {
	Type   string    `json:"type"`
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Value  float64   `json:"value"`
	Unit   string    `json:"unit"`
	Source string    `json:"source"`
	Format string    `json:"format"`
	Device string    `json:"device,omitempty"`
	// Synthetic marks a reading generated for a demo user, never a real
	// measurement.
	Synthetic bool `json:"synthetic,omitempty"`
}

// earliest is the earliest start a reading may have.
var earliest = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)

// Normalize checks a reading and rewrites its value into the storage unit of
// its quantity type. A type the model does not declare is ErrUnknownType: the
// importer counts it as skipped, never stores it.
func (s *Sample) Normalize() error {
	if _, ok := model.StorageUnit(s.Type); !ok {
		return ErrUnknownType
	}
	if math.IsNaN(s.Value) || math.IsInf(s.Value, 0) {
		return fmt.Errorf("%w: value is not a number", ErrInvalidLine)
	}
	if s.Start.IsZero() || s.Start.Before(earliest) {
		return fmt.Errorf("%w: start is missing or before 1970", ErrInvalidLine)
	}
	if s.End.IsZero() {
		s.End = s.Start
	}
	if s.End.Before(s.Start) {
		return fmt.Errorf("%w: end is before start", ErrInvalidLine)
	}
	if s.Source == "" || s.Format == "" {
		return fmt.Errorf("%w: source and format are required", ErrInvalidLine)
	}
	v, u, err := model.ToStorageUnit(s.Type, s.Value, s.Unit)
	if err != nil {
		return fmt.Errorf("%w: unit of %s is not convertible", ErrInvalidLine, s.Type)
	}
	s.Value, s.Unit = v, u
	s.Start, s.End = s.Start.UTC(), s.End.UTC()
	return nil
}

// ErrUnknownType reports a quantity type the model does not declare.
var ErrUnknownType = errors.New("file_import: quantity type not stored")

// Line returns the NDJSON line, newline included, of a normalized reading.
func Line(s Sample) ([]byte, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func decode(line []byte) (Sample, error) {
	var s Sample
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Sample{}, fmt.Errorf("%w: not a reading", ErrInvalidLine)
	}
	unit := s.Unit
	if err := s.Normalize(); err != nil {
		return Sample{}, err
	}
	if s.Unit != unit {
		return Sample{}, fmt.Errorf("%w: unit is not the storage unit", ErrInvalidLine)
	}
	return s, nil
}

// ParseUpload checks a decompressed part: every non-blank line is a
// normalized reading, and there is at least one.
func (c *Connector) ParseUpload(_ connector.UploadMeta, body io.Reader, _ connector.RawSink) error {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 1024), MaxLineBytes+1)
	lines, num := 0, 0
	for sc.Scan() {
		num++
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if _, err := decode(line); err != nil {
			return fmt.Errorf("line %d: %w", num, err)
		}
		lines++
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return fmt.Errorf("%w: line %d is longer than %d bytes", ErrInvalidLine, num+1, MaxLineBytes)
		}
		return fmt.Errorf("file_import: read upload: %w", err)
	}
	if lines == 0 {
		return ErrNoLines
	}
	return nil
}

// Map turns one stored line into one quantity sample.
func (c *Connector) Map(raw connector.RawRecord) (model.MapResult, error) {
	line, err := json.Marshal(raw.Fields)
	if err != nil {
		return model.MapResult{}, fmt.Errorf("file_import: map: %w", err)
	}
	s, err := decode(line)
	if err != nil {
		return model.MapResult{}, err
	}
	md := map[string]any{"import_format": s.Format}
	if s.Synthetic {
		md["synthetic"] = true
	}
	q := model.QuantitySample{
		UserID:       raw.UserID,
		Provider:     Slug,
		SourceSlug:   model.ResolveSourceSlug(Slug, s.Source),
		SourceName:   s.Source,
		DeviceModel:  s.Device,
		QuantityType: s.Type,
		Value:        s.Value,
		Unit:         s.Unit,
		StartDate:    s.Start,
		EndDate:      s.End,
		Metadata:     md,
	}
	q.ContentHash = model.ComputeContentHash(map[string]string{
		"user_id": raw.UserID, "provider": Slug, "quantity_type": s.Type, "source": q.SourceSlug,
		"start_date": s.Start.Format(time.RFC3339Nano), "end_date": s.End.Format(time.RFC3339Nano),
		"value": model.CanonicalFloat(s.Value),
	})
	return model.MapResult{QuantitySamples: []model.QuantitySample{q}}, nil
}

// DataTypes implements connector.DataTypes: every quantity type the model
// declares a storage unit for.
func (c *Connector) DataTypes() []string {
	units := model.StorageUnits()
	out := make([]string, 0, len(units)+1)
	for t := range units {
		out = append(out, t)
	}
	sort.Strings(out)
	return append([]string{connector.KindSample}, out...)
}
