// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/connectors/fileimport"
)

// listKeys are the keys under which a JSON object holds its list of points:
// this server's sample pages, Open mHealth collections, a Google Fit file.
var listKeys = map[string]bool{"data": true, "data_points": true, "dataPoints": true, "Data Points": true}

// eachElement calls fn with each element of a JSON document: the elements
// of a top-level array, of an array under one of listKeys, or the
// top-level object itself. NDJSON (one object per line) is read too. The
// elements are decoded one at a time.
func eachElement(data []byte, fn func(json.RawMessage) error) error {
	dec := json.NewDecoder(bytes.NewReader(trimBOM(data)))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return codeErr(CodeUnreadable, err)
	}
	switch tok {
	case json.Delim('['):
		return eachInArray(dec, fn)
	case json.Delim('{'):
	default:
		return newErr(CodeFormatMismatch)
	}
	// An object: stream it key by key, so a large list is never whole.
	obj := map[string]json.RawMessage{}
	listed := false
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return codeErr(CodeUnreadable, err)
		}
		key, _ := kt.(string)
		if listKeys[key] && !listed {
			t, err := dec.Token()
			if err != nil {
				return codeErr(CodeUnreadable, err)
			}
			if t == json.Delim('[') {
				listed = true
				if err := eachInArray(dec, fn); err != nil {
					return err
				}
				continue
			}
			return newErr(CodeFormatMismatch)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return codeErr(CodeUnreadable, err)
		}
		if !listed {
			obj[key] = v
		}
	}
	if _, err := dec.Token(); err != nil {
		return codeErr(CodeUnreadable, err)
	}
	if listed {
		return nil
	}
	whole, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	if err := fn(whole); err != nil {
		return err
	}
	// More top-level objects: NDJSON.
	for {
		var v json.RawMessage
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return codeErr(CodeUnreadable, err)
		}
		if err := fn(v); err != nil {
			return err
		}
	}
}

func eachInArray(dec *json.Decoder, fn func(json.RawMessage) error) error {
	for dec.More() {
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return codeErr(CodeUnreadable, err)
		}
		if err := fn(v); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return codeErr(CodeUnreadable, err)
	}
	return nil
}

// json reads a JSON file: Open mHealth data points, this server's samples
// (GET /v1/users/{id}/samples), or Google Fit data points, in any mix.
func (r *reader) json(data []byte) error {
	return eachElement(data, func(raw json.RawMessage) error {
		if err := r.check(); err != nil {
			return err
		}
		return r.jsonElement(raw, sourceOf(FormatJSON))
	})
}

func (r *reader) jsonElement(raw json.RawMessage, source string) error {
	var probe struct {
		Header       json.RawMessage `json:"header"`
		Body         json.RawMessage `json:"body"`
		Type         string          `json:"type"`
		StartDate    string          `json:"start_date"`
		DataTypeName string          `json:"dataTypeName"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		r.stats.invalid("json")
		return nil
	}
	switch {
	case probe.Header != nil && probe.Body != nil:
		return r.omh(probe.Header, probe.Body)
	case probe.Type != "" && probe.StartDate != "":
		return r.ownSample(raw, source)
	case probe.DataTypeName != "":
		return r.fitPoint(raw)
	}
	r.stats.invalid("json")
	return nil
}

// ownSample reads one sample as this server serves it.
func (r *reader) ownSample(raw json.RawMessage, source string) error {
	var s struct {
		Type        string   `json:"type"`
		Value       *float64 `json:"value"`
		Unit        *string  `json:"unit"`
		StartDate   string   `json:"start_date"`
		EndDate     *string  `json:"end_date"`
		SourceSlug  string   `json:"source_slug"`
		DeviceModel *string  `json:"device_model"`
	}
	if err := json.Unmarshal(raw, &s); err != nil || s.Value == nil {
		r.stats.invalid("json")
		return nil
	}
	typ := quantityType(s.Type)
	start, ok := parseTime(s.StartDate)
	if !ok {
		r.stats.invalid(typ)
		return nil
	}
	end := start
	if s.EndDate != nil && *s.EndDate != "" {
		if end, ok = parseTime(*s.EndDate); !ok {
			r.stats.invalid(typ)
			return nil
		}
	}
	out := fileimport.Sample{Type: typ, Start: start, End: end, Value: *s.Value, Source: source}
	if s.Unit != nil {
		out.Unit = unitOf(*s.Unit)
	}
	if s.SourceSlug != "" {
		out.Source = s.SourceSlug
	}
	if s.DeviceModel != nil {
		out.Device = *s.DeviceModel
	}
	return r.sample(out)
}

// omhValue is an Open mHealth unit-value.
type omhValue struct {
	Value *float64 `json:"value"`
	Unit  string   `json:"unit"`
}

// UnmarshalJSON takes a bare number too (step-count 1.0 writes one).
func (v *omhValue) UnmarshalJSON(b []byte) error {
	var n float64
	if err := json.Unmarshal(b, &n); err == nil {
		v.Value = &n
		return nil
	}
	type plain omhValue
	return json.Unmarshal(b, (*plain)(v))
}

// omhSchemas maps an Open mHealth schema name to the body fields it carries
// and their quantity types.
var omhSchemas = map[string][]struct{ field, typ, unit string }{
	"heart-rate":          {{"heart_rate", "heart_rate", ""}},
	"step-count":          {{"step_count", "step_count", "count"}},
	"body-weight":         {{"body_weight", "body_mass", ""}},
	"body-height":         {{"body_height", "height", ""}},
	"blood-glucose":       {{"blood_glucose", "blood_glucose", ""}},
	"oxygen-saturation":   {{"oxygen_saturation", "oxygen_saturation", ""}},
	"body-temperature":    {{"body_temperature", "body_temperature", ""}},
	"respiratory-rate":    {{"respiratory_rate", "respiratory_rate", ""}},
	"calories-burned":     {{"kcal_burned", "active_energy_burned", ""}},
	"body-fat-percentage": {{"body_fat_percentage", "body_fat_percentage", ""}},
	"body-mass-index":     {{"body_mass_index", "body_mass_index", ""}},
	"blood-pressure": {
		{"systolic_blood_pressure", "blood_pressure_systolic", ""},
		{"diastolic_blood_pressure", "blood_pressure_diastolic", ""},
	},
}

// omh reads one Open mHealth data point.
func (r *reader) omh(header, body json.RawMessage) error {
	var h struct {
		SchemaID struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"schema_id"`
		Source struct {
			Name string `json:"source_name"`
		} `json:"acquisition_provenance"`
	}
	if err := json.Unmarshal(header, &h); err != nil {
		r.stats.invalid("omh")
		return nil
	}
	fields, ok := omhSchemas[h.SchemaID.Name]
	if !ok {
		r.stats.skip("omh:" + safeTypeName(h.SchemaID.Name))
		return nil
	}
	var b map[string]json.RawMessage
	if err := json.Unmarshal(body, &b); err != nil {
		r.stats.invalid(fields[0].typ)
		return nil
	}
	start, end, ok := omhTime(b["effective_time_frame"])
	if !ok {
		r.stats.invalid(fields[0].typ)
		return nil
	}
	source := "open_mhealth"
	if h.Source.Name != "" {
		source = h.Source.Name
	}
	for _, f := range fields {
		raw, ok := b[f.field]
		if !ok {
			continue
		}
		var v omhValue
		if err := json.Unmarshal(raw, &v); err != nil || v.Value == nil {
			r.stats.invalid(f.typ)
			continue
		}
		unit := v.Unit
		if unit == "" {
			unit = f.unit
		}
		if err := r.sample(fileimport.Sample{Type: f.typ, Start: start, End: end, Value: *v.Value,
			Unit: unitOf(unit), Source: source}); err != nil {
			return err
		}
	}
	return nil
}

// omhTime reads an effective_time_frame: a date_time, or a time_interval
// with a start and an end.
func omhTime(raw json.RawMessage) (time.Time, time.Time, bool) {
	var tf struct {
		DateTime     string `json:"date_time"`
		TimeInterval *struct {
			Start string `json:"start_date_time"`
			End   string `json:"end_date_time"`
		} `json:"time_interval"`
	}
	if raw == nil || json.Unmarshal(raw, &tf) != nil {
		return time.Time{}, time.Time{}, false
	}
	if tf.DateTime != "" {
		t, ok := parseTime(tf.DateTime)
		return t, t, ok
	}
	if tf.TimeInterval != nil {
		s, ok1 := parseTime(tf.TimeInterval.Start)
		e, ok2 := parseTime(tf.TimeInterval.End)
		return s, e, ok1 && ok2
	}
	return time.Time{}, time.Time{}, false
}

// safeTypeName keeps a type name from a file usable as a count key: short,
// letters, digits and a few separators.
func safeTypeName(s string) string {
	var b strings.Builder
	for _, c := range s {
		if b.Len() >= 64 {
			break
		}
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-', c == '.', c == ':':
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}
