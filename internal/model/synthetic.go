// SPDX-License-Identifier: AGPL-3.0-only

package model

// MetaSynthetic is the metadata key that marks a record generated for a
// synthetic (demo) user: never a measurement of a real person.
const MetaSynthetic = "synthetic"

// MarkSynthetic sets metadata synthetic=true on every record of the result
// that carries metadata. Content hashes are left alone: the metadata is not
// part of a record's identity.
func MarkSynthetic(mr *MapResult) {
	if mr == nil {
		return
	}
	mark := func(md *map[string]any) {
		if *md == nil {
			*md = map[string]any{}
		}
		(*md)[MetaSynthetic] = true
	}
	for i := range mr.QuantitySamples {
		mark(&mr.QuantitySamples[i].Metadata)
	}
	for i := range mr.CategorySamples {
		mark(&mr.CategorySamples[i].Metadata)
	}
	for i := range mr.SleepSessions {
		mark(&mr.SleepSessions[i].Metadata)
	}
	for i := range mr.Workouts {
		mark(&mr.Workouts[i].Metadata)
	}
	for i := range mr.NutritionLogs {
		mark(&mr.NutritionLogs[i].Metadata)
	}
	for i := range mr.ECGRecordings {
		mark(&mr.ECGRecordings[i].Metadata)
	}
	for i := range mr.DailySummaries {
		mark(&mr.DailySummaries[i].Metadata)
	}
	for i := range mr.Observations {
		mark(&mr.Observations[i].Metadata)
	}
}
