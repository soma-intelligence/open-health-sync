// SPDX-License-Identifier: AGPL-3.0-only

package applehealth

import (
	"fmt"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// registerCategoryHandlers registers a handler for each known category type,
// excluding sleep analysis which has its own dedicated handler.
func (m *mapper) registerCategoryHandlers() {
	for hkType := range categoryTypeCanonical {
		// Sleep analysis is handled by the sleep handler, not the category handler
		if hkType == "HKCategoryTypeIdentifierSleepAnalysis" {
			continue
		}
		m.categoryHandlers[hkType] = m.mapCategory
	}
}

// bleedingLabels are the values of HKCategoryValueVaginalBleeding.
var bleedingLabels = map[int]string{
	1: "unspecified",
	2: "light",
	3: "medium",
	4: "heavy",
	5: "none",
}

// categoryValueLabels maps category types to their value label lookups.
// Only populated for types where the integer value has a meaningful label.
var categoryValueLabels = map[string]map[int]string{
	"menstrual_flow": {
		1: "unspecified",
		2: "light",
		3: "medium",
		4: "heavy",
		5: "none",
	},
	"cervical_mucus_quality": {
		1: "dry",
		2: "sticky",
		3: "creamy",
		4: "watery",
		5: "egg_white",
	},
	"ovulation_test_result": {
		1: "negative",
		2: "luteinizing_hormone_surge",
		3: "indeterminate",
		4: "estrogen_surge",
	},
	"apple_stand_hour": {
		0: model.StandHourLabel(0),
		1: model.StandHourLabel(1),
	},
	"pregnancy_test_result": {
		1: "negative",
		2: "positive",
		3: "indeterminate",
	},
	"apple_walking_steadiness_event": {
		1: "initial_low",
		2: "initial_very_low",
		3: "repeat_low",
		4: "repeat_very_low",
	},
	"contraceptive": {
		1: "unspecified",
		2: "implant",
		3: "injection",
		4: "intrauterine_device",
		5: "intravaginal_ring",
		6: "oral",
		7: "patch",
	},
	"headphone_audio_exposure_event": {
		1: "seven_day_limit",
	},
	"menopausal_state": {
		1: "menopause",
		2: "perimenopause",
		3: "none",
	},
	"bleeding_during_pregnancy": bleedingLabels,
	"bleeding_after_pregnancy":  bleedingLabels,
	"bleeding_after_menopause":  bleedingLabels,
	"progesterone_test_result": {
		1: "negative",
		2: "positive",
		3: "indeterminate",
	},
}

// openEnd is the end HealthKit gives a sample that is still running
// (Date.distantFuture, see HKSample.hasUndeterminedDuration): a pregnancy, a
// lactation or a contraceptive entry the person has not closed.
var openEnd = time.Date(4001, 1, 1, 0, 0, 0, 0, time.UTC)

// closedLater are the categories HealthKit lets stay open until the person
// closes them (hasUndeterminedDuration). Their samples are Replaceable: the
// copy with an end takes the place of the one without, also from a Health app
// export, which holds no deletion.
var closedLater = map[string]bool{
	"pregnancy": true, "lactation": true, "contraceptive": true, "menstrual_flow": true,
	"bleeding_during_pregnancy": true, "bleeding_after_pregnancy": true, "bleeding_after_menopause": true,
}

// mapCategory transforms a raw Apple Health category record into a canonical CategorySample.
func (m *mapper) mapCategory(record map[string]any, userID string) (*model.MapResult, error) {
	ct, _ := record["categoryType"].(string)

	canonicalType, ok := categoryTypeCanonical[ct]
	if !ok {
		return nil, nil
	}

	// Extract value (integer for category types)
	valueInt := 0
	if v, ok := record["value"].(float64); ok {
		valueInt = int(v)
	}

	// Look up human-readable label if available
	valueLabel := ""
	if labels, ok := categoryValueLabels[canonicalType]; ok {
		if label, ok := labels[valueInt]; ok {
			valueLabel = label
		}
	}

	startDate, endDate, tz, err := ParseTimestamp(record)
	if err != nil {
		return nil, fmt.Errorf("category %s: %w", ct, err)
	}

	metadata := buildMetadata(record, nil)
	if tz != "" {
		metadata["timezone"] = tz
	}

	if !endDate.Before(openEnd) {
		endDate = time.Time{} // stored without an end
		metadata["ongoing"] = true
	}

	sample := model.CategorySample{
		UserID:       userID,
		Provider:     "apple_health",
		CategoryType: canonicalType,
		ValueInt:     valueInt,
		ValueLabel:   valueLabel,
		StartDate:    startDate,
		EndDate:      endDate,
		SourceName:   stringField(record, "sourceName"),
		ExternalID:   sampleExternalID(record),
		Metadata:     metadata,
		Replaceable:  closedLater[canonicalType],
	}

	sample.ContentHash = model.ComputeContentHash(map[string]string{
		"user_id":       userID,
		"provider":      "apple_health",
		"category_type": canonicalType,
		"start_date":    startDate.UTC().Format(time.RFC3339Nano),
		"value_int":     fmt.Sprintf("%d", valueInt),
	})

	return &model.MapResult{
		CategorySamples: []model.CategorySample{sample},
	}, nil
}
