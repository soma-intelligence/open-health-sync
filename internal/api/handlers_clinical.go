// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/fhir"
)

// The resources of a user's chart (docs/specs/health-records.md), served as
// FHIR on their own and after the lists they complete: $everything and the
// DiagnosticReport search.

// chartQuery is one page of the resources of a chart.
type chartQuery struct {
	after int64
	limit int
}

// chartCursorPrefix starts the cursor of a page of a chart. Every other cursor
// is base64url, which holds no ".".
const chartCursorPrefix = "chart."

// chartCursor reads the page q asks for. in says that its cursor is one of a
// chart: the list the chart follows is over.
func chartCursor(q read.Query) (cq chartQuery, in bool, err error) {
	cq.limit = q.Limit
	if cq.limit == 0 {
		cq.limit = read.DefaultLimit
	}
	rest, in := strings.CutPrefix(q.Cursor, chartCursorPrefix)
	if !in {
		return cq, false, nil
	}
	cq.after, err = strconv.ParseInt(rest, 10, 64)
	if err != nil || cq.after < 0 {
		return cq, true, read.ErrInvalidCursor
	}
	q.Cursor = ""
	return cq, true, q.Check()
}

// chartPage reads one page of the chart, ready to serve, and the cursor of the
// next one. A page the list before the chart has filled (limit 0) only says
// whether the chart has a page of its own.
func (s *server) chartPage(r *http.Request, tenantID, user uuid.UUID, q chartQuery, f read.ClinicalFilter) ([]fhir.ClinicalResource, string, error) {
	recs, more, err := read.ClinicalRecords(r.Context(), s.d.Pool, tenantID, user, f, q.after, q.limit)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if more {
		if len(recs) > 0 {
			q.after = recs[len(recs)-1].ID
		}
		next = chartCursorPrefix + strconv.FormatInt(q.after, 10)
	}
	out, err := s.clinicalResources(r, tenantID, user, recs)
	return out, next, err
}

// clinicalResources maps stored resources to what is served: the references
// they make are looked up together.
func (s *server) clinicalResources(r *http.Request, tenantID, user uuid.UUID, recs []read.ClinicalRecord) ([]fhir.ClinicalResource, error) {
	refs, err := fhir.ClinicalRefs(recs)
	if err != nil {
		return nil, err
	}
	held, err := read.ResolveRefs(r.Context(), s.d.Pool, tenantID, user, refs)
	if err != nil {
		return nil, err
	}
	return fhir.FromClinicalRecords(user, recs, held)
}

// inWindow keeps the resources of [q.Start, q.End): an event (a report, a
// vaccination, a procedure) by its time, one without a time only when no window
// is asked for. A state (a condition, an allergy, a medication) has no time to
// compare and is always kept. nil when there is no window.
func inWindow(q read.Query) func(read.ClinicalRecord) bool {
	if q.Start.IsZero() && q.End.IsZero() {
		return nil
	}
	return func(rec read.ClinicalRecord) bool {
		if !fhir.HasClinicalTime(rec.ResourceType) {
			return true
		}
		at, ok := fhir.ClinicalTime(rec)
		return ok && !at.Before(q.Start) && (q.End.IsZero() || at.Before(q.End))
	}
}

// fhirClinical serves the resources of one type of the user's chart as a
// searchset Bundle, in the order they were first stored.
func (s *server) fhirClinical(resourceType string) http.HandlerFunc {
	params := []string{"limit", "cursor"}
	if fhir.HasClinicalTime(resourceType) {
		params = []string{"start", "end", "limit", "cursor"}
	}
	return func(w http.ResponseWriter, r *http.Request) {
		p, user, ok := pathUser(w, r)
		if !ok {
			return
		}
		qs := r.URL.Query()
		for name := range qs {
			switch {
			case slices.Contains(params, name):
			case name == "_format" && slices.Contains([]string{"json", "application/json", fhirJSON}, qs.Get(name)):
			case fhirHints[name] != "" && slices.Contains(params, "start"), name == "_count":
				badRequest(w, "search parameter "+name+" is not supported: "+fhirHints[name])
				return
			default:
				badRequest(w, "search parameter "+name+" is not supported: use "+strings.Join(params, ", "))
				return
			}
		}
		q, err := parseReadQuery(r)
		if err != nil {
			badRequest(w, err.Error())
			return
		}
		cq, inChart, err := chartCursor(q)
		if err == nil && !inChart {
			if q.Cursor != "" {
				err = read.ErrInvalidCursor
			} else {
				err = q.Check()
			}
		}
		if err != nil {
			readError(w, r, err, "user")
			return
		}
		chart, next, err := s.chartPage(r, p.TenantID, user, cq, read.ClinicalFilter{Types: []string{resourceType}, Keep: inWindow(q)})
		if err != nil {
			readError(w, r, err, "user")
			return
		}
		self, nextURL := s.pageLinks(r, next)
		writeFHIR(w, fhir.ClinicalSet(s.fhirBase(r, user), self, nextURL, chart))
	}
}

// fhirClinicalByID reads one resource of the user's chart by the id the Bundle
// gave it.
func (s *server) fhirClinicalByID(resourceType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, user, ok := pathUser(w, r)
		if !ok {
			return
		}
		s.serveClinical(w, r, p.TenantID, user, resourceType, r.PathValue("resource_id"))
	}
}

func (s *server) serveClinical(w http.ResponseWriter, r *http.Request, tenantID, user uuid.UUID, resourceType, id string) {
	row, ok := fhir.ParseClinicalID(id)
	if !ok {
		notFound(w, "resource")
		return
	}
	rec, err := read.ClinicalRecordByID(r.Context(), s.d.Pool, tenantID, user, resourceType, row)
	if err != nil {
		readError(w, r, err, "resource")
		return
	}
	out, err := s.clinicalResources(r, tenantID, user, []read.ClinicalRecord{rec})
	if err != nil {
		readError(w, r, err, "resource")
		return
	}
	writeFHIR(w, out[0])
}
