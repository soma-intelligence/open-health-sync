// SPDX-License-Identifier: AGPL-3.0-only

package applehealth

import (
	"bufio"
	"os"
	"sort"
	"strings"
	"testing"
)

// excludedTypes lists the HealthKit identifiers the connector does not store,
// with the reason. A type leaves this map in the change that maps it.
var excludedTypes = map[string]string{
	"HKCategoryTypeIdentifierAppleWalkingSteadinessEvent":        "not mapped yet",
	"HKCategoryTypeIdentifierBleedingAfterMenopause":             "not mapped yet",
	"HKCategoryTypeIdentifierBleedingAfterPregnancy":             "not mapped yet",
	"HKCategoryTypeIdentifierBleedingDuringPregnancy":            "not mapped yet",
	"HKCategoryTypeIdentifierContraceptive":                      "not mapped yet",
	"HKCategoryTypeIdentifierHeadphoneAudioExposureEvent":        "not mapped yet",
	"HKCategoryTypeIdentifierHypertensionEvent":                  "not mapped yet",
	"HKCategoryTypeIdentifierLactation":                          "not mapped yet",
	"HKCategoryTypeIdentifierMenopausalState":                    "not mapped yet",
	"HKCategoryTypeIdentifierPregnancy":                          "not mapped yet",
	"HKCategoryTypeIdentifierSleepApneaEvent":                    "not mapped yet",
	"HKQuantityTypeIdentifierAppleSleepingBreathingDisturbances": "not mapped yet",
	"HKQuantityTypeIdentifierAppleWalkingSteadiness":             "not mapped yet",
	"HKQuantityTypeIdentifierAtrialFibrillationBurden":           "not mapped yet",
	"HKQuantityTypeIdentifierCrossCountrySkiingSpeed":            "not mapped yet",
	"HKQuantityTypeIdentifierCyclingCadence":                     "not mapped yet",
	"HKQuantityTypeIdentifierCyclingFunctionalThresholdPower":    "not mapped yet",
	"HKQuantityTypeIdentifierCyclingSpeed":                       "not mapped yet",
	"HKQuantityTypeIdentifierDistanceCrossCountrySkiing":         "not mapped yet",
	"HKQuantityTypeIdentifierDistancePaddleSports":               "not mapped yet",
	"HKQuantityTypeIdentifierDistanceRowing":                     "not mapped yet",
	"HKQuantityTypeIdentifierDistanceSkatingSports":              "not mapped yet",
	"HKQuantityTypeIdentifierEstimatedWorkoutEffortScore":        "not mapped yet",
	"HKQuantityTypeIdentifierHeartRateRecoveryOneMinute":         "not mapped yet",
	"HKQuantityTypeIdentifierHeartRateVariabilityRMSSD":          "not mapped yet",
	"HKQuantityTypeIdentifierPaddleSportsSpeed":                  "not mapped yet",
	"HKQuantityTypeIdentifierPeripheralPerfusionIndex":           "not mapped yet",
	"HKQuantityTypeIdentifierRowingSpeed":                        "not mapped yet",
	"HKQuantityTypeIdentifierSixMinuteWalkTestDistance":          "not mapped yet",
	"HKQuantityTypeIdentifierStairAscentSpeed":                   "not mapped yet",
	"HKQuantityTypeIdentifierStairDescentSpeed":                  "not mapped yet",
	"HKQuantityTypeIdentifierSwimmingStrokeCount":                "not mapped yet",
	"HKQuantityTypeIdentifierTimeInDaylight":                     "not mapped yet",
	"HKQuantityTypeIdentifierWalkingAsymmetryPercentage":         "not mapped yet",
	"HKQuantityTypeIdentifierWalkingDoubleSupportPercentage":     "not mapped yet",
	"HKQuantityTypeIdentifierWalkingStepLength":                  "not mapped yet",
	"HKQuantityTypeIdentifierWorkoutEffortScore":                 "not mapped yet",
}

// readTypeList returns the identifiers of a testdata list: one per line,
// blank lines and lines starting with # skipped.
func readTypeList(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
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
		t.Fatalf("read %s: %v", path, err)
	}
	return out
}

// TestEveryHealthKitTypeIsMappedOrExcluded keeps the type list of the iOS SDK
// and the mapper in step: a listed type is mapped or excluded with a reason,
// and an exclusion never outlives the mapping.
func TestEveryHealthKitTypeIsMappedOrExcluded(t *testing.T) {
	listed := readTypeList(t, "testdata/healthkit_types.txt")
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
