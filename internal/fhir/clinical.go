// SPDX-License-Identifier: AGPL-3.0-only

package fhir

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Health records (docs/specs/health-records.md): the resources of a chart are
// served as the health system wrote them, under this server's ids and
// references.
const (
	// ClinicalIDPrefix starts the id of a resource of a chart; the rest is
	// the stored row id.
	ClinicalIDPrefix = "ehr-"
	// EHRObservationIDPrefix starts the id of the Observation of a health
	// record that is neither a vital sign nor a lab result.
	EHRObservationIDPrefix = "ehrobs-"
)

// ClinicalResource is one resource of a chart ready to serve.
type ClinicalResource struct {
	Type, ID string
	body     map[string]any
}

// Path is the resource's reference on this server: "Condition/ehr-12".
func (c ClinicalResource) Path() string { return c.Type + "/" + c.ID }

// MarshalJSON writes the resource.
func (c ClinicalResource) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(c.body)
	return b.Bytes(), err
}

// ClinicalID is the id of the resource stored with row id id.
func ClinicalID(id int64) string { return ClinicalIDPrefix + strconv.FormatInt(id, 10) }

// ParseClinicalID reverses ClinicalID.
func ParseClinicalID(s string) (int64, bool) {
	rest, ok := strings.CutPrefix(s, ClinicalIDPrefix)
	if !ok {
		return 0, false
	}
	return parseRowID(rest)
}

// ReferenceSystem is the identifier system of a provider's own references: a
// logical reference to a resource this server does not hold carries the
// reference the provider wrote.
func ReferenceSystem(provider string) string { return ProviderSystem + "/" + provider + "/reference" }

// decodeClinical reads the stored resource, its numbers as written.
func decodeClinical(r read.ClinicalRecord) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(r.Resource))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil {
		return nil, fmt.Errorf("fhir: clinical record: %w", err)
	}
	return body, nil
}

// ClinicalRefs lists the references recs make to other resources of their
// provider: what FromClinicalRecords asks its caller to look up.
func ClinicalRefs(recs []read.ClinicalRecord) ([]read.SourceRef, error) {
	seen := map[read.SourceRef]bool{}
	var out []read.SourceRef
	for _, r := range recs {
		body, err := decodeClinical(r)
		if err != nil {
			return nil, err
		}
		eachReference(body, func(ref map[string]any, target string) {
			t, id, ok := relativeRef(target)
			k := read.SourceRef{Provider: r.Provider, Ref: t + "/" + id}
			if ok && !seen[k] && (t == "Observation" || slices.Contains(read.ClinicalTypes, t)) {
				seen[k] = true
				out = append(out, k)
			}
		})
	}
	return out, nil
}

// FromClinicalRecords maps resources of user's chart to what this server
// serves. Each keeps every element the health system wrote, except:
//
//   - id is this server's; the source's is added to identifier;
//   - meta keeps the profiles, security labels and tags, and gets this server's
//     source and lastUpdated;
//   - subject and patient are the user's Patient, without the name or number
//     the source gives them, and a reference to a resource held is that
//     resource. Any other becomes a logical reference: its display and the
//     source's reference as an identifier;
//   - text is left out, in a contained resource too: it is HTML another system
//     wrote, for a reader to show as it is.
func FromClinicalRecords(user uuid.UUID, recs []read.ClinicalRecord, held map[read.SourceRef]read.StoredRef) ([]ClinicalResource, error) {
	out := make([]ClinicalResource, 0, len(recs))
	for _, r := range recs {
		body, err := decodeClinical(r)
		if err != nil {
			return nil, err
		}
		out = append(out, fromClinical(user, r, body, held))
	}
	return out, nil
}

func fromClinical(user uuid.UUID, r read.ClinicalRecord, body map[string]any, held map[read.SourceRef]read.StoredRef) ClinicalResource {
	c := ClinicalResource{Type: r.ResourceType, ID: ClinicalID(r.ID), body: body}
	// The person the resource is about: the user, whose name and number at the
	// source are not served. Another element may name them again (a patient who
	// asked for their own prescription).
	self := map[string]any{"reference": "Patient/" + user.String()}
	patient := ""
	contained, _ := body["contained"].([]any)
	for _, k := range []string{"subject", "patient"} {
		ref, ok := body[k].(map[string]any)
		if !ok {
			continue
		}
		target, _ := ref["reference"].(string)
		if t, id, ok := relativeRef(target); ok {
			patient = t + "/" + id
		}
		if id, ok := strings.CutPrefix(target, "#"); ok {
			contained = slices.DeleteFunc(contained, func(x any) bool {
				m, _ := x.(map[string]any)
				return m["id"] == id
			})
			body["contained"] = contained
			if len(contained) == 0 {
				delete(body, "contained") // FHIR JSON has no empty array
			}
		}
		body[k] = self
	}
	eachReference(body, func(ref map[string]any, target string) {
		if target == self["reference"] {
			return
		}
		t, id, ok := relativeRef(target)
		if ok && t+"/"+id == patient {
			delete(ref, "identifier")
			delete(ref, "display")
			ref["reference"] = self["reference"]
			return
		}
		if s, found := held[read.SourceRef{Provider: r.Provider, Ref: t + "/" + id}]; ok && found {
			switch {
			case s.Lab:
				ref["reference"] = t + "/" + LabIDPrefix + strconv.FormatInt(s.ID, 10)
			case s.EHR:
				ref["reference"] = t + "/" + EHRObservationIDPrefix + strconv.FormatInt(s.ID, 10)
			default:
				ref["reference"] = t + "/" + ClinicalID(s.ID)
			}
			return
		}
		delete(ref, "reference")
		if _, has := ref["type"]; ok && !has {
			ref["type"] = t
		}
		if _, has := ref["identifier"]; !has {
			ref["identifier"] = map[string]any{"system": ReferenceSystem(r.Provider), "value": target}
		}
	})

	delete(body, "text")
	for _, x := range contained {
		if m, ok := x.(map[string]any); ok {
			delete(m, "text")
		}
	}
	// A report's document kept on the source's server: the link is relative to
	// that server, and only it can answer.
	forms, _ := body["presentedForm"].([]any)
	for _, x := range forms {
		if m, ok := x.(map[string]any); ok {
			if u, _ := m["url"].(string); u != "" && !strings.Contains(u, "://") {
				delete(m, "url")
			}
		}
	}

	meta := map[string]any{"source": ProviderSystem + "/" + r.Provider, "lastUpdated": instant(r.UpdatedAt)}
	if old, ok := body["meta"].(map[string]any); ok {
		for _, k := range []string{"profile", "security", "tag"} {
			if v, ok := old[k]; ok {
				meta[k] = v
			}
		}
	}
	body["meta"] = meta
	body["id"] = c.ID
	_, sourceID, _ := strings.Cut(r.ExternalID, "/")
	ids, _ := body["identifier"].([]any)
	body["identifier"] = append(ids, map[string]any{"system": externalIDSystem(r.Provider), "value": sourceID})
	return c
}

// eachReference calls fn with every Reference under v that names a target
// outside its resource; "#id" names a contained one and is left alone.
func eachReference(v any, fn func(ref map[string]any, target string)) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			eachReference(e, fn)
		}
	case map[string]any:
		if target, ok := x["reference"].(string); ok && target != "" && !strings.HasPrefix(target, "#") {
			fn(x, target)
		}
		for _, e := range x {
			eachReference(e, fn)
		}
	}
}

// literalRef is a literal reference, relative or absolute.
var literalRef = regexp.MustCompile(`(?:^|/)([A-Z][A-Za-z]+)/([A-Za-z0-9\-.]{1,64})(?:/_history/[A-Za-z0-9\-.]{1,64})?$`)

// relativeRef is the type and id a reference names.
func relativeRef(ref string) (resourceType, id string, ok bool) {
	m := literalRef.FindStringSubmatch(ref)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// clinicalTimes are the elements that say when the event a resource records
// took place, by type, first found first. A type absent from the map records a
// state (a condition, an allergy, a medication), which has no such time.
var clinicalTimes = map[string][]string{
	"DiagnosticReport": {"effectiveDateTime", "effectivePeriod", "issued"},
	"Immunization":     {"occurrenceDateTime"},
	"Procedure":        {"performedDateTime", "performedPeriod"},
}

// HasClinicalTime says whether the resources of a type record an event.
func HasClinicalTime(resourceType string) bool { return clinicalTimes[resourceType] != nil }

// ClinicalTime is when the event a resource records took place (the start of a
// period; a partial date is its first instant in UTC), false when the resource
// does not say.
func ClinicalTime(r read.ClinicalRecord) (time.Time, bool) {
	body, err := decodeClinical(r)
	if err != nil {
		return time.Time{}, false
	}
	for _, k := range clinicalTimes[r.ResourceType] {
		s, _ := body[k].(string)
		if p, ok := body[k].(map[string]any); ok {
			s, _ = p["start"].(string)
		}
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02", "2006-01", "2006"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC(), true
			}
		}
	}
	return time.Time{}, false
}

// HasCategory says whether a resource files itself under code, in system when
// it is not empty.
func HasCategory(r read.ClinicalRecord, system, code string) bool {
	var body struct {
		Category []CodeableConcept `json:"category"`
	}
	if json.Unmarshal(r.Resource, &body) != nil {
		return false
	}
	for _, c := range body.Category {
		for _, cd := range c.Coding {
			if cd.Code == code && (system == "" || cd.System == system) {
				return true
			}
		}
	}
	return false
}

// ClinicalSet is the searchset Bundle of one page of resources of a chart.
func ClinicalSet(base, self, next string, chart []ClinicalResource) SearchBundle[ClinicalResource] {
	b := newSearchSet[ClinicalResource](self, next)
	for _, c := range chart {
		b.add(base+"/"+c.Path(), c, ModeMatch)
	}
	return b
}

// FromEHRObservation maps an observation of a health record that is neither a
// vital sign nor a lab result to an Observation: its code, the categories,
// interpretation and reference range the source gave it, and the value as
// stored.
func FromEHRObservation(user uuid.UUID, x read.EHRObservation) Observation {
	o := newObservation(user, EHRObservationIDPrefix+strconv.FormatInt(x.ID, 10), x.Provenance, &x.ExternalID)
	if x.Status != "" {
		o.Status = x.Status
	}
	for _, c := range x.Categories {
		if d := categoryDisplays[c]; d != "" {
			o.Category = append(o.Category, CodeableConcept{Coding: []Coding{{System: ObservationCategory, Code: c, Display: d}}, Text: d})
		}
	}
	code := strings.TrimPrefix(x.Code, model.EHRCodePrefix)
	if l, ok := strings.CutPrefix(code, "loinc:"); ok {
		o.Code = CodeableConcept{Coding: []Coding{{System: LOINC, Code: l}}, Text: x.Display}
	} else {
		system, c, _ := strings.Cut(code, "|")
		o.Code = CodeableConcept{Coding: []Coding{{System: system, Code: c}}, Text: x.Display}
	}
	o.effective(x.EffectiveAt, nil)
	switch {
	case x.Value != nil:
		o.ValueQuantity = labQuantity(x.Value, x.Unit)
		o.ValueQuantity.Comparator = x.Comparator
	case x.ValueCode != nil:
		o.ValueCodeableConcept = &CodeableConcept{Coding: []Coding{{System: x.ValueSystem, Code: *x.ValueCode}}, Text: deref(x.ValueString)}
	case x.ValueString != nil:
		o.ValueString = *x.ValueString
	default:
		o.DataAbsentReason = absent("unknown", absentDisplay["unknown"])
	}
	if f := x.Interpretation; f != "" {
		o.Interpretation = []CodeableConcept{{Coding: []Coding{{System: InterpretationSystem, Code: f, Display: interpretationDisplay[f]}}}}
	}
	if x.ReferenceLow != nil || x.ReferenceHigh != nil || x.ReferenceText != "" {
		o.ReferenceRange = []ReferenceRange{{
			Low:  labQuantity(x.ReferenceLow, x.Unit),
			High: labQuantity(x.ReferenceHigh, x.Unit),
			Text: x.ReferenceText,
		}}
	}
	return o
}

// categoryDisplays names every code of the HL7 observation category system.
var categoryDisplays = map[string]string{
	"social-history": "Social History", CategoryVitalSigns: "Vital Signs", "imaging": "Imaging",
	CategoryLaboratory: "Laboratory", "procedure": "Procedure", CategorySurvey: "Survey", "exam": "Exam",
	"therapy": "Therapy", CategoryActivity: "Activity",
}
