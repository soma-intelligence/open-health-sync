// SPDX-License-Identifier: AGPL-3.0-only

package smartfhir

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/labs"
)

// A DiagnosticReport names its results by reference, and a raw line is mapped
// on its own. The report of laboratory results is therefore stored with them:
// one line holds a Bundle of type collection, the report first, then each
// result, every resource as the server returned it. A report without
// laboratory results is a line of its own.

// reportHead is what Fetch reads of a DiagnosticReport.
type reportHead struct {
	Result            []reference `json:"result"`
	EffectiveDateTime string      `json:"effectiveDateTime"`
	EffectivePeriod   *struct {
		Start string `json:"start"`
	} `json:"effectivePeriod"`
	Issued string `json:"issued"`
	Meta   meta   `json:"meta"`
}

type reference struct {
	Reference string `json:"reference"`
}

// when is the time a report is filed under: its effective time, else the time
// it was issued.
func (r reportHead) when() (time.Time, bool) {
	start := ""
	if r.EffectivePeriod != nil {
		start = r.EffectivePeriod.Start
	}
	for _, s := range []string{r.EffectiveDateTime, start, r.Issued} {
		if t, ok := parseFHIRTime(s); ok {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// changedIn reports whether the report was issued or changed in [from, to). A
// culture or a genetic test comes back weeks after its sample was taken, which
// is the time it is filed under.
func (r reportHead) changedIn(from, to time.Time) bool {
	for _, s := range []string{r.Issued, r.Meta.LastUpdated} {
		if t, ok := parseFHIRTime(s); ok && !t.Before(from) && t.Before(to) {
			return true
		}
	}
	return false
}

// reports reads the patient's DiagnosticReports. It returns the lines of those
// of the window by UTC day, the older ones, and the Observations of obs that
// no line holds.
//
// A fresh pull asks for every report of the patient, the search US Core
// requires of every server, so the whole history is there from the first day,
// and reads the results of those of the window and of those that changed in it.
// The pull of an older window (a backfill) asks for its own dates, and only
// for the laboratory reports: a report is read with its results by the pull of
// its own window.
func (c *Connector) reports(ctx context.Context, token, patient string, from, to time.Time, fresh bool, obs [][]byte) (byDay map[time.Time][][]byte, older, rest [][]byte, err error) {
	found, err := c.searchReports(ctx, token, patient, from, to, fresh)
	if err != nil {
		return nil, nil, nil, err
	}
	rr := &resultReader{c: c, token: token, byID: make(map[string][]byte, len(obs)), taken: map[string]bool{}}
	for _, o := range obs {
		rr.byID[idOf(o)] = o
	}
	byDay = map[time.Time][][]byte{}
	for _, line := range sortByID(dedupe(found)) {
		var h reportHead
		if json.Unmarshal(line, &h) != nil {
			continue
		}
		at, dated := h.when()
		lab := labs.IsLabReport(line)
		in := dated && !at.Before(from) && at.Before(to)
		if fresh && lab && dated && h.changedIn(from, to) {
			in = true
		}
		if !in || !fresh && !lab {
			if fresh {
				older = append(older, line)
			}
			continue
		}
		if lab {
			results, err := rr.results(ctx, h.Result, 0)
			if err != nil {
				return nil, nil, nil, err
			}
			if len(results) > 0 {
				if line, err = bundleReport(line, results); err != nil {
					return nil, nil, nil, err
				}
			}
		}
		day := at.Truncate(24 * time.Hour)
		byDay[day] = append(byDay[day], line)
	}
	if rr.refused > 0 {
		slog.Warn("smart_fhir: results of a report not read", "provider", Slug, "results", rr.refused)
	}
	for _, o := range obs {
		if !rr.taken[idOf(o)] {
			rest = append(rest, o)
		}
	}
	return byDay, older, rest, nil
}

func (c *Connector) searchReports(ctx context.Context, token, patient string, from, to time.Time, fresh bool) ([][]byte, error) {
	all := url.Values{"patient": {patient}}
	if fresh {
		return c.search(ctx, token, DataTypeDiagnosticReport, all)
	}
	res, err := c.searchStrict(ctx, token, DataTypeDiagnosticReport, url.Values{
		"patient": {patient},
		"date":    {"ge" + from.Format(time.RFC3339), "lt" + to.Format(time.RFC3339)},
	})
	var he *httpError
	if errors.As(err, &he) && he.status == 400 {
		// A server that takes dates with a category only: ask for every
		// report, reports applies the window.
		return c.search(ctx, token, DataTypeDiagnosticReport, all)
	}
	if skip, serr := c.classify(DataTypeDiagnosticReport, err); skip || serr != nil {
		return nil, serr
	}
	return res, nil
}

// resultReader finds the results that reports name: among the Observations of
// the pull, else on the server.
type resultReader struct {
	c       *Connector
	token   string
	byID    map[string][]byte // a nil line was asked for and is not there
	taken   map[string]bool
	reads   int
	refused int
}

// results returns the laboratory Observations refs name, a panel followed by
// its members, each once over all the reports. An Observation filed under
// another category is left to the Observation lines.
func (r *resultReader) results(ctx context.Context, refs []reference, depth int) ([][]byte, error) {
	var out [][]byte
	for _, ref := range refs {
		id, ok := r.c.observationID(ref.Reference)
		if !ok || r.taken[id] {
			continue
		}
		line, err := r.get(ctx, id)
		if err != nil {
			return nil, err
		}
		if line == nil {
			continue
		}
		if lab, categorized := labs.IsLabObservation(line); categorized && !lab {
			continue
		}
		r.taken[id] = true
		out = append(out, line)
		var o struct {
			HasMember []reference `json:"hasMember"`
		}
		if json.Unmarshal(line, &o) != nil || depth == maxPanelDepth {
			continue
		}
		members, err := r.results(ctx, o.HasMember, depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, members...)
	}
	return out, nil
}

func (r *resultReader) get(ctx context.Context, id string) ([]byte, error) {
	if line, ok := r.byID[id]; ok {
		return line, nil
	}
	if r.reads == maxResultReads {
		r.refused++
		return nil, nil
	}
	if r.reads > 0 {
		if err := pause(ctx, r.c.pageDelay); err != nil {
			return nil, err
		}
	}
	r.reads++
	line, err := r.c.read(ctx, r.token, DataTypeObservation, id)
	if err != nil {
		return nil, err
	}
	r.byID[id] = line
	return line, nil
}

// observationID is the id a reference to an Observation of this server names,
// relative ("Observation/x") or absolute.
func (c *Connector) observationID(ref string) (string, bool) {
	ref, _, _ = strings.Cut(strings.TrimPrefix(ref, c.base()+"/"), "/_history/")
	id, ok := strings.CutPrefix(ref, DataTypeObservation+"/")
	return id, ok && fhirID.MatchString(id)
}

// bundleReport is the line of a report stored with its results.
func bundleReport(report []byte, results [][]byte) ([]byte, error) {
	type entry struct {
		Resource json.RawMessage `json:"resource"`
	}
	b := struct {
		ResourceType string  `json:"resourceType"`
		Type         string  `json:"type"`
		Entry        []entry `json:"entry"`
	}{ResourceType: "Bundle", Type: "collection", Entry: []entry{{report}}}
	for _, r := range results {
		b.Entry = append(b.Entry, entry{r})
	}
	return json.Marshal(b)
}
