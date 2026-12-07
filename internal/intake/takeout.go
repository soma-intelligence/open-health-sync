// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/connectors/fileimport"
)

// fitTypes maps a Google Fit data type to the quantity types of its values,
// in the order of fitValue, with the unit Google Fit writes.
var fitTypes = map[string][]struct{ typ, unit string }{
	"com.google.heart_rate.bpm":         {{"heart_rate", "bpm"}},
	"com.google.step_count.delta":       {{"step_count", "count"}},
	"com.google.distance.delta":         {{"distance_walking_running", "m"}},
	"com.google.calories.expended":      {{"total_energy_burned", "kcal"}},
	"com.google.weight":                 {{"body_mass", "kg"}},
	"com.google.height":                 {{"height", "m"}},
	"com.google.body.fat.percentage":    {{"body_fat_percentage", "percent"}},
	"com.google.oxygen_saturation":      {{"oxygen_saturation", "percent"}},
	"com.google.blood_glucose":          {{"blood_glucose", "mmol/L"}},
	"com.google.body.temperature":       {{"body_temperature", "celsius"}},
	"com.google.respiratory_rate":       {{"respiratory_rate", "bpm"}},
	"com.google.blood_pressure":         {{"blood_pressure_systolic", "mmHg"}, {"blood_pressure_diastolic", "mmHg"}},
	"com.google.heart_rate.variability": {{"hrv_rmssd", "ms"}},
}

// fitPoint reads one Google Fit data point:
// {"dataTypeName":..., "startTimeNanos":..., "endTimeNanos":..., "fitValue":[{"value":{"fpVal":72}}]}.
func (r *reader) fitPoint(raw json.RawMessage) error {
	var p struct {
		DataTypeName string      `json:"dataTypeName"`
		Start        json.Number `json:"startTimeNanos"`
		End          json.Number `json:"endTimeNanos"`
		FitValue     []struct {
			Value struct {
				FP  *float64 `json:"fpVal"`
				Int *int64   `json:"intVal"`
			} `json:"value"`
		} `json:"fitValue"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		r.stats.invalid("google_fit")
		return nil
	}
	types, ok := fitTypes[p.DataTypeName]
	if !ok {
		r.stats.skip("google_fit:" + safeTypeName(p.DataTypeName))
		return nil
	}
	start, err1 := p.Start.Int64()
	end, err2 := p.End.Int64()
	if err1 != nil || err2 != nil || start <= 0 {
		r.stats.invalid(types[0].typ)
		return nil
	}
	for i, t := range types {
		if i >= len(p.FitValue) {
			break
		}
		var v float64
		switch fv := p.FitValue[i].Value; {
		case fv.FP != nil:
			v = *fv.FP
		case fv.Int != nil:
			v = float64(*fv.Int)
		default:
			r.stats.invalid(t.typ)
			continue
		}
		if err := r.sample(fileimport.Sample{Type: t.typ, Start: time.Unix(0, start).UTC(),
			End: time.Unix(0, max(end, start)).UTC(), Value: v, Unit: t.unit, Source: sourceOf(FormatGoogleTakeout)}); err != nil {
			return err
		}
	}
	return nil
}

// takeout reads the Fit folder of a Google Takeout archive: the data points
// of Fit/All Data, else the intervals of Fit/Daily activity metrics, and the
// workouts of Fit/Activities. Of the files of one data type in All Data,
// the merged stream Google derives is read when there is one, the raw
// streams it merges otherwise, so a step is never counted twice.
func (r *reader) takeout(zr *zip.Reader) error {
	allData := map[string][]*zip.File{} // by data type
	var daily, activities []*zip.File
	for _, f := range zr.File {
		low := strings.ToLower(f.Name)
		dir := path.Base(path.Dir(low))
		switch {
		case dir == "all data" && strings.HasSuffix(low, ".json"):
			t := fitTypeOfFile(path.Base(f.Name))
			if t == "" {
				r.stats.skip("google_fit_file")
				continue
			}
			allData[t] = append(allData[t], f)
		case dir == "daily activity metrics" && strings.HasSuffix(low, ".csv"):
			daily = append(daily, f)
		case dir == "activities" && (strings.HasSuffix(low, ".tcx") || strings.HasSuffix(low, ".gpx")):
			activities = append(activities, f)
		}
	}
	var done int64
	step := func(f *zip.File) {
		done += int64(f.CompressedSize64)
		r.progress(done)
	}
	for _, t := range sortedKeys(allData) {
		files := allData[t]
		var merged []*zip.File
		for _, f := range files {
			if strings.Contains(strings.ToLower(f.Name), "merge") {
				merged = append(merged, f)
			}
		}
		if len(merged) > 0 {
			files = merged
		}
		for _, f := range files {
			if err := r.check(); err != nil {
				return err
			}
			data, err := r.readEntry(f)
			if err != nil {
				return err
			}
			if err := eachElement(data, func(raw json.RawMessage) error { return r.fitPoint(raw) }); err != nil {
				if CodeOf(err) == "" {
					return err
				}
				r.stats.invalid("google_fit_file")
			}
			step(f)
		}
	}
	if len(allData) == 0 {
		for _, f := range daily {
			if err := r.check(); err != nil {
				return err
			}
			if err := r.takeoutDaily(f); err != nil {
				return err
			}
			step(f)
		}
	}
	for _, f := range activities {
		if err := r.check(); err != nil {
			return err
		}
		data, err := r.readEntry(f)
		if err != nil {
			return err
		}
		if err := r.activity(strings.TrimPrefix(strings.ToLower(path.Ext(f.Name)), "."), data, "google_fit"); err != nil {
			return err
		}
		step(f)
	}
	return nil
}

// fitTypeOfFile finds the Google Fit data type a file of All Data holds
// from its name ("derived_com.google.step_count.delta_com.google.android.gms_merge_step_deltas.json").
func fitTypeOfFile(name string) string {
	best := ""
	for t := range fitTypes {
		if strings.Contains(name, t+"_") || strings.Contains(name, t+".json") {
			if len(t) > len(best) {
				best = t
			}
		}
	}
	return best
}

// takeoutDaily reads one day of Fit/Daily activity metrics (named
// YYYY-MM-DD.csv): one row per interval, times of day with their offset.
func (r *reader) takeoutDaily(f *zip.File) error {
	day, err := time.Parse(time.DateOnly, strings.TrimSuffix(path.Base(f.Name), path.Ext(f.Name)))
	if err != nil {
		r.stats.skip("google_fit_daily_summary")
		return nil
	}
	data, err := r.readEntry(f)
	if err != nil {
		return err
	}
	cr := csv.NewReader(bytes.NewReader(trimBOM(data)))
	cr.FieldsPerRecord = -1
	head, err := cr.Read()
	if err != nil {
		r.stats.invalid("google_fit_daily")
		return nil
	}
	col := map[string]int{}
	for i, h := range head {
		col[strings.ToLower(strings.TrimSpace(h))] = i
	}
	cols := []struct{ name, typ, unit string }{
		{"step count", "step_count", "count"},
		{"distance (m)", "distance_walking_running", "m"},
		{"calories (kcal)", "total_energy_burned", "kcal"},
		{"average heart rate (bpm)", "heart_rate", "bpm"},
	}
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			r.stats.invalid("google_fit_daily")
			continue
		}
		at := func(name string) string {
			if i, ok := col[name]; ok && i < len(rec) {
				return strings.TrimSpace(rec[i])
			}
			return ""
		}
		start, ok1 := clockOn(day, at("start time"))
		end, ok2 := clockOn(day, at("end time"))
		if !ok1 || !ok2 {
			r.stats.invalid("google_fit_daily")
			continue
		}
		for _, c := range cols {
			s := at(c.name)
			if s == "" {
				continue
			}
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				r.stats.invalid(c.typ)
				continue
			}
			if err := r.sample(fileimport.Sample{Type: c.typ, Start: start, End: end, Value: v, Unit: c.unit,
				Source: sourceOf(FormatGoogleTakeout)}); err != nil {
				return err
			}
		}
	}
}

// clockOn reads a time of day with its offset ("08:15:00.000+01:00") on day.
func clockOn(day time.Time, s string) (time.Time, bool) {
	t, err := time.Parse(time.DateOnly+"T15:04:05.000Z07:00", day.Format(time.DateOnly)+"T"+s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}
