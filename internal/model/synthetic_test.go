// SPDX-License-Identifier: AGPL-3.0-only

package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMarkSynthetic(t *testing.T) {
	mr := &MapResult{
		QuantitySamples: []QuantitySample{{ContentHash: "h", Metadata: map[string]any{"timezone": "UTC"}}, {}},
		SleepSessions:   []SleepSession{{}},
		Workouts:        []Workout{{}},
		DailySummaries:  []DailySummary{{}},
	}
	MarkSynthetic(mr)
	assert.Equal(t, map[string]any{"timezone": "UTC", "synthetic": true}, mr.QuantitySamples[0].Metadata, "kept and added")
	assert.Equal(t, true, mr.QuantitySamples[1].Metadata[MetaSynthetic])
	assert.Equal(t, "h", mr.QuantitySamples[0].ContentHash, "identity unchanged")
	assert.Equal(t, true, mr.SleepSessions[0].Metadata[MetaSynthetic])
	assert.Equal(t, true, mr.Workouts[0].Metadata[MetaSynthetic])
	assert.Equal(t, true, mr.DailySummaries[0].Metadata[MetaSynthetic])
	MarkSynthetic(nil)
}
