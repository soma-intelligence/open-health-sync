// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

func TestTakesStages(t *testing.T) {
	at := time.Date(2026, 9, 2, 22, 0, 0, 0, time.UTC)
	in := func(d time.Duration) time.Time { return at.Add(d) }
	n := func(v int) *int { return &v }
	bare := func(start, end time.Time) nightCopy {
		return nightCopy{start: start, end: end, figures: stageFigures{total: n(1)}}
	}
	zeros := stageFigures{n(7200), n(0), n(0), n(0), n(0)}
	older := nightCopy{start: at, end: in(8 * time.Hour), from: in(time.Hour), to: in(5 * time.Hour),
		figures: stageFigures{total: n(3600), deep: n(3600)}}
	with := func(c nightCopy, edit func(*nightCopy)) nightCopy { edit(&c); return c }

	for name, tc := range map[string]struct {
		newer, older nightCopy
		want         bool
	}{
		"same times":               {bare(at, in(8*time.Hour)), older, true},
		"zeros are no stages":      {with(bare(at, in(8*time.Hour)), func(c *nightCopy) { c.figures = zeros }), older, true},
		"end within the tolerance": {bare(at, in(5*time.Hour-5*time.Minute)), older, true},
		"end before":               {bare(at, in(5*time.Hour-6*time.Minute)), older, false},
		"start within":             {bare(in(65*time.Minute), in(8*time.Hour)), older, true},
		"start after":              {bare(in(66*time.Minute), in(8*time.Hour)), older, false},
		"newer has stages":         {older, older, false},
		"older has zeros":          {bare(at, in(8*time.Hour)), with(older, func(c *nightCopy) { c.figures = zeros }), false},
		"older has none":           {bare(at, in(8*time.Hour)), with(older, func(c *nightCopy) { c.figures = stageFigures{} }), false},
		"awake is a stage":         {bare(at, in(8*time.Hour)), with(older, func(c *nightCopy) { c.figures = stageFigures{awake: n(60)} }), true},
		"figures without phases go by the time in bed": {bare(at, in(7*time.Hour)),
			with(older, func(c *nightCopy) { c.from, c.to = time.Time{}, time.Time{} }), false},
		"no end": {bare(at, time.Time{}), older, false},
	} {
		assert.Equal(t, tc.want, takesStages(tc.newer, tc.older), name)
	}
}

func TestSettleCopies(t *testing.T) {
	at := time.Date(2026, 9, 2, 22, 0, 0, 0, time.UTC)
	n := func(v int) *int { return &v }
	session := func(hours int, deep *int) model.SleepSession {
		return model.SleepSession{ContentHash: "a", Replaceable: true, BedtimeStart: at, BedtimeEnd: at.Add(time.Duration(hours) * time.Hour),
			TotalSleepSeconds: n(hours * 3600), DeepSleepSeconds: deep}
	}
	phase := func(kind string, hours int) model.SleepPhase {
		return model.SleepPhase{ParentContentHash: "a", Phase: kind, StartDate: at, EndDate: at.Add(time.Duration(hours) * time.Hour)}
	}
	staged, stage := session(8, n(4*3600)), phase(model.SleepStageDeep, 4)
	for name, tc := range map[string]struct {
		sessions []model.SleepSession
		phases   []model.SleepPhase
		hours    []int
		attached []bool
		deep     bool
	}{
		"stages last":             {[]model.SleepSession{session(3, nil), staged}, []model.SleepPhase{phase("asleep", 3), stage}, []int{8}, []bool{true, false}, true},
		"stages first, fit":       {[]model.SleepSession{staged, session(7, nil)}, []model.SleepPhase{stage, phase("asleep", 7)}, []int{7}, []bool{false, true}, true},
		"stages do not fit":       {[]model.SleepSession{staged, session(3, nil)}, []model.SleepPhase{stage, phase("asleep", 3)}, []int{3}, []bool{true, false}, false},
		"no stages, longer last":  {[]model.SleepSession{session(3, nil), session(8, nil)}, []model.SleepPhase{phase("asleep", 3), phase("asleep", 8)}, []int{8}, []bool{true, false}, false},
		"no stages, shorter last": {[]model.SleepSession{session(8, nil), session(3, nil)}, []model.SleepPhase{phase("asleep", 8), phase("asleep", 3)}, []int{3}, []bool{true, false}, false},
		"asleep in pieces last":   {[]model.SleepSession{session(3, nil), session(8, nil)}, []model.SleepPhase{phase("asleep", 3), phase("asleep", 1), phase("asleep", 2)}, []int{8}, []bool{true, false, false}, false},
		"the last has no phase":   {[]model.SleepSession{session(8, nil), session(3, nil)}, []model.SleepPhase{phase("asleep", 8)}, []int{8, 3}, []bool{false}, false},
		"no copy has a phase":     {[]model.SleepSession{session(8, nil), session(3, nil)}, nil, []int{8, 3}, []bool{}, false},
		"one copy":                {[]model.SleepSession{staged}, []model.SleepPhase{stage}, []int{8}, []bool{false}, true},
	} {
		t.Run(name, func(t *testing.T) {
			byParent := map[string][]int{}
			for i := range tc.phases {
				byParent["a"] = append(byParent["a"], i)
			}
			attached := make([]bool, len(tc.phases))
			got := settleCopies(tc.sessions, tc.phases, byParent, attached)
			require.Len(t, got, len(tc.hours))
			for i, h := range tc.hours {
				assert.True(t, got[i].BedtimeEnd.Equal(at.Add(time.Duration(h)*time.Hour)))
			}
			assert.Equal(t, tc.attached, attached)
			assert.Equal(t, tc.deep, got[len(got)-1].DeepSleepSeconds != nil)
		})
	}
}
