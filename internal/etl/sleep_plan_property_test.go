// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"cmp"
	"flag"
	"fmt"
	"maps"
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

// sleeps reports whether the session has some time asleep, as has_sleep says.
func sleeps(s nightSession) bool { return secondsAsleep(s.held) > 0 }

// merged are the sessions the merged view lists (api/read/merge.go coveredInChain): keys orders two streams that
// are both worn or both not, as the names do on clear rows and their hashes on sealed ones.
func (st *sleepStore) merged(keys func(a, b string) int) []nightSession {
	first := func(b bool) int {
		if b {
			return 0
		}
		return 1
	}
	rank := func(a, b nightSession) int {
		worn := func(s nightSession) bool {
			return model.Worn("", "", cmp.Or(s.given.Name, sourceKey(s.given), s.added.Name, s.source.Name))
		}
		return cmp.Or(cmp.Compare(first(sleeps(a)), first(sleeps(b))), cmp.Compare(first(worn(a)), first(worn(b))), keys(a.stream(), b.stream()))
	}
	var covered func(a nightSession, hops int) bool
	covered = func(a nightSession, hops int) bool {
		return slices.ContainsFunc(st.sessions, func(b nightSession) bool {
			return rank(b, a) < 0 && sameNight(a.start, a.end, b.start, b.end) && (hops > 3 || !covered(b, hops+1))
		})
	}
	var out []nightSession
	for _, a := range st.sessions {
		if !covered(a, 1) {
			out = append(out, a)
		}
	}
	return out
}

// inventedNights are the samples of a few days, by the source that wrote them.
type inventedNights struct {
	beds    []sleepStage
	sources map[string][]sleepStage // by sourceKey, "" for the stages of nobody
	copies  []sleepStage            // an export of what the first watch wrote
	once    bool                    // one night of signed stages, without a nap or a gap that cuts it
}

func inventNights(r *rand.Rand, base time.Time) inventedNights {
	phone := model.SleepSource{Name: "iPhone", BundleID: "com.apple.health.P"}
	watch := model.SleepSource{Name: "Lea's Apple Watch", BundleID: "com.apple.health.W"}
	app := model.SleepSource{Name: "Dormir", BundleID: "com.example.dormir"}
	if r.IntN(2) == 0 {
		app = model.SleepSource{Name: "Aube", BundleID: "aaa.aube"}
	}
	one := func(n int) bool { return r.IntN(n) == 0 }
	n, plain := inventedNights{sources: map[string][]sleepStage{}, once: true}, one(2)
	who := []model.SleepSource{watch, app}
	gap, nights := 50, 1
	if !plain {
		who = nil
		if !one(3) {
			who = append(who, watch)
		}
		if one(4) {
			who = append(who, model.SleepSource{Name: "Old Watch", BundleID: []string{"com.apple.health.A", "zzz"}[r.IntN(2)]})
		}
		if !one(5) {
			who = append(who, app)
		}
		if one(4) {
			who = append(who, model.SleepSource{Name: "Nuit", BundleID: "mmm.nuit"})
		}
		switch r.IntN(10) {
		case 0:
			who, n.once = append(who, model.SleepSource{}), false
		case 1:
			who = append(who, model.SleepSource{Device: "Strap 3"})
		}
		if one(2) {
			gap, nights, n.once = 50+r.IntN(150), 1+r.IntN(2), false
		}
	}
	fraction := time.Duration(r.IntN(2)*432) * time.Millisecond // as the SDK writes it, and the export does not
	at := func(minute int) time.Time { return base.Add(time.Duration(minute)*time.Minute + fraction) }
	// score cuts [from, to] into stages, with a gap now and then.
	score := func(s model.SleepSource, from, to int) {
		for from < to {
			end := min(to, from+10+r.IntN(110))
			p := mkPhase([]string{model.SleepStageLight, model.SleepStageDeep, model.SleepStageREM, model.SleepStageAwake, model.SleepStageAsleep}[r.IntN(5)],
				at(from), end-from)
			p.Source = s
			n.sources[sourceKey(s)] = append(n.sources[sourceKey(s)], p)
			from = end
			if one(6) {
				from += r.IntN(gap)
			}
		}
	}
	bed := func(from, to int) {
		p := mkPhase("in_bed", at(from), to-from)
		if p.Source = phone; one(4) {
			p.Source = app
			if !plain && len(who) > 0 {
				p.Source = who[r.IntN(len(who))]
			}
		}
		n.beds = append(n.beds, p)
		if !plain && one(5) { // its copy in an export
			p.StartDate, p.EndDate = p.StartDate.Add(-fraction), p.EndDate.Add(-fraction)
			p.Source.BundleID = ""
			n.beds = append(n.beds, p)
		}
	}
	for night := range nights {
		from := night*24*60 + r.IntN(60)
		to := from + 240 + r.IntN(300)
		for _, s := range who {
			if s == watch {
				score(s, from, to)
				continue
			}
			score(s, from+r.IntN(60)-30, to+r.IntN(60)-30)
		}
		switch r.IntN(8) {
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
			for range 1 + r.IntN(3) {
				start := from - 60 + r.IntN(to-from)
				bed(start, start+10+r.IntN(400))
			}
		}
		if !plain && one(3) { // a nap, in bed or not
			n.once = false
			start := from + 14*60 + r.IntN(120)
			for _, s := range who {
				if one(2) {
					score(s, start+r.IntN(10), start+20+r.IntN(60))
				}
			}
			for range r.IntN(3) {
				bed(start-r.IntN(20), start+20+r.IntN(80))
			}
		}
	}
	for _, p := range n.sources[watch.BundleID] {
		p.StartDate, p.EndDate = p.StartDate.Add(-fraction), p.EndDate.Add(-fraction)
		p.Source.BundleID = ""
		n.copies = append(n.copies, p)
	}
	return n
}

// uploads cuts the samples into uploads, a source at a time or several together.
func (n inventedNights) uploads(r *rand.Rand) (files [][]sleepStage) {
	parts := [][]sleepStage{n.beds, n.copies}
	for _, k := range slices.Sorted(maps.Keys(n.sources)) {
		parts = append(parts, n.sources[k])
	}
	for _, part := range parts {
		lines := slices.Clone(part)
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
	return files
}

var propertyNights = flag.Uint64("sleep.nights", 2000, "how many invented nights TestSleepPlanProperty checks")

// Invented nights, cut into random uploads read in random order, twice each. After every upload no stage is
// in two sessions, each source has its stages once, the merged view lists sleep wherever there is some, and the
// same upload read again moves nothing. At the end no upload does, and the merged view gives one source's figures.
func TestSleepPlanProperty(t *testing.T) {
	base := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	orders := []func(a, b string) int{cmp.Compare[string], func(a, b string) int { return cmp.Compare(b, a) }}
	for seed := range *propertyNights {
		r := rand.New(rand.NewPCG(seed, 1))
		n := inventNights(r, base)
		files := n.uploads(r)
		// The first readings are in random order, and so are the second ones among them.
		order := r.Perm(len(files))
		for _, i := range r.Perm(len(files)) {
			first := slices.Index(order, i)
			order = slices.Insert(order, first+1+r.IntN(len(order)-first), i)
		}

		st := &sleepStore{}
		_, nobodys := n.sources[""]
		sent := map[string]map[stageID]int{}
		what := func(step int) string {
			return fmt.Sprintf("seed %d, after upload %d of %d: %s", seed, step+1, len(order), st.describe(base))
		}
		for step, i := range order {
			for _, p := range files[i] {
				if p.Phase == "in_bed" {
					continue
				}
				k := sourceKey(p.Source)
				switch {
				case nobodys: // which source has a stage that nobody signed is not known
					k = ""
				case p.Source.Name == "Lea's Apple Watch":
					k = "com.apple.health.W"
				}
				if sent[k] == nil {
					sent[k] = map[stageID]int{}
				}
				sent[k][p.id()] = p.DurationS
			}
			st.upload(files[i])
			before := what(step)
			again := st.upload(files[i])
			again.held = 0
			require.Equal(t, sleepPlan{}, again, "read again at once, from %s\nto %s", before, st.describe(base))
			require.Equal(t, sent, st.contents(t, nobodys, what(step)), what(step))
			for _, keys := range orders {
				st.requireSleepListed(t, keys, what(step))
			}
		}
		for _, f := range files { // nothing moves any more
			plan := st.upload(f)
			plan.held = 0
			require.Equal(t, sleepPlan{}, plan, what(len(order)))
		}
		for _, keys := range orders {
			st.requireFigures(t, n, keys, what(len(order)-1))
		}
	}
}

// requireSleepListed fails when a session with sleep is neither listed nor in the night of a listed one that
// has sleep too.
func (st *sleepStore) requireSleepListed(t *testing.T, keys func(a, b string) int, what string) {
	listed := st.merged(keys)
	for _, s := range st.sessions {
		if sleeps(s) {
			require.True(t, slices.ContainsFunc(listed, func(l nightSession) bool {
				return l.id == s.id || (sleeps(l) && sameNight(s.start, s.end, l.start, l.end))
			}), "session %d has sleep and the merged view has none of that night, %s", s.id, what)
		}
	}
}

// contents are the stages stored for each source, all under "" when one is nobody. It fails on a stage in two
// sessions.
func (st *sleepStore) contents(t *testing.T, nobodys bool, what string) map[string]map[stageID]int {
	out := map[string]map[stageID]int{}
	for _, s := range st.sessions {
		for _, p := range s.held {
			src := s.source
			if !s.synthesized {
				src = s.given
			}
			k := sourceKey(src)
			switch {
			case nobodys:
				k = ""
			case src.Name == "Lea's Apple Watch":
				k = "com.apple.health.W"
			}
			if out[k] == nil {
				out[k] = map[stageID]int{}
			}
			_, twice := out[k][p.id()]
			require.False(t, twice && !nobodys, "a stage stored twice, %s", what)
			out[k][p.id()] = p.DurationS
		}
	}
	return out
}

// requireFigures checks what the merged view gives at the end. A watch that is alone has all its sleep listed,
// once. And a night that no gap cuts is that of one source, of a watch when one has sleep.
func (st *sleepStore) requireFigures(t *testing.T, n inventedNights, keys func(a, b string) int, what string) {
	// The minutes awake are left out: a time in bed that holds nothing else has no sleep, and another empty one
	// can hide it.
	figures := func(ps []sleepStage) map[string]int {
		out := map[string]int{}
		for _, p := range ps {
			if p.Phase != model.SleepStageAwake {
				out[p.id().phase] += p.DurationS
			}
		}
		return out
	}
	var all, watch []sleepStage
	for _, s := range st.merged(keys) {
		all = append(all, s.held...)
		if src := cmp.Or(s.given, s.source); sleeps(s) && src.Name == "Lea's Apple Watch" {
			watch = append(watch, s.held...)
		}
	}
	var nights, watches []map[string]int
	for k, ps := range n.sources {
		if secondsAsleep(ps) == 0 {
			continue
		}
		nights = append(nights, figures(ps))
		if model.Worn("", "", ps[0].Source.Name) {
			watches = append(watches, figures(ps))
		}
		if _, nobodys := n.sources[""]; k == "com.apple.health.W" && !nobodys && len(n.sources["zzz"])+len(n.sources["com.apple.health.A"]) == 0 {
			require.Equal(t, secondsAsleep(ps), secondsAsleep(watch), "the sleep of the watch, "+what)
		}
	}
	if len(watches) > 0 {
		nights = watches
	}
	if n.once && len(nights) > 0 {
		require.Contains(t, nights, figures(all), "the merged view, "+what)
	}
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
