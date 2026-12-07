// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/connectors/fileimport"
)

// samsungCol is one column of a Samsung Health table and its quantity type.
type samsungCol struct{ col, typ, unit string }

// samsungTables maps a Samsung Health table (the file name up to its
// timestamp) to the columns read from it. Column names are compared on
// their last dotted segment ("com.samsung.health.heart_rate.heart_rate" is
// "heart_rate").
var samsungTables = map[string][]samsungCol{
	"com.samsung.shealth.tracker.heart_rate": {{"heart_rate", "heart_rate", "bpm"}},
	"com.samsung.shealth.tracker.pedometer_step_count": {
		{"count", "step_count", "count"},
		{"distance", "distance_walking_running", "m"},
		{"calorie", "active_energy_burned", "kcal"},
	},
	"com.samsung.shealth.step_daily_trend": {
		{"count", "step_count", "count"},
		{"distance", "distance_walking_running", "m"},
		{"calorie", "active_energy_burned", "kcal"},
	},
	"com.samsung.health.weight": {
		{"weight", "body_mass", "kg"},
		{"body_fat", "body_fat_percentage", "percent"},
		{"height", "height", "cm"},
	},
	"com.samsung.shealth.tracker.oxygen_saturation": {{"spo2", "oxygen_saturation", "percent"}},
	"com.samsung.health.blood_pressure": {
		{"systolic", "blood_pressure_systolic", "mmHg"},
		{"diastolic", "blood_pressure_diastolic", "mmHg"},
	},
	"com.samsung.health.blood_glucose":    {{"glucose", "blood_glucose", "mmol/L"}},
	"com.samsung.health.body_temperature": {{"temperature", "body_temperature", "celsius"}},
	"com.samsung.health.respiratory_rate": {{"average", "respiratory_rate", "bpm"}},
}

const samsungDailyTrend = "com.samsung.shealth.step_daily_trend"
const samsungPedometer = "com.samsung.shealth.tracker.pedometer_step_count"

// samsungTable is the table a file holds: its name without the export
// timestamp and extension.
func samsungTable(name string) string {
	base := strings.TrimSuffix(path.Base(name), path.Ext(name))
	if i := strings.LastIndexByte(base, '.'); i > 0 {
		if _, err := strconv.ParseInt(base[i+1:], 10, 64); err == nil {
			base = base[:i]
		}
	}
	return base
}

// samsung reads a Samsung Health export: one CSV per table, whose first line
// names the table, the second the columns. Times are UTC
// ("2026-01-02 08:00:00.000"). The daily step trend is read only when the
// export has no per-interval pedometer table, so steps are not counted twice.
func (r *reader) samsung(zr *zip.Reader) error {
	hasPedometer := false
	for _, f := range zr.File {
		if samsungTable(f.Name) == samsungPedometer {
			hasPedometer = true
		}
	}
	return r.walk(zr, func(f *zip.File) error {
		if !strings.EqualFold(path.Ext(f.Name), ".csv") {
			return nil
		}
		table := samsungTable(f.Name)
		cols, ok := samsungTables[table]
		if !ok || (table == samsungDailyTrend && hasPedometer) {
			r.stats.skip("samsung:" + safeTypeName(table))
			return nil
		}
		data, err := r.readEntry(f)
		if err != nil {
			return err
		}
		return r.samsungCSV(table, cols, data)
	})
}

func (r *reader) samsungCSV(table string, cols []samsungCol, data []byte) error {
	cr := csv.NewReader(bytes.NewReader(trimBOM(data)))
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	if _, err := cr.Read(); err != nil { // the table line
		r.stats.invalid("samsung:" + safeTypeName(table))
		return nil
	}
	head, err := cr.Read()
	if err != nil {
		r.stats.invalid("samsung:" + safeTypeName(table))
		return nil
	}
	idx := map[string]int{}
	for i, h := range head {
		h = strings.TrimSpace(h)
		if j := strings.LastIndexByte(h, '.'); j >= 0 {
			h = h[j+1:]
		}
		if _, dup := idx[h]; !dup {
			idx[h] = i
		}
	}
	get := func(rec []string, name string) string {
		if i, ok := idx[name]; ok && i < len(rec) {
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
			r.stats.invalid("samsung:" + safeTypeName(table))
			continue
		}
		start, end, ok := samsungTimes(get(rec, "start_time"), get(rec, "end_time"), get(rec, "day_time"))
		if !ok {
			r.stats.invalid(cols[0].typ)
			continue
		}
		for _, c := range cols {
			s := get(rec, c.col)
			if s == "" {
				continue
			}
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				r.stats.invalid(c.typ)
				continue
			}
			if err := r.sample(fileimport.Sample{Type: c.typ, Start: start, End: end, Value: v, Unit: c.unit,
				Source: sourceOf(FormatSamsungHealth)}); err != nil {
				return err
			}
		}
	}
}

const samsungLayout = "2006-01-02 15:04:05.000"

// samsungTimes reads a row's start and end ("2026-01-02 08:00:00.000",
// UTC), or its day_time in Unix milliseconds for a whole day.
func samsungTimes(start, end, day string) (time.Time, time.Time, bool) {
	if start == "" && day != "" {
		ms, err := strconv.ParseInt(day, 10, 64)
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
		s := time.UnixMilli(ms).UTC()
		return s, s.Add(24*time.Hour - time.Second), true
	}
	s, err := time.Parse(samsungLayout, start)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	e := s
	if end != "" {
		if e, err = time.Parse(samsungLayout, end); err != nil {
			return time.Time{}, time.Time{}, false
		}
	}
	return s, e, true
}
