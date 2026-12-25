// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// sleepStore keeps nights in memory as the writer keeps them in the database.
type sleepStore struct {
	last     int64
	sessions []nightSession
}

// upload writes a batch: its times in bed, then what the plan says. It returns the plan.
func (st *sleepStore) upload(lines []sleepStage) sleepPlan {
	var stages []sleepStage
	inBatch := map[int64]bool{}
	for _, l := range lines {
		if l.Phase != "in_bed" {
			stages = append(stages, l)
			continue
		}
		at := slices.IndexFunc(st.sessions, func(s nightSession) bool {
			return !s.synthesized && s.start.Equal(l.StartDate) && s.end.Equal(l.EndDate)
		})
		if at < 0 {
			st.last++
			at = len(st.sessions)
			st.sessions = append(st.sessions, nightSession{id: st.last, start: l.StartDate, end: l.EndDate, source: l.Source})
		}
		inBatch[st.sessions[at].id] = true
	}
	around := slices.Clone(st.sessions)
	for i := range around {
		s := &around[i]
		s.inBatch, s.from, s.to = inBatch[s.id], time.Time{}, time.Time{}
		for _, p := range s.held { // as heldStages sets them
			if s.from.IsZero() || p.StartDate.Before(s.from) {
				s.from = p.StartDate
			}
			s.to = latest(s.to, p.EndDate)
		}
	}
	plan := planSleepNights(stages, around)
	st.apply(plan)
	return plan
}

func (st *sleepStore) apply(plan sleepPlan) {
	for _, p := range plan.sessions {
		s := p.nightSession
		if s.id == 0 {
			st.last++
			s.id = st.last
			st.sessions = append(st.sessions, s)
		}
		at := slices.IndexFunc(st.sessions, func(o nightSession) bool { return o.id == s.id })
		s.held = slices.Clone(st.sessions[at].held)
		for _, ph := range slices.Concat(p.add, p.move) {
			ph.Source = s.source
			if !s.synthesized {
				ph.Source = s.given
			}
			s.held = append(s.held, stored(sleepStage{SleepPhase: ph}, s.id))
		}
		st.sessions[at] = s
	}
	for i := range st.sessions {
		s := &st.sessions[i]
		s.held = slices.DeleteFunc(slices.Clone(s.held), func(p sleepStage) bool { return slices.Contains(plan.remove, p.hash) })
		if slices.ContainsFunc(plan.release, func(r nightSession) bool { return r.id == s.id }) {
			s.given = model.SleepSource{}
		}
	}
	st.sessions = slices.DeleteFunc(st.sessions, func(s nightSession) bool { return slices.Contains(plan.drop, s.id) })
}

// merged are the sessions the merged view lists (api/read/merge.go covered): keys orders two streams that
// are both worn or both not, as the names do on clear rows and their hashes on sealed ones.
func (st *sleepStore) merged(keys func(a, b string) int) []nightSession {
	rank := func(a, b nightSession) int {
		wear := func(s nightSession) int {
			if namesWatch(cmp.Or(s.given.Name, s.source.Name)) {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(wear(a), wear(b)), keys(sourceKey(a.source), sourceKey(b.source)))
	}
	var out []nightSession
	for _, a := range st.sessions {
		if !slices.ContainsFunc(st.sessions, func(b nightSession) bool { return rank(b, a) < 0 && sameNight(a.start, a.end, b.start, b.end) }) {
			out = append(out, a)
		}
	}
	return out
}

// inventedNight is one night: times in bed, a watch, a sleep application and the export's copy of the watch.
type inventedNight struct {
	beds, watch, app, export []sleepStage
}

func inventNight(r *rand.Rand, base time.Time) inventedNight {
	phone := model.SleepSource{Name: "iPhone", BundleID: "com.apple.health.P"}
	watch := model.SleepSource{Name: "Lea's Apple Watch", BundleID: "com.apple.health.W"}
	app := model.SleepSource{Name: "Dormir", BundleID: "com.example.dormir"}
	if r.IntN(2) == 0 {
		app = model.SleepSource{Name: "Aube", BundleID: "aaa.aube"}
	}
	at := func(minute int) time.Time { return base.Add(time.Duration(minute) * time.Minute) }
	// score cuts [from, to] into stages, with a gap now and then.
	score := func(s model.SleepSource, from, to int) []sleepStage {
		var out []sleepStage
		for from < to {
			end := min(to, from+10+r.IntN(110))
			p := mkPhase([]string{model.SleepStageLight, model.SleepStageDeep, model.SleepStageREM, model.SleepStageAwake, model.SleepStageAsleep}[r.IntN(5)],
				at(from), end-from)
			p.Source = s
			out = append(out, p)
			from = end
			if r.IntN(6) == 0 {
				from += r.IntN(50)
			}
		}
		return out
	}
	from, to := r.IntN(60), 300+r.IntN(240)
	n := inventedNight{watch: score(watch, from, to), app: score(app, from+r.IntN(60)-30, to+r.IntN(60)-30)}
	for _, p := range n.watch {
		p.Source.BundleID = ""
		n.export = append(n.export, p)
	}
	bed := func(from, to int) {
		p := mkPhase("in_bed", at(from), to-from)
		if p.Source = phone; r.IntN(4) == 0 {
			p.Source = app
		}
		n.beds = append(n.beds, p)
	}
	switch r.IntN(7) {
	case 0: // the whole night
		bed(from-r.IntN(40), to+r.IntN(40))
	case 1: // the evening on the sofa, then the night
		bed(from-90, from-45+r.IntN(60))
		bed(from-r.IntN(20), to+r.IntN(20))
	case 2: // cut in the middle
		cut := from + 60 + r.IntN(to-from-120)
		bed(from-r.IntN(30), cut)
		bed(cut+r.IntN(40), to+r.IntN(30))
	case 3: // only the evening
		bed(from-90, from-45+r.IntN(80))
	case 4: // only the morning
		bed(to-r.IntN(60), to+30+r.IntN(60))
	case 5: // two that overlap
		bed(from-r.IntN(40), to+r.IntN(40))
		bed(from+r.IntN(120)-60, to+r.IntN(120)-60)
	case 6: // anywhere
		for range 1 + r.IntN(2) {
			start := from - 60 + r.IntN(to-from)
			bed(start, start+10+r.IntN(400))
		}
	}
	return n
}

// Invented nights, cut into random uploads read in random order, twice each: no stage is in two sessions,
// each source's minutes are stored once, and the merged view gives the watch's figures.
func TestSleepPlanProperty(t *testing.T) {
	base := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	for seed := range uint64(2000) {
		r := rand.New(rand.NewPCG(seed, 1))
		n := inventNight(r, base)
		var files [][]sleepStage // each line lands in one upload
		for _, source := range [][]sleepStage{n.beds, n.watch, n.app, n.export} {
			lines := slices.Clone(source)
			r.Shuffle(len(lines), func(i, j int) { lines[i], lines[j] = lines[j], lines[i] })
			for len(lines) > 0 {
				k := 1 + r.IntN(len(lines))
				if len(files) > 0 && r.IntN(4) == 0 {
					i := r.IntN(len(files))
					files[i] = append(files[i], lines[:k]...)
				} else {
					files = append(files, slices.Clone(lines[:k]))
				}
				lines = lines[k:]
			}
		}
		// The first readings are in random order, and so are the second ones among them.
		order := r.Perm(len(files))
		for _, i := range r.Perm(len(files)) {
			first := slices.Index(order, i)
			order = slices.Insert(order, first+1+r.IntN(len(order)-first), i)
		}

		st := &sleepStore{}
		sent := map[string]map[stageID]int{"watch": {}, "app": {}}
		what := func(step int) string {
			return fmt.Sprintf("seed %d, after upload %d of %d: %s", seed, step+1, len(order), st.describe(base))
		}
		for step, i := range order {
			for _, p := range files[i] {
				if p.Phase == "in_bed" {
					continue
				}
				k := "app"
				if namesWatch(p.Source.Name) {
					k = "watch"
				}
				sent[k][p.id()] = p.DurationS
			}
			st.upload(files[i])
			require.Equal(t, sent, st.contents(t, what(step)), what(step))
		}
		for _, f := range files { // nothing moves any more
			plan := st.upload(f)
			require.Empty(t, plan.sessions, what(len(order)))
			require.Empty(t, plan.remove, what(len(order)))
			require.Empty(t, plan.drop, what(len(order)))
			require.Empty(t, plan.release, what(len(order)))
		}
		for _, keys := range []func(a, b string) int{cmp.Compare[string], func(a, b string) int { return cmp.Compare(b, a) }} {
			got, want := map[string]int{}, map[string]int{}
			for _, s := range st.merged(keys) {
				for _, p := range s.held {
					got[p.id().phase] += p.DurationS
				}
			}
			for id, seconds := range sent["watch"] {
				want[id.phase] += seconds
			}
			require.Equal(t, want, got, "the merged view, "+what(len(order)-1))
		}
	}
}

// contents are the stages stored for the watch and the application. It fails on a stage in two sessions.
func (st *sleepStore) contents(t *testing.T, what string) map[string]map[stageID]int {
	out := map[string]map[stageID]int{"watch": {}, "app": {}}
	for _, s := range st.sessions {
		for _, p := range s.held {
			k := "app"
			if namesWatch(cmp.Or(s.given.Name, s.source.Name)) && (s.synthesized || s.given.Name != "") {
				k = "watch"
			}
			_, twice := out[k][p.id()]
			require.False(t, twice, "a stage stored twice, %s", what)
			out[k][p.id()] = p.DurationS
		}
	}
	return out
}

func (st *sleepStore) describe(base time.Time) string {
	out := ""
	for _, s := range st.sessions {
		m := func(t time.Time) int { return int(t.Sub(base).Minutes()) }
		out += fmt.Sprintf("\n  %d built=%v of %q given %q [%d %d]:", s.id, s.synthesized, sourceKey(s.source), sourceKey(s.given), m(s.start), m(s.end))
		for _, p := range s.held {
			out += fmt.Sprintf(" %s[%d %d]", p.Phase, m(p.StartDate), m(p.EndDate))
		}
	}
	return out
}

// When what the times in bed were given would count two sources, they are given another one at once: the
// same files read again change nothing.
func TestTimesInBedGivenAnew(t *testing.T) {
	base := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	lines := func(phase string, s model.SleepSource, times ...int) (out []sleepStage) {
		for i := 0; i+1 < len(times); i++ {
			p := mkPhase(phase, base.Add(time.Duration(times[i])*time.Minute), times[i+1]-times[i])
			p.Source = s
			out = append(out, p)
		}
		return out
	}
	phone := model.SleepSource{Name: "iPhone", BundleID: "p"}
	watch, app := model.SleepSource{Name: "Watch", BundleID: "w"}, model.SleepSource{Name: "Dormir", BundleID: "z"}
	files := [][]sleepStage{
		append(lines("in_bed", phone, -90, -20), lines(model.SleepStageLight, app, -60, -20, 200, 480)...),
		lines("in_bed", phone, -10, 480),
		lines(model.SleepStageDeep, watch, 0, 200, 480),
	}
	st := &sleepStore{}
	for i, f := range files {
		st.upload(f)
		if i == 1 {
			require.Equal(t, "z", sourceKey(st.sessions[0].given), st.describe(base))
		}
	}
	for _, f := range files {
		plan := st.upload(f)
		plan.held = 0
		require.Equal(t, sleepPlan{}, plan, st.describe(base))
	}
	require.Len(t, st.sessions, 3)
	require.Empty(t, st.sessions[0].held)
	require.Equal(t, "w", sourceKey(st.sessions[1].given))
	require.Equal(t, "z", sourceKey(st.sessions[2].source))
}
