// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Nights built from stage samples: where each stage goes.
//
// Apple Health sends a night as separate samples: "in bed" records, which the
// mapper turns into sessions with no figures (times in bed), and stage segments
// that name no session. Several applications can score one night, and the
// samples come in any number of uploads, in any order. The goal: the merged
// view (api/read/merge.go) counts one source per night, the watch when there is
// one, and counts it once. The view goes by the times of the sessions, not by
// those of the stages, so where the stages are kept decides what it adds up.
//
// planSleepNights computes the whole night again from what is stored and what
// the batch brings, and says what to change. The rules:
//
//  1. A night is a run of samples, of all sources, with no gap longer than
//     sleepSessionGap. A source is a bundle, else a name, else a device. In one
//     night a name without a bundle (an export) is the one bundle of that name;
//     when two bundles have the name, it stays a source of its own.
//  2. The stages of a source are in the times in bed it was given, each in the
//     one that contains it or else in the nearest, or in sessions built from
//     them, one per run; never in both. Two sources never share a session. Of
//     two times in bed that match in the merged view, one alone holds stages:
//     the one the source recorded itself, else the longest.
//  3. All times in bed of a night are given the same source: the one another
//     time in bed holds already, else the one that recorded a time in bed, else
//     a watch, else the one with the most time asleep, else the first name.
//     What a time in bed was given stays when other sources come later.
//  4. Rule 3 yields to the goal. When the view would add up two sources, the
//     times in bed of the night are given a source anew, and when that does not
//     help either, none: every source then has its built sessions.
//  5. A session stored before the stages kept their source holds stages and
//     does not say whose. It keeps them, and a copy of one of them is not
//     stored again. It also takes the stages that follow, when a single source
//     brings them and none overlaps a stage it holds; from then on, those of
//     that source alone. In such a night no other time in bed is given a source.
//  6. A stage without a source goes to any time in bed of its night, or else to
//     a built session of such stages.
//
// Rules 1 to 4 depend on the content of the night and on what its times in bed
// were given, not on how the uploads were cut. The rest of the work, reading
// and writing, is in sleep_sessionize.go.

// sleepSessionGap is the largest gap between two samples of the same night.
// watchOS emits stage segments roughly back to back; a larger gap starts a new
// night, or a nap.
const sleepSessionGap = time.Hour

// sleepStage is a stage of the batch or a stored one.
type sleepStage struct {
	model.SleepPhase
	hash    string // the stored content hash, "" for a stage of the batch
	session int64  // the session that holds it
}

// nightSession is a session that takes part in the night grouping.
type nightSession struct {
	id          int64
	hash        string
	start, end  time.Time
	synthesized bool // built from stages
	inBatch     bool
	// from and to are the first and last instants of its phases, which can
	// lie outside its times; zero when not read.
	from, to time.Time

	source model.SleepSource // what recorded it, or wrote its stages when it is built
	given  model.SleepSource // the source whose stages a time in bed holds
	added  model.SleepSource // the source rule 5 added to stages of unknown source
	held   []sleepStage      // the stages it has
	bare   bool              // it has no time asleep
}

// unknown reports whether the session holds stages and does not say whose.
func (s *nightSession) unknown() bool {
	if s.synthesized {
		return sourceKey(s.source) == ""
	}
	return len(s.held) > 0 && sourceKey(s.given) == ""
}

// span is the time the session takes in its night, with its stages.
func (s *nightSession) span() (from, to time.Time) {
	from, to = s.start, latest(s.start, s.end)
	if !s.from.IsZero() && s.from.Before(from) {
		from = s.from
	}
	return from, latest(to, s.to)
}

// sourceKey tells the sources of stages apart, "" for a stage that names none.
// It follows the stream key of the merged view (parentSource), with one
// difference: a source known by its device alone is a source here, and has no
// name there. The device comes last, since a watch application and Apple's own
// sleep both name the same watch.
func sourceKey(s model.SleepSource) string {
	return firstNonEmpty(s.BundleID, s.Name, s.Device)
}

// stageID is what makes two copies of a stage the same one: an export gives
// whole seconds where the SDK gives milliseconds.
type stageID struct {
	phase      string
	start, end int64 // seconds
}

func (s *sleepStage) id() stageID {
	phase := s.Phase
	if phase == model.SleepStageAsleep {
		phase = model.SleepStageLight // as older versions stored it
	}
	return stageID{phase, s.StartDate.Unix(), latest(s.StartDate, s.EndDate).Unix()}
}

// sleepNight is one night: its times in bed (anchors), the sessions built from
// stages, and the stages.
type sleepNight struct {
	start, end time.Time
	anchors    []nightSession
	built      []nightSession
	stages     []sleepStage
	fresh      bool // holds a stage given to groupSleepNights or a session of this batch
}

// groupSleepNights groups stages and sessions into nights, in time order. A
// session id listed twice is kept once, at its first listing.
func groupSleepNights(stages []sleepStage, sessions []nightSession) []sleepNight {
	type item struct {
		start, end time.Time
		stage      int // index in stages, or -1
		session    int // index in sessions, or -1
	}
	items := make([]item, 0, len(stages)+len(sessions))
	for i, p := range stages {
		items = append(items, item{p.StartDate, latest(p.StartDate, p.EndDate), i, -1})
	}
	seen := make(map[int64]bool, len(sessions))
	for i := range sessions {
		if seen[sessions[i].id] {
			continue
		}
		seen[sessions[i].id] = true
		from, to := sessions[i].span()
		items = append(items, item{from, to, -1, i})
	}
	sort.SliceStable(items, func(a, b int) bool { return items[a].start.Before(items[b].start) })

	var nights []sleepNight
	for _, it := range items {
		if len(nights) == 0 || it.start.Sub(nights[len(nights)-1].end) > sleepSessionGap {
			nights = append(nights, sleepNight{start: it.start, end: it.end})
		}
		n := &nights[len(nights)-1]
		n.end = latest(n.end, it.end)
		if it.stage >= 0 {
			n.stages = append(n.stages, stages[it.stage])
			n.fresh = true
			continue
		}
		s := sessions[it.session]
		if s.synthesized {
			n.built = append(n.built, s)
		} else {
			n.anchors = append(n.anchors, s)
		}
		n.fresh = n.fresh || s.inBatch
	}
	return nights
}

// sleepPlan is what a batch changes in the stored nights.
type sleepPlan struct {
	// sessions gain or lose stages, or have no figures yet.
	sessions []plannedSession
	// remove are the content hashes of the stored stages that leave their
	// session: moved ones and second copies.
	remove []string
	// drop are the built sessions left without a stage, release the times in
	// bed left without one: they have no figures and no source any more.
	drop    []int64
	release []nightSession
	// held counts the stages of the batch that are stored already.
	held int
}

// plannedSession is a session that changes: a stored one, or one to build
// (id 0) with the times and the sources it has here.
type plannedSession struct {
	nightSession
	add  []model.SleepPhase // stages of the batch
	move []model.SleepPhase // stages of other sessions
}

// planSleepNights applies the rules at the top of this file to the stages of a
// batch and the sessions around them.
func planSleepNights(stages []sleepStage, sessions []nightSession) sleepPlan {
	var plan sleepPlan
	for _, n := range groupSleepNights(stages, sessions) {
		if n.fresh {
			planNight(n, &plan)
		}
	}
	return plan
}

// sourceNames says which bundle a name without one stands for in a night, ""
// when two bundles have it.
type sourceNames map[string]string

func (m sourceNames) learn(s model.SleepSource) {
	if s.Name == "" || s.BundleID == "" {
		return
	}
	if b, ok := m[s.Name]; ok && b != s.BundleID {
		m[s.Name] = ""
		return
	}
	m[s.Name] = s.BundleID
}

func (m sourceNames) key(s model.SleepSource) string {
	if s.BundleID == "" && s.Name != "" && m[s.Name] != "" {
		return m[s.Name]
	}
	return sourceKey(s)
}

// nightSources are the sources of a night and their stages, by key; "" is the
// key of the stages without a source.
type nightSources struct {
	names  sourceNames
	of     map[string]model.SleepSource
	stages map[string][]sleepStage
	// unknown says that the night has stages of unknown source: rule 5 or 6.
	unknown bool
	// added is the source rule 5 adds to the sessions of unknown source.
	added model.SleepSource
}

// know records what s says of the source k: the first name, and the bundle
// when a copy without one came first.
func (ns *nightSources) know(k string, s model.SleepSource) {
	if s.BundleID == "" && s.Name != "" && ns.names[s.Name] == k {
		s.BundleID = k // the name stands for it
	}
	cur, ok := ns.of[k]
	switch {
	case !ok:
		ns.of[k] = s
		return
	case cur.BundleID == "":
		cur.BundleID = s.BundleID
	}
	if cur.Name == "" {
		cur.Name = s.Name
	}
	ns.of[k] = cur
}

// sourcesOf sorts the stages of a night by source, the stored ones first, and
// leaves out those of the batch that are stored already, which it counts.
func sourcesOf(n sleepNight) (ns nightSources, held int) {
	ns = nightSources{names: sourceNames{}, of: map[string]model.SleepSource{"": {}}, stages: map[string][]sleepStage{}}
	for _, s := range slices.Concat(n.anchors, n.built) {
		ns.names.learn(s.source)
		ns.names.learn(s.given)
		ns.names.learn(s.added)
	}
	for _, p := range n.stages {
		ns.names.learn(p.Source)
	}

	// has are the stages stored for each source, unknown those of a session
	// that does not say whose they are, named those of each source name.
	has, named := map[string]map[stageID]bool{}, map[string]map[stageID]bool{}
	note := func(m map[string]map[stageID]bool, k string, id stageID) {
		if m[k] == nil {
			m[k] = map[stageID]bool{}
		}
		m[k][id] = true
	}
	unknown, all := map[stageID]bool{}, map[stageID]bool{}
	var before []*nightSession // the sessions that do not say whose stages they hold
	sessions := slices.Concat(n.anchors, n.built)
	for i := range sessions {
		s := &sessions[i]
		if s.unknown() {
			before = append(before, s)
			for _, p := range s.held {
				unknown[p.id()], all[p.id()] = true, true
				if s.synthesized {
					ns.stages[""] = append(ns.stages[""], p)
				}
			}
			continue
		}
		src := s.source
		if !s.synthesized {
			src = s.given
		}
		k := ns.names.key(src)
		if k == "" {
			continue // a time in bed without stages
		}
		ns.know(k, src)
		for _, p := range s.held {
			ns.stages[k] = append(ns.stages[k], p)
			all[p.id()] = true
			note(has, k, p.id())
			note(named, src.Name, p.id())
		}
	}

	fresh := map[string][]sleepStage{}
	for _, p := range n.stages {
		k, id := ns.names.key(p.Source), p.id()
		ns.know(k, p.Source)
		// A name of two bundles is a source of its own, but either of them can hold the stage already.
		if unknown[id] || has[k][id] || (k == "" && all[id]) ||
			(p.Source.BundleID == "" && p.Source.Name != "" && named[p.Source.Name][id]) {
			held++
			continue
		}
		note(has, k, id)
		fresh[k] = append(fresh[k], p)
	}
	if k, ok := ns.adds(before, fresh); ok {
		ns.added = ns.of[k]
		ns.stages[""] = append(ns.stages[""], fresh[k]...)
		delete(fresh, k)
	}
	for k, ps := range fresh {
		ns.stages[k] = append(ns.stages[k], ps...)
	}
	ns.unknown = len(before) > 0 || len(ns.stages[""]) > 0
	return ns, held
}

// adds returns the source whose new stages the sessions before of unknown
// source take (rule 5), if any.
func (ns *nightSources) adds(before []*nightSession, fresh map[string][]sleepStage) (string, bool) {
	var k string
	for f := range fresh {
		if f == "" {
			continue
		}
		if k != "" {
			return "", false
		}
		k = f
	}
	if k == "" || len(ns.stages[k]) > 0 {
		return "", false
	}
	holds := false
	for _, s := range before {
		if a := ns.names.key(s.added); a != "" && a != k {
			return "", false
		}
		for _, h := range s.held {
			holds = true
			for _, p := range fresh[k] {
				if p.StartDate.Before(h.EndDate) && h.StartDate.Before(p.EndDate) {
					return "", false
				}
			}
		}
	}
	return k, holds
}

// target is a session as the rules want it.
type target struct {
	key    string // of the source of its stages
	anchor *nightSession
	start  time.Time
	end    time.Time
	stages []sleepStage
}

// planNight adds to plan what changes in the night n.
func planNight(n sleepNight, plan *sleepPlan) {
	ns, held := sourcesOf(n)
	plan.held += held

	given := make([]string, len(n.anchors)) // the source each time in bed has
	for i := range n.anchors {
		if !n.anchors[i].unknown() {
			given[i] = ns.names.key(n.anchors[i].given)
		}
	}
	if ns.unknown {
		ns.change(n, ns.layout(n, given), plan)
		return
	}
	none := make([]string, len(given))
	var best []target
	least := math.MaxInt
	for _, choice := range [][]string{ns.choose(n, given), ns.choose(n, none), none} {
		ts := ns.layout(n, choice)
		if extra := ns.countedTwice(ts); extra < least {
			best, least = ts, extra
		}
		if least == 0 {
			break
		}
	}
	ns.change(n, best, plan)
}

// choose gives a source to the times in bed that have none in given (rule 3).
func (ns *nightSources) choose(n sleepNight, given []string) []string {
	asleep := map[string]int{}
	for k, ps := range ns.stages {
		for _, p := range ps {
			if p.Phase != model.SleepStageAwake {
				asleep[k] += p.DurationS
			}
		}
	}
	best := func(keys []string) string {
		pick := ""
		for _, k := range keys {
			if k != "" && len(ns.stages[k]) > 0 && (pick == "" || betterStages(ns.of[k], ns.of[pick], asleep[k], asleep[pick])) {
				pick = k
			}
		}
		return pick
	}
	var own []string
	for _, a := range n.anchors {
		own = append(own, ns.names.key(a.source))
	}
	k := cmp.Or(best(given), best(own), best(slices.Sorted(maps.Keys(ns.stages))))
	out := slices.Clone(given)
	for i := range out {
		if out[i] == "" {
			out[i] = k
		}
	}
	return out
}

// betterStages reports whether a time in bed takes the stages of a before
// those of b, the seconds being their time asleep.
func betterStages(a, b model.SleepSource, aSeconds, bSeconds int) bool {
	if aw, bw := namesWatch(a.Name), namesWatch(b.Name); aw != bw {
		return aw
	}
	if aSeconds != bSeconds {
		return aSeconds > bSeconds
	}
	return firstNonEmpty(a.Name, sourceKey(a)) < firstNonEmpty(b.Name, sourceKey(b))
}

// layout puts every stage in a session, given the source of each time in bed
// (rules 2 and 6). The stages a time in bed holds without saying whose stay.
func (ns *nightSources) layout(n sleepNight, given []string) []target {
	var out []target
	for _, k := range slices.Sorted(maps.Keys(ns.stages)) {
		var beds []nightSession
		for i, a := range n.anchors {
			if k == "" || given[i] == k {
				beds = append(beds, a)
			}
		}
		beds = ns.holders(k, beds)
		for _, g := range groupSleepNights(ns.stages[k], beds) {
			if len(g.stages) == 0 {
				continue
			}
			if len(g.anchors) == 0 {
				out = append(out, target{key: k, start: g.start, end: g.end, stages: g.stages})
				continue
			}
			in := make([][]sleepStage, len(g.anchors))
			for _, p := range g.stages {
				i := nearestSession(g.anchors, p.SleepPhase)
				in[i] = append(in[i], p)
			}
			for i := range g.anchors {
				if a := &g.anchors[i]; len(in[i]) > 0 {
					out = append(out, target{key: k, anchor: a, start: a.start, end: latest(a.start, a.end), stages: in[i]})
				}
			}
		}
	}
	return out
}

// holders are the times in bed that hold the stages of the source k: of those
// that match in the merged view, which lists one of them, a single one.
func (ns *nightSources) holders(k string, beds []nightSession) []nightSession {
	rank := func(s nightSession) int {
		if (k == "" && len(s.held) > 0) || (k != "" && ns.names.key(s.source) == k) {
			return 0
		}
		return 1
	}
	sorted := slices.Clone(beds)
	slices.SortStableFunc(sorted, func(a, b nightSession) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(b.end.Sub(b.start), a.end.Sub(a.start)),
			a.start.Compare(b.start), cmp.Compare(a.id, b.id))
	})
	var out []nightSession
	for _, s := range sorted {
		if !slices.ContainsFunc(out, func(o nightSession) bool { return sameNight(s.start, s.end, o.start, o.end) }) {
			out = append(out, s)
		}
	}
	return out
}

// sameNight is the test of the merged view: two sessions match when they share
// at least half of the shorter one.
func sameNight(aStart, aEnd, bStart, bEnd time.Time) bool {
	aEnd, bEnd = latest(aStart, aEnd), latest(bStart, bEnd)
	end := aEnd
	if bEnd.Before(end) {
		end = bEnd
	}
	shared := end.Sub(latest(aStart, bStart))
	shorter := min(aEnd.Sub(aStart), bEnd.Sub(bStart))
	return shared >= 0 && shared.Seconds() >= fusion.RuleFor(fusion.MetricSleep).MinShare*shorter.Seconds()
}

// countedTwice is how many seconds of stages the merged view would list beside
// those of the source it prefers. A watch's sessions rank first; which of two
// other sources ranks first is not known here, so each has to cover the other.
func (ns *nightSources) countedTwice(ts []target) int {
	by := map[string][]target{}
	var watches, others []string
	for _, t := range ts {
		if by[t.key] == nil {
			if namesWatch(ns.of[t.key].Name) {
				watches = append(watches, t.key)
			} else {
				others = append(others, t.key)
			}
		}
		by[t.key] = append(by[t.key], t)
	}
	// beside counts the stages of a in the sessions that match none of b.
	beside := func(a, b []target) int {
		n := 0
		for _, t := range a {
			if slices.ContainsFunc(b, func(o target) bool { return sameNight(t.start, t.end, o.start, o.end) }) {
				continue
			}
			for _, p := range t.stages {
				n += p.DurationS
			}
		}
		return n
	}
	first, sum := watches, 0
	if len(watches) == 0 {
		first = others
	} else {
		var worn []target
		for _, k := range watches {
			worn = append(worn, by[k]...)
		}
		for _, k := range others {
			sum += beside(by[k], worn)
		}
	}
	for i, a := range first {
		for _, b := range first[i+1:] {
			sum += beside(by[a], by[b]) + beside(by[b], by[a])
		}
	}
	return sum
}

// change adds to plan what takes the stored night n to the sessions ts.
func (ns *nightSources) change(n sleepNight, ts []target, plan *sleepPlan) {
	kept, left := map[int64]bool{}, map[int64]bool{} // sessions in ts, and those that lose a stage
	sent := map[stageID]bool{}                       // by the batch
	for _, p := range n.stages {
		sent[p.id()] = true
	}
	var changed []plannedSession
	same := map[int64]plannedSession{} // the sessions of ts without a change
	for _, t := range ts {
		p, dirty := ns.session(n, t, kept)
		if p.id != 0 {
			kept[p.id] = true
		}
		// The copy the session has comes first: it stays, the others go.
		slices.SortStableFunc(t.stages, func(a, b sleepStage) int {
			mine := func(s sleepStage) int {
				switch {
				case s.hash == "":
					return 2
				case s.session != p.id:
					return 1
				}
				return 0
			}
			return cmp.Compare(mine(a), mine(b))
		})
		seen := map[stageID]bool{}
		for _, s := range t.stages {
			// The stages without a source can be those of two applications
			// that agree on one: they all stay.
			second := t.key != "" && seen[s.id()]
			seen[s.id()] = true
			switch {
			case s.hash == "":
				p.add = append(p.add, s.SleepPhase)
			case second:
				plan.remove = append(plan.remove, s.hash)
				left[s.session] = true
			case s.session != p.id:
				p.move = append(p.move, s.SleepPhase)
				plan.remove = append(plan.remove, s.hash)
				left[s.session] = true
			}
		}
		if dirty || len(p.add) > 0 || len(p.move) > 0 || p.bare {
			changed = append(changed, p)
		} else {
			same[p.id] = p
		}
	}
	for _, s := range slices.Concat(n.anchors, n.built) {
		if !left[s.id] {
			// Stages stored with their session, sent again on their own: they give it its figures.
			if s.bare && !kept[s.id] && slices.ContainsFunc(s.held, func(p sleepStage) bool { return sent[p.id()] }) {
				changed = append(changed, plannedSession{nightSession: s})
			}
			continue
		}
		p, stays := same[s.id]
		switch {
		case stays:
			changed = append(changed, p) // its figures change
		case kept[s.id]:
		case s.synthesized:
			plan.drop = append(plan.drop, s.id)
		default:
			plan.release = append(plan.release, s)
		}
	}
	plan.sessions = append(plan.sessions, changed...)
}

// session is the session that holds the stages of t: the time in bed, the
// session built earlier from the same first stage, or a new one. It has the
// sources and the end it should have, and dirty says that the stored one has
// others. used are the sessions taken already.
func (ns *nightSources) session(n sleepNight, t target, used map[int64]bool) (p plannedSession, dirty bool) {
	src := ns.of[t.key]
	if t.anchor != nil {
		p.nightSession = *t.anchor
		if t.key != "" {
			src = model.SleepSource{Name: src.Name, BundleID: src.BundleID, Device: src.Device}
			dirty = sourceKey(p.given) != t.key || p.given.Name != src.Name
			p.given = src
		}
	} else {
		var prior *nightSession
		for i := range n.built {
			b := &n.built[i]
			if sourceKey(b.source) == t.key && !used[b.id] && b.start.UnixMicro() == t.start.UnixMicro() {
				prior = b
				break
			}
		}
		if prior != nil {
			p.nightSession = *prior
			dirty = p.end.UnixMicro() != t.end.UnixMicro()
			p.end = t.end
		} else {
			src.Zone = ""
			for _, s := range t.stages {
				if src.Zone = s.Source.Zone; src.Zone != "" {
					break
				}
			}
			p.nightSession = nightSession{start: t.start, end: t.end, synthesized: true, source: src}
			if t.key == "" {
				p.source = model.SleepSource{}
				for _, b := range n.built { // folded into this one
					if b.unknown() && sourceKey(b.added) != "" {
						p.added = b.added
					}
				}
			}
			dirty = true
		}
	}
	if t.key == "" && sourceKey(ns.added) != "" && sourceKey(p.added) == "" &&
		slices.ContainsFunc(t.stages, func(s sleepStage) bool { return s.hash == "" && ns.names.key(s.Source) == ns.names.key(ns.added) }) {
		p.added, dirty = model.SleepSource{Name: ns.added.Name, BundleID: ns.added.BundleID, Device: ns.added.Device}, true
	}
	return p, dirty
}

// nearestSession returns the index of the session that contains the phase,
// within sleepPhaseAttachTolerance, or else of the closest one in time.
func nearestSession(sessions []nightSession, p model.SleepPhase) int {
	best, bestGap := 0, time.Duration(math.MaxInt64)
	for i, s := range sessions {
		if !p.StartDate.Before(s.start.Add(-sleepPhaseAttachTolerance)) &&
			!p.EndDate.After(s.end.Add(sleepPhaseAttachTolerance)) {
			return i
		}
		var gap time.Duration
		switch {
		case p.EndDate.Before(s.start):
			gap = s.start.Sub(p.EndDate)
		case p.StartDate.After(s.end):
			gap = p.StartDate.Sub(s.end)
		}
		if gap < bestGap {
			best, bestGap = i, gap
		}
	}
	return best
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
