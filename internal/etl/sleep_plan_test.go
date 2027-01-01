// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

func mkPhase(phase string, start time.Time, durMin int) sleepStage {
	return sleepStage{SleepPhase: model.SleepPhase{
		UserID:    "u1",
		Phase:     phase,
		StartDate: start,
		EndDate:   start.Add(time.Duration(durMin) * time.Minute),
		DurationS: durMin * 60,
	}}
}

// stored is p as the session id holds it.
func stored(p sleepStage, id int64) sleepStage {
	p.session, p.hash = id, fmt.Sprintf("%d %v", id, p.id())
	return p
}

// Stage segments sent back to back are one night; a gap over an hour starts
// another one.
func TestGroupSleepNights_GapStartsANight(t *testing.T) {
	base := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	stages := []sleepStage{
		mkPhase(model.SleepStageDeep, base.Add(30*time.Minute), 20), // out of order on purpose
		mkPhase(model.SleepStageLight, base, 30),
		mkPhase(model.SleepStageREM, base.Add(110*time.Minute), 10), // a 60 minute gap: same night
		mkPhase(model.SleepStageLight, base.Add(181*time.Minute), 10),
	}
	nights := groupSleepNights(stages, nil)
	require.Len(t, nights, 2)
	assert.Len(t, nights[0].stages, 3)
	assert.True(t, nights[0].start.Equal(base))
	assert.True(t, nights[0].end.Equal(base.Add(120*time.Minute)))
	assert.Len(t, nights[1].stages, 1)
	assert.True(t, nights[0].fresh && nights[1].fresh)
}

// Sessions join the night of the stages they reach, a session built from
// stages apart from those with a time in bed. A night of stored sessions alone
// is left as it is, and a session listed twice counts once.
func TestGroupSleepNights_Sessions(t *testing.T) {
	base := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	inBed := nightSession{id: 1, start: base, end: base.Add(8 * time.Hour), inBatch: true}
	built := nightSession{id: 2, start: base.Add(9 * time.Hour), end: base.Add(9*time.Hour + 30*time.Minute), synthesized: true}
	other := nightSession{id: 3, start: base.Add(-24 * time.Hour), end: base.Add(-16 * time.Hour)}
	stages := []sleepStage{mkPhase(model.SleepStageLight, base.Add(time.Hour), 30)}

	nights := groupSleepNights(stages, []nightSession{inBed, other, {id: 1, start: base, end: base.Add(time.Hour)}, built})
	require.Len(t, nights, 2)
	assert.False(t, nights[0].fresh, "stored only")
	assert.Equal(t, []nightSession{other}, nights[0].anchors)

	n := nights[1]
	assert.True(t, n.fresh)
	assert.Equal(t, []nightSession{inBed}, n.anchors, "the batch's listing of session 1")
	assert.Equal(t, []nightSession{built}, n.built, "an hour after the time in bed: same night")
	assert.Len(t, n.stages, 1)
	assert.True(t, n.end.Equal(built.end))
}

// A stage goes to the session that contains it, within the tolerance, or
// else to the closest one.
func TestNearestSession(t *testing.T) {
	base := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	sessions := []nightSession{
		{id: 1, start: base, end: base.Add(3 * time.Hour)},
		{id: 2, start: base.Add(3*time.Hour + 20*time.Minute), end: base.Add(8 * time.Hour)},
	}
	for _, tc := range []struct {
		name  string
		phase sleepStage
		want  int
	}{
		{"inside the first", mkPhase(model.SleepStageDeep, base.Add(time.Hour), 30), 0},
		{"inside the second", mkPhase(model.SleepStageREM, base.Add(4*time.Hour), 30), 1},
		{"starts just before, within the tolerance", mkPhase(model.SleepStageLight, base.Add(-4*time.Minute), 30), 0},
		{"overlaps both, contained by none", mkPhase(model.SleepStageLight, base.Add(170*time.Minute), 40), 0},
		{"in the gap, closer to the second", mkPhase(model.SleepStageAwake, base.Add(3*time.Hour+6*time.Minute), 10), 1},
		{"after both", mkPhase(model.SleepStageLight, base.Add(9*time.Hour), 10), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, nearestSession(sessions, tc.phase.SleepPhase))
		})
	}
}

// Which source each time in bed takes its stages from.
func TestTimeInBedChoosesASource(t *testing.T) {
	base := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	phone := model.SleepSource{Name: "iPhone", BundleID: "p"}
	watch := model.SleepSource{Name: "Lea's Apple Watch", BundleID: "w"}
	app, other := model.SleepSource{Name: "Dormir", BundleID: "z"}, model.SleepSource{Name: "Nuit", BundleID: "a"}
	bed := func(id int64, day int, s model.SleepSource) nightSession {
		at := base.AddDate(0, 0, day)
		return nightSession{id: id, start: at, end: at.Add(8 * time.Hour), inBatch: true, source: s}
	}
	stage := func(s model.SleepSource, day, minutes int) sleepStage {
		p := mkPhase(model.SleepStageLight, base.AddDate(0, 0, day).Add(time.Hour), minutes)
		p.Source = s
		return p
	}
	taken := bed(1, 0, phone)
	taken.given, taken.held = app, []sleepStage{stored(mkPhase(model.SleepStageDeep, base.Add(10*time.Minute), 40), 1)}
	full := bed(1, 0, phone)
	full.held = []sleepStage{stored(mkPhase(model.SleepStageDeep, base, 60), 1)}
	early := nightSession{id: 9, start: base, end: base.Add(7 * time.Hour), synthesized: true, source: other,
		held: []sleepStage{stored(mkPhase(model.SleepStageLight, base, 7*60), 9)}}
	evening := bed(4, 0, phone)
	evening.start, evening.end = base.Add(-70*time.Minute), base.Add(-25*time.Minute)

	for _, tc := range []struct {
		name     string
		sessions []nightSession
		stages   []sleepStage
		want     map[int64]string // the source of each time in bed that gains stages
	}{
		{"its own", []nightSession{bed(1, 0, app)}, []sleepStage{stage(watch, 0, 300), stage(app, 0, 60)}, map[int64]string{1: "z"}},
		{"a watch", []nightSession{bed(1, 0, phone)}, []sleepStage{stage(app, 0, 300), stage(watch, 0, 60)}, map[int64]string{1: "w"}},
		{"the most sleep", []nightSession{bed(1, 0, phone)}, []sleepStage{stage(other, 0, 60), stage(app, 0, 300)}, map[int64]string{1: "z"}},
		{"the most sleep, stored", []nightSession{bed(1, 0, phone), early}, []sleepStage{stage(app, 0, 300)}, map[int64]string{1: "a"}},
		{"the first name", []nightSession{bed(1, 0, phone)}, []sleepStage{stage(other, 0, 60), stage(app, 0, 60)}, map[int64]string{1: "z"}},
		{"the one it was given", []nightSession{taken}, []sleepStage{stage(watch, 0, 300)}, map[int64]string{}},
		{"the one another time in bed was given", []nightSession{evening, taken},
			[]sleepStage{stage(watch, 0, 300), {SleepPhase: model.SleepPhase{Phase: model.SleepStageREM, DurationS: 600, Source: app,
				StartDate: evening.start, EndDate: evening.start.Add(10 * time.Minute)}}}, map[int64]string{4: "z"}},
		{"none, it holds stages of nobody knows whom", []nightSession{full},
			[]sleepStage{stage(watch, 0, 300), stage(app, 0, 300)}, map[int64]string{}},
		{"the one that recorded a time in bed, in that one, that night alone", []nightSession{bed(1, 0, phone), bed(2, 0, app), bed(3, 2, phone)},
			[]sleepStage{stage(app, 0, 300), stage(app, 2, 300)}, map[int64]string{2: "z", 3: "z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, placed := map[int64]string{}, 0
			for _, p := range planSleepNights(tc.stages, tc.sessions).sessions {
				placed += len(p.add)
				if !p.synthesized {
					got[p.id] = sourceKey(p.given)
				}
			}
			assert.Equal(t, tc.want, got)
			assert.Equal(t, len(tc.stages), placed, "every stage goes somewhere, once")
		})
	}
}

// A name without a bundle is the one bundle that has the name, and a source of its own when two have it.
func TestNameWithoutABundle(t *testing.T) {
	base := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	stage := func(name, bundle string, at, minutes int) sleepStage {
		p := mkPhase(model.SleepStageLight, base.Add(time.Duration(at)*time.Minute), minutes)
		p.Source = model.SleepSource{Name: name, BundleID: bundle}
		return p
	}
	sources := func(stages ...sleepStage) (keys []string, held int) {
		plan := planSleepNights(stages, nil)
		for _, p := range plan.sessions {
			keys = append(keys, sourceKey(p.source))
		}
		return keys, plan.held
	}
	keys, held := sources(stage("W", "", 0, 60), stage("W", "", 60, 60), stage("W", "b", 0, 60))
	assert.Equal(t, []string{"b"}, keys)
	assert.Equal(t, 1, held)
	keys, held = sources(stage("W", "b", 0, 60), stage("W", "c", 5, 60), stage("W", "", 10, 60))
	assert.Equal(t, []string{"W", "b", "c"}, keys)
	assert.Zero(t, held)
	keys, _ = sources(stage("W", "b", 0, 60), stage("W", "c", 24*60, 60), stage("W", "", 24*60+60, 60))
	assert.Equal(t, []string{"b", "c"}, keys, "each night on its own")

	// A stage one of the two bundles holds already is not stored again.
	b := nightSession{id: 1, start: base, end: base.Add(time.Hour), synthesized: true, source: model.SleepSource{Name: "W", BundleID: "b"},
		held: []sleepStage{stored(stage("W", "b", 0, 60), 1)}}
	plan := planSleepNights([]sleepStage{stage("W", "c", 5, 60), stage("W", "", 0, 60)}, []nightSession{b})
	assert.Equal(t, 1, plan.held)
	require.Len(t, plan.sessions, 1)
	assert.Equal(t, "c", sourceKey(plan.sessions[0].source))
}

// Which source adds its stages to a session stored before the stages kept theirs.
func TestStagesAddedToUnknownOnes(t *testing.T) {
	base := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	watch, app := model.SleepSource{Name: "Watch", BundleID: "w"}, model.SleepSource{Name: "Dormir", BundleID: "z"}
	stage := func(s model.SleepSource, at, minutes int) sleepStage {
		p := mkPhase(model.SleepStageLight, base.Add(time.Duration(at)*time.Minute), minutes)
		p.Source = s
		return p
	}
	old := nightSession{id: 1, start: base, end: base.Add(2 * time.Hour), synthesized: true,
		held: []sleepStage{stored(stage(model.SleepSource{}, 0, 120), 1)}}
	since := old
	since.added = watch
	for _, tc := range []struct {
		name   string
		old    nightSession
		stages []sleepStage
		want   []int // the stages each session gains, the one of unknown source first
	}{
		{"one source", old, []sleepStage{stage(watch, 120, 60), stage(watch, 180, 60)}, []int{2}},
		{"one source, the rest held", old, []sleepStage{stage(app, 0, 120), stage(watch, 120, 60)}, []int{1}},
		{"two sources", old, []sleepStage{stage(watch, 120, 60), stage(app, 120, 60)}, []int{0, 1, 1}},
		{"an overlap", old, []sleepStage{stage(watch, 110, 60)}, []int{0, 1}},
		{"the source it took", since, []sleepStage{stage(watch, 120, 60)}, []int{1}},
		{"another one", since, []sleepStage{stage(app, 120, 60)}, []int{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := []int{0}
			for _, p := range planSleepNights(tc.stages, []nightSession{tc.old}).sessions {
				if p.id == 1 {
					got[0] = len(p.add)
					assert.Equal(t, watch, p.added)
				} else {
					got = append(got, len(p.add))
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// Two applications that read one watch are two sources, as in the merged view.
func TestSourceKey(t *testing.T) {
	assert.Equal(t, "b", sourceKey(model.SleepSource{Name: "n", BundleID: "b", Device: "d"}))
	assert.Equal(t, "n", sourceKey(model.SleepSource{Name: "n", Device: "d"}))
	assert.Equal(t, "d", sourceKey(model.SleepSource{Device: "d"}))
	assert.Empty(t, sourceKey(model.SleepSource{Zone: "Asia/Tokyo"}))
}
