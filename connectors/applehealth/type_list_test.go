// SPDX-License-Identifier: AGPL-3.0-only

package applehealth

import (
	"sort"
	"strings"
	"testing"

	"github.com/soma-intelligence/open-health-sync/internal/synth/synthtest"
)

// excludedTypes lists the HealthKit identifiers the connector does not store,
// with the reason. A type leaves this map in the change that maps it.
var excludedTypes = map[string]string{}

// TestEveryHealthKitTypeIsMappedOrExcluded keeps the type list of the iOS SDK
// and the mapper in step: a listed type is mapped or excluded with a reason,
// and an exclusion never outlives the mapping.
func TestEveryHealthKitTypeIsMappedOrExcluded(t *testing.T) {
	listed := synthtest.ReadTypeList(t, "testdata/healthkit_types.txt")
	inList := map[string]bool{}
	for _, id := range listed {
		inList[id] = true
	}
	if len(listed) != len(inList) {
		t.Errorf("healthkit_types.txt lists %d identifiers, %d distinct", len(listed), len(inList))
	}
	var unmapped, stale, unknown, noReason []string
	for _, id := range listed {
		_, excluded := excludedTypes[id]
		switch {
		case StoresType(id) && excluded:
			stale = append(stale, id)
		case !StoresType(id) && !excluded:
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
		quantities, categories := 0, 0
		for _, id := range ids {
			if strings.HasPrefix(id, "HKQuantityTypeIdentifier") {
				quantities++
			} else {
				categories++
			}
		}
		t.Errorf("%d types %s (%d quantities, %d categories): %s",
			len(ids), name, quantities, categories, strings.Join(ids, ", "))
	}
}
