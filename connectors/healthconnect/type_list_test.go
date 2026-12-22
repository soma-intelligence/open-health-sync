// SPDX-License-Identifier: AGPL-3.0-only

package healthconnect

import (
	"bufio"
	"os"
	"sort"
	"strings"
	"testing"
)

// excludedTypes lists the Health Connect record types the connector does not
// store, with the reason. A type leaves this map in the change that maps it.
var excludedTypes = map[string]string{
	"ActivityIntensity":      "not mapped yet",
	"BasalBodyTemperature":   "not mapped yet",
	"CervicalMucus":          "not mapped yet",
	"CyclingPedalingCadence": "not mapped yet",
	"ElevationGained":        "not mapped yet",
	"FloorsClimbed":          "not mapped yet",
	"MenstruationPeriod":     "not mapped yet",
	"MindfulnessSession":     "not mapped yet",
	"OvulationTest":          "not mapped yet",
	"PlannedExerciseSession": "a plan, not a measurement",
	"Power":                  "not mapped yet",
	"SexualActivity":         "not mapped yet",
	"SkinTemperature":        "not mapped yet",
	"Speed":                  "not mapped yet",
	"StepsCadence":           "not mapped yet",
	"Vo2Max":                 "not mapped yet",
	"WheelchairPushes":       "not mapped yet",
}

// readRecordTypes returns the record types of testdata/record_types.txt: one
// per line, blank lines and lines starting with # skipped.
func readRecordTypes(t *testing.T) []string {
	t.Helper()
	f, err := os.Open("testdata/record_types.txt")
	if err != nil {
		t.Fatalf("open record_types.txt: %v", err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read record_types.txt: %v", err)
	}
	return out
}

// isMapped reports whether mapRecord knows the record type: a known type
// without metadata.id is an error, an unknown one gives nil, nil.
func isMapped(recordType string) bool {
	res, err := mapRecord(map[string]any{"recordType": recordType}, "u")
	return err != nil || res != nil
}

// TestEveryRecordTypeIsMappedOrExcluded keeps the record type list of the
// Health Connect client and the mapper in step: a listed type is mapped or
// excluded with a reason, and an exclusion never outlives the mapping.
func TestEveryRecordTypeIsMappedOrExcluded(t *testing.T) {
	listed := readRecordTypes(t)
	inList := map[string]bool{}
	for _, id := range listed {
		inList[id] = true
	}
	if len(listed) != len(inList) {
		t.Errorf("record_types.txt lists %d types, %d distinct", len(listed), len(inList))
	}
	var unmapped, stale, unknown, noReason []string
	for _, id := range listed {
		_, excluded := excludedTypes[id]
		switch {
		case isMapped(id) && excluded:
			stale = append(stale, id)
		case !isMapped(id) && !excluded:
			unmapped = append(unmapped, id)
		}
	}
	for id, reason := range excludedTypes {
		if !inList[id] {
			unknown = append(unknown, id)
		}
		if strings.TrimSpace(reason) == "" {
			noReason = append(noReason, id)
		}
	}
	for name, ids := range map[string][]string{
		"neither mapped nor excluded":  unmapped,
		"excluded but mapped (stale)":  stale,
		"excluded but not in the list": unknown,
		"excluded without a reason":    noReason,
	} {
		if len(ids) == 0 {
			continue
		}
		sort.Strings(ids)
		t.Errorf("%d record types %s: %s", len(ids), name, strings.Join(ids, ", "))
	}
}
