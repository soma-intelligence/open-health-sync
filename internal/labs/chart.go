// SPDX-License-Identifier: AGPL-3.0-only

package labs

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Lab results read from a health system (docs/specs/health-records.md).
//
// An upload that breaks a rule is refused, and the app that sent it corrects
// it (Decode). Nobody corrects a chart: what a health system returns is read
// as far as it goes. A result with a value this model has no slot for keeps it
// as text, a panel gives one result per component, and only a result without a
// time or without any code is left out.

// ChartReport reads the results of one DiagnosticReport of provider: results
// are the Observations it names, each FHIR JSON. It returns one observation
// per result, all with the report's id, and how many it left out.
func ChartReport(user, provider string, report json.RawMessage, results []json.RawMessage) ([]model.Observation, int, error) {
	dr, err := parseResource(report)
	if err != nil || dr.ResourceType != "DiagnosticReport" || dr.ID == "" {
		return nil, 0, invalid("the report is not a DiagnosticReport with an id")
	}
	p := &pool{byRef: map[string]*fResource{}}
	rep := Report{ID: provider + ":" + dr.ID, Status: reportStatus[dr.Status]}
	if rep.Status == "" {
		rep.Status = StatusPreliminary
	}
	if dr.Code != nil {
		rep.LOINC, rep.Code, rep.System, rep.Display = chartCode(dr.Code)
	}
	rep.CollectedAt, _ = chartTime(dr)
	rep.IssuedAt = lenientTime(dr.Issued)
	rep.Performer = p.name(dr, dr.Performer)
	left := 0
	for _, raw := range results {
		rs, n, err := chartResults(p, raw, &rep)
		if err != nil {
			return nil, 0, err
		}
		rep.Results = append(rep.Results, rs...)
		left += n
	}
	return observations(user, provider, []Report{rep}), left, nil
}

// ChartResult reads one laboratory Observation of provider that was read
// without its report. Its observations keep the report a stored copy names
// (model.Observation.KeepReport).
func ChartResult(user, provider string, result json.RawMessage) ([]model.Observation, int, error) {
	p := &pool{byRef: map[string]*fResource{}}
	rs, left, err := chartResults(p, result, nil)
	if err != nil {
		return nil, 0, err
	}
	obs := observations(user, provider, []Report{{Results: rs}})
	for i := range obs {
		obs[i].KeepReport = true
	}
	return obs, left, nil
}

// IsLabObservation says whether an Observation is a laboratory one, and
// whether it names a category at all.
func IsLabObservation(raw json.RawMessage) (lab, categorized bool) {
	o, err := parseResource(raw)
	if err != nil {
		return false, false
	}
	return hasCategory(o.Category, func(c fCoding) bool { return c.Code == "laboratory" })
}

// IsLabReport says whether a DiagnosticReport is the report of laboratory
// results: it says so, or it names no category and has results.
func IsLabReport(raw json.RawMessage) bool {
	dr, err := parseResource(raw)
	if err != nil {
		return false
	}
	lab, categorized := hasCategory(dr.Category, func(c fCoding) bool {
		if c.Code == "laboratory" || strings.EqualFold(c.Code, "lab") {
			return true
		}
		return c.System == SystemDiagService && isLabSection(c.Code)
	})
	return lab || (!categorized && len(dr.Result) > 0)
}

func isLabSection(code string) bool {
	for _, s := range labSections {
		if s == code {
			return true
		}
	}
	return false
}

func hasCategory(raw json.RawMessage, match func(fCoding) bool) (found, any bool) {
	cs, err := categories(raw)
	if err != nil {
		return false, false
	}
	for _, c := range cs {
		for _, cd := range c.Coding {
			any = true
			found = found || match(cd)
		}
	}
	return found, any
}

// chartResults reads one Observation: one result, or one per component. The
// report, when there is one, gives what the Observation leaves out.
func chartResults(p *pool, raw json.RawMessage, rep *Report) (out []Result, left int, err error) {
	o, err := parseResource(raw)
	if err != nil || o.ResourceType != "Observation" || o.ID == "" {
		return nil, 0, invalid("the result is not an Observation with an id")
	}
	base := Result{Status: chartStatus(o.Status), IssuedAt: lenientTime(o.Issued), Performer: p.name(o, o.Performer)}
	base.CollectedAt, base.CollectedEnd = chartTime(o)
	var meta struct {
		LastUpdated string `json:"lastUpdated"`
	}
	if v := o.raw["meta"]; v != nil && json.Unmarshal(v, &meta) == nil {
		base.modified = lenientTime(meta.LastUpdated)
	}
	if rep != nil {
		if base.CollectedAt == nil {
			base.CollectedAt = rep.CollectedAt
		}
		if base.IssuedAt == nil {
			base.IssuedAt = rep.IssuedAt
		}
		if base.Performer == "" {
			base.Performer = rep.Performer
		}
	}
	if base.CollectedAt == nil && base.IssuedAt != nil {
		at := *base.IssuedAt
		base.CollectedAt, base.IssuedAsCollected = &at, true
	}
	if base.CollectedAt == nil {
		return nil, 1, nil
	}
	read := func(id string, part *fResource) {
		r := base
		r.ID = id
		if part.Code != nil {
			r.LOINC, r.Code, r.System, r.Display = chartCode(part.Code)
		}
		if r.LOINC == "" && r.Code == "" {
			// A test the laboratory only names: its name is its code.
			r.Code = r.Display
		}
		if r.Code == "" && r.LOINC == "" {
			left++
			return
		}
		chartValue(&r, part)
		p.details(&r, part)
		if !r.hasValue() && r.Absent == "" && r.Status != StatusCancelled {
			r.Absent = "unknown"
		}
		out = append(out, r)
	}
	var parts []json.RawMessage
	if len(o.Component) > 0 {
		_ = json.Unmarshal(o.Component, &parts)
	}
	if len(parts) == 0 || hasValue(o) {
		// A grouping Observation has no value of its own: its members are
		// results of their own.
		if len(o.HasMember) > 0 && !hasValue(o) {
			return nil, 0, nil
		}
		read(o.ID, o)
	}
	for i, raw := range parts {
		part, err := parseResource(raw)
		if err != nil {
			left++
			continue
		}
		// "_" is in no FHIR id: the result goes with the Observation when the
		// health system deletes it.
		read(o.ID+"_"+strconv.Itoa(i+1), part)
	}
	return out, left, nil
}

func (r Result) hasValue() bool { return r.Value != nil || r.ValueString != "" || r.ValueCode != "" }

// chartStatus maps an Observation status to a result's. A status that does
// not say the result is final is preliminary.
func chartStatus(s string) string {
	switch s {
	case StatusFinal, StatusAmended, StatusCorrected, StatusCancelled:
		return s
	}
	return StatusPreliminary
}

// chartCode is codeOf with the spellings of the LOINC system servers use, and
// a LOINC code that is none taken as the source's own.
func chartCode(c *fConcept) (loinc, code, system, display string) {
	n := fConcept{Text: c.Text, Coding: make([]fCoding, len(c.Coding))}
	for i, cd := range c.Coding {
		if s := strings.TrimSuffix(cd.System, "/"); s == SystemLOINC || s == "https://loinc.org" {
			cd.System = SystemLOINC
			if !loincCode.MatchString(cd.Code) {
				cd.System = s + "#invalid"
			}
		}
		n.Coding[i] = cd
	}
	return codeOf(&n)
}

// chartValue reads value[x] into r: a number, a code with its text, or text.
func chartValue(r *Result, o *fResource) {
	switch {
	case o.ValueQuantity != nil && o.ValueQuantity.Value != nil:
		q := o.ValueQuantity
		v := *q.Value
		r.Value, r.Comparator, r.Unit = &v, q.Comparator, unitOf(q)
	case o.ValueString != nil:
		r.ValueString = *o.ValueString
	case o.ValueCodeable != nil:
		c := o.ValueCodeable
		r.ValueString = c.Text
		for _, cd := range c.Coding {
			if cd.Code != "" {
				r.ValueCode, r.ValueSystem = cd.Code, cd.System
				if r.ValueString == "" {
					r.ValueString = cd.Display
				}
				break
			}
		}
	case o.ValueBoolean != nil:
		r.ValueString = strconv.FormatBool(*o.ValueBoolean)
	case o.ValueInteger != nil:
		v := float64(*o.ValueInteger)
		r.Value = &v
	default:
		r.ValueString = textValue(o.raw)
		if r.ValueString == "" && (o.raw["valueSampledData"] != nil || o.raw["valueAttachment"] != nil) {
			r.Absent = "unsupported"
		}
	}
}

// textValue renders the value[x] forms a result has no slot for: a ratio
// ("1:160"), a range ("5-10 {cells}/[HPF]"), a time.
func textValue(raw map[string]json.RawMessage) string {
	quantity := func(q *fQuantity) string {
		if q == nil || q.Value == nil {
			return ""
		}
		return q.Comparator + strconv.FormatFloat(*q.Value, 'f', -1, 64)
	}
	var ratio struct {
		Numerator   *fQuantity `json:"numerator"`
		Denominator *fQuantity `json:"denominator"`
	}
	if v := raw["valueRatio"]; v != nil && json.Unmarshal(v, &ratio) == nil {
		if n, d := quantity(ratio.Numerator), quantity(ratio.Denominator); n != "" && d != "" {
			return n + ":" + d
		}
	}
	var rng fRange
	if v := raw["valueRange"]; v != nil && json.Unmarshal(v, &rng) == nil {
		lo, hi := quantity(rng.Low), quantity(rng.High)
		unit := ""
		for _, q := range []*fQuantity{rng.High, rng.Low} {
			if q != nil && unit == "" {
				unit = unitOf(q)
			}
		}
		switch {
		case lo != "" && hi != "":
			return strings.TrimSpace(lo + "-" + hi + " " + unit)
		case lo != "":
			return strings.TrimSpace(">=" + lo + " " + unit)
		case hi != "":
			return strings.TrimSpace("<=" + hi + " " + unit)
		}
	}
	for _, k := range []string{"valueDateTime", "valueTime"} {
		var s string
		if v := raw[k]; v != nil && json.Unmarshal(v, &s) == nil && s != "" {
			return s
		}
	}
	var period fPeriod
	if v := raw["valuePeriod"]; v != nil && json.Unmarshal(v, &period) == nil && period.Start+period.End != "" {
		return fmt.Sprintf("%s/%s", period.Start, period.End)
	}
	return ""
}

// chartTime is effective[x] of a resource, nil when it has none that reads.
func chartTime(r *fResource) (at, end *time.Time) {
	switch {
	case r.EffectiveDateTime != "":
		return lenientTime(r.EffectiveDateTime), nil
	case r.EffectiveInstant != "":
		return lenientTime(r.EffectiveInstant), nil
	case r.EffectivePeriod != nil:
		at, end = lenientTime(r.EffectivePeriod.Start), lenientTime(r.EffectivePeriod.End)
		if at == nil {
			return end, nil
		}
		if end != nil && !end.After(*at) {
			end = nil
		}
		return at, end
	}
	return nil, nil
}

// lenientTime is fhirTime for a source nobody corrects: a time without its
// zone is read in UTC, and one that does not read or is out of range is none.
func lenientTime(s string) *time.Time {
	t, err := fhirTime("", s)
	if err != nil {
		u, perr := time.Parse("2006-01-02T15:04:05", s)
		if perr != nil {
			return nil
		}
		t = &u
	}
	if t == nil || t.Before(minTime) || !t.Before(maxTime) {
		return nil
	}
	u := t.UTC().Truncate(time.Microsecond)
	return &u
}
