// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"bytes"
	"encoding/csv"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/connectors/fileimport"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// typeAliases are the everyday names a CSV or JSON file may give a
// quantity type.
var typeAliases = map[string]string{
	"hr": "heart_rate", "heartrate": "heart_rate", "pulse": "heart_rate",
	"steps": "step_count", "step": "step_count",
	"weight": "body_mass", "body_weight": "body_mass",
	"spo2": "oxygen_saturation", "glucose": "blood_glucose",
	"systolic": "blood_pressure_systolic", "diastolic": "blood_pressure_diastolic",
	"temperature": "body_temperature", "distance": "distance_walking_running",
	"calories": "active_energy_burned", "active_calories": "active_energy_burned",
	"resting_hr": "resting_heart_rate", "hrv": "hrv_sdnn", "rmssd": "hrv_rmssd",
	"bmi": "body_mass_index", "body_fat": "body_fat_percentage",
}

// quantityType resolves a type name to the canonical vocabulary.
func quantityType(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer("-", "_", " ", "_").Replace(s)
	if t, ok := typeAliases[s]; ok {
		return t
	}
	return model.CanonicalQuantityType(s)
}

// unitAliases are unit spellings of these files the model does not know.
var unitAliases = map[string]string{
	"breaths/min": "bpm", "beats/min": "bpm", "kg/m^2": "kg/m2", "kg/m²": "kg/m2",
	"°c": "celsius", "°f": "degf", "mmol/l": "mmol/L",
}

func unitOf(s string) string {
	l := strings.ToLower(strings.TrimSpace(s))
	if u, ok := unitAliases[l]; ok {
		return u
	}
	return strings.TrimSpace(s)
}

// parseTime reads an RFC 3339 time or Unix seconds or milliseconds. A time
// without a zone is refused: its instant is unknown.
func parseTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e12 {
			return time.UnixMilli(n).UTC(), true
		}
		return time.Unix(n, 0).UTC(), true
	}
	return time.Time{}, false
}

// genericCSV reads a CSV file with a header naming timestamp, type, value
// and optionally unit, end_timestamp and source columns, in any order.
func (r *reader) genericCSV(data []byte) error {
	cr := csv.NewReader(bytes.NewReader(trimBOM(data)))
	cr.FieldsPerRecord = -1
	cr.TrimLeadingSpace = true
	cr.ReuseRecord = true
	head, err := cr.Read()
	if err != nil {
		return codeErr(CodeUnreadable, err)
	}
	col := map[string]int{}
	for i, h := range head {
		col[strings.ToLower(strings.TrimSpace(h))] = i
	}
	for _, need := range []string{"timestamp", "type", "value"} {
		if _, ok := col[need]; !ok {
			return codef(CodeFormatMismatch, "no %s column", need)
		}
	}
	get := func(rec []string, name string) string {
		if i, ok := col[name]; ok && i < len(rec) {
			return strings.TrimSpace(rec[i])
		}
		return ""
	}
	for {
		if err := r.check(); err != nil {
			return err
		}
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			var pe *csv.ParseError
			if errors.As(err, &pe) {
				r.stats.invalid("csv")
				continue
			}
			return codeErr(CodeUnreadable, err)
		}
		typ := quantityType(get(rec, "type"))
		start, ok1 := parseTime(get(rec, "timestamp"))
		v, err := strconv.ParseFloat(get(rec, "value"), 64)
		if typ == "" || !ok1 || err != nil {
			r.stats.invalid(nonEmpty(typ, "csv"))
			continue
		}
		end := start
		if e := get(rec, "end_timestamp"); e != "" {
			if end, ok1 = parseTime(e); !ok1 {
				r.stats.invalid(typ)
				continue
			}
		}
		source := sourceOf(FormatCSV)
		if s := get(rec, "source"); s != "" {
			source = s
		}
		if err := r.sample(fileimport.Sample{Type: typ, Start: start, End: end, Value: v,
			Unit: unitOf(get(rec, "unit")), Source: source}); err != nil {
			return err
		}
	}
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
