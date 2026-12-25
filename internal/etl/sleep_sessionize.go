// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Nights built from stage samples.
//
// Apple Health sends a night as separate samples: at most one "in bed" record,
// which the mapper turns into a session with no figures, and stage segments
// that name no session (modern watchOS often sends no in bed record at all).
// The SDK and the export converter file each sample under the local day it
// starts on, so a night that crosses midnight arrives in two uploads, processed
// in any order and possibly at the same time. writeSleepNights puts each night
// back together:
//
//   - the stages of each source, with the provider's sessions around them, are
//     grouped into nights: runs with no gap longer than sleepSessionGap. Two
//     sources never share a session built from stages;
//   - a time in bed without stages of its own (an anchor) takes the stages of
//     one source: the source that recorded the time in bed, when it has stages
//     in that night; else a source whose name holds "watch"; else the one with
//     the most time asleep; else the first name. A source with a time in bed
//     of its own is not taken by another one. The choice is written in the
//     session's metadata as "stages_source" and holds for the stages that come
//     later. Each stage goes to the anchor that contains it, or else to the
//     nearest one;
//   - every other source gets one session per night, built from its stages, that
//     starts at the first one: metadata "synthesized": true and the source's
//     name, identifier and time zone, and the source's key in the hash. A
//     session built earlier from part of the night is folded into it;
//   - a session stored before this rule holds stages and does not say whose: one
//     built from stages without a source, or a time in bed without
//     "stages_source". It takes the stages it already holds, so a file read
//     again adds nothing. The others go to their own source;
//   - a stage without a source goes to the time in bed of its night whatever
//     that one took, or else to a session built from such stages;
//   - every session that gained stages takes its figures from all of them, as
//     the Health app's time asleep does. A provider that sends stages without
//     their session reports no figures of its own.

// sleepSessionGap is the largest gap between two samples of the same night.
// watchOS emits stage segments roughly back to back; a larger gap starts a new
// night, or a nap.
const sleepSessionGap = time.Hour

// nightSession is a session that takes part in the night grouping.
type nightSession struct {
	id          int64
	hash        string
	start, end  time.Time
	synthesized bool // built from stages: folded into its night's session
	inBatch     bool

	source       model.SleepSource // what recorded it
	stagesSource string            // the key of the source an anchor took its stages from
	held         map[stageID]int   // the stages it already has, with their seconds
}

// metaStagesSource is the metadata key of nightSession.stagesSource.
const metaStagesSource = "stages_source"

// sourceKey tells the sources of stages apart, "" for a stage that names none.
// It is the stream key the merged view gives to the stored session
// (parentSource), so the two agree on what one source is. The device comes
// last: a watch application and Apple's own sleep both name the same watch.
func sourceKey(s model.SleepSource) string {
	return firstNonEmpty(s.BundleID, s.Name, s.Device)
}

// stageID is what makes two copies of a stage the same one.
type stageID struct {
	phase      string
	start, end int64 // microseconds, the grain Postgres keeps
}

func stageIDOf(phase string, start, end time.Time) stageID {
	if phase == model.SleepStageAsleep {
		phase = model.SleepStageLight // as older versions stored it
	}
	return stageID{phase, start.UnixMicro(), end.UnixMicro()}
}

// holds reports whether the session already has the stage p.
func (s *nightSession) holds(p model.SleepPhase) bool {
	_, ok := s.held[stageIDOf(p.Phase, p.StartDate, p.EndDate)]
	return ok
}

// sleepNight is one night: its sessions with a time in bed (anchors), the
// sessions built earlier from its stages, and the batch's stages.
type sleepNight struct {
	start, end time.Time
	anchors    []nightSession
	built      []nightSession
	stages     []model.SleepPhase
	fresh      bool // holds a stage or a session of this batch
}

// groupSleepNights groups stages and sessions into nights, in time order. A
// session id listed twice is kept once, at its first listing.
func groupSleepNights(stages []model.SleepPhase, sessions []nightSession) []sleepNight {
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
	for i, s := range sessions {
		if seen[s.id] {
			continue
		}
		seen[s.id] = true
		items = append(items, item{s.start, latest(s.start, s.end), -1, i})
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

// sleepPlan says where the stages of a batch go.
type sleepPlan struct {
	groups []sourceNights
	// held counts the stages their time in bed already has.
	held int
}

// sourceNights are the nights of one source, unknown for the stages that name
// none.
type sourceNights struct {
	source model.SleepSource
	nights []sleepNight
}

// planSleepNights applies the rules at the top of this file to the batch's
// stages and the sessions around them.
func planSleepNights(stages []model.SleepPhase, sessions []nightSession) sleepPlan {
	var plan sleepPlan
	var anchors []nightSession
	built := map[string][]nightSession{}
	sources := map[string]model.SleepSource{}
	seen := map[int64]bool{}
	for _, s := range sessions {
		if seen[s.id] {
			continue
		}
		seen[s.id] = true
		if !s.synthesized {
			anchors = append(anchors, s)
			continue
		}
		k := sourceKey(s.source)
		built[k], sources[k] = append(built[k], s), s.source
	}
	// before are the sessions that hold stages and do not say whose.
	var before []*nightSession
	for i := range anchors {
		if a := &anchors[i]; a.stagesSource == "" && len(a.held) > 0 {
			before = append(before, a)
		}
	}
	for i := range built[""] {
		before = append(before, &built[""][i])
	}

	own := map[string][]model.SleepPhase{}
place:
	for _, p := range stages {
		k := sourceKey(p.Source)
		if k != "" {
			for _, s := range before {
				if !s.holds(p) {
					continue
				}
				if s.synthesized {
					own[""] = append(own[""], p)
				} else {
					plan.held++
				}
				continue place
			}
		}
		own[k] = append(own[k], p)
		if _, known := sources[k]; !known {
			sources[k] = p.Source
		}
	}
	sources[""] = model.SleepSource{}
	keys := slices.Sorted(maps.Keys(sources))

	takeStages(anchors, keys, sources, own, built)
	for _, k := range keys {
		around := slices.Clone(built[k])
		for _, a := range anchors {
			if k == "" || a.stagesSource == k {
				around = append(around, a)
			}
		}
		plan.groups = append(plan.groups, sourceNights{sources[k], groupSleepNights(own[k], around)})
	}
	return plan
}

// takeStages sets the source each time in bed takes its stages from, for those
// that have none yet and hold no stage.
func takeStages(anchors []nightSession, keys []string, sources map[string]model.SleepSource,
	own map[string][]model.SleepPhase, built map[string][]nightSession) {
	// asleep is the time asleep of each source an anchor can take, in its night.
	asleep := map[int64]map[string]int{}
	for _, a := range anchors {
		asleep[a.id] = map[string]int{}
	}
	for _, k := range keys {
		for _, n := range groupSleepNights(own[k], slices.Concat(anchors, built[k])) {
			if len(n.stages) == 0 && len(n.built) == 0 {
				continue
			}
			ids := map[stageID]int{}
			for _, s := range n.built {
				maps.Copy(ids, s.held)
			}
			for _, p := range n.stages {
				ids[stageIDOf(p.Phase, p.StartDate, p.EndDate)] = p.DurationS
			}
			total := 0
			for id, seconds := range ids {
				if id.phase != model.SleepStageAwake {
					total += seconds
				}
			}
			// A source with a time in bed of its own that night is for that one.
			recorded := k != "" && slices.ContainsFunc(n.anchors, func(a nightSession) bool { return sourceKey(a.source) == k })
			for _, a := range n.anchors {
				if !recorded || sourceKey(a.source) == k {
					asleep[a.id][k] = total
				}
			}
		}
	}
	for i := range anchors {
		a := &anchors[i]
		night := asleep[a.id]
		if _, unknown := night[""]; unknown || a.stagesSource != "" || len(a.held) > 0 {
			continue
		}
		if k := sourceKey(a.source); k != "" {
			if _, ok := night[k]; ok {
				a.stagesSource = k
				continue
			}
		}
		best := ""
		for _, k := range keys {
			if _, ok := night[k]; !ok {
				continue
			}
			if best == "" || betterStages(sources[k], sources[best], night[k], night[best]) {
				best = k
			}
		}
		a.stagesSource = best
	}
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

var (
	// sleepNightLock serializes the night grouping of one user, so the two
	// uploads of one night, processed at the same time, build one session.
	sleepNightLock = `SELECT pg_advisory_xact_lock(hashtextextended('ohs_data.sleep_nights:' || $1, 0))`
	// sleepNightsAround lists the provider's stored sessions that reach into
	// [$4, $5]. Their source is in the metadata, which may be sealed: the rows
	// are opened in Go (openRows).
	sleepNightsAround = `SELECT id, content_hash, sealed, bedtime_start, coalesce(bedtime_end, bedtime_start) AS until,
		coalesce(synthesized, false) AS synthesized, metadata
		FROM ohs_data.sleep_sessions
		WHERE tenant_id = $1 AND user_id = $2 AND provider = $3
		  AND bedtime_start <= $5 AND coalesce(bedtime_end, bedtime_start) >= $4`
	// sleepPhasesTake removes the phases of a session built from stages, to be
	// written again under the session of their night. The phase and its
	// duration may be sealed: the rows are opened in Go (openRows).
	sleepPhasesTake = `DELETE FROM ohs_data.sleep_phases
		WHERE tenant_id = $1 AND user_id = $2 AND session_id = $3
		RETURNING content_hash, sealed, phase, start_date, end_date, duration_s`
	sleepSessionDrop = `DELETE FROM ohs_data.sleep_sessions
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3`
	sleepSessionExtend = `UPDATE ohs_data.sleep_sessions SET bedtime_end = $4
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND (bedtime_end IS NULL OR bedtime_end < $4)`
	// sleepStagesOf lists the stages of the sessions $3, for their figures.
	sleepStagesOf = `SELECT session_id, content_hash, sealed, phase, duration_s FROM ohs_data.sleep_phases
		WHERE tenant_id = $1 AND user_id = $2 AND session_id = ANY($3)`
	// sleepStagesHeld lists the stages of the sessions $3, to tell the ones a
	// batch brings again.
	sleepStagesHeld = `SELECT session_id, content_hash, sealed, phase, start_date, coalesce(end_date, start_date) AS until, duration_s
		FROM ohs_data.sleep_phases WHERE tenant_id = $1 AND user_id = $2 AND session_id = ANY($3)`
	sleepSessionsOf = `SELECT * FROM ohs_data.sleep_sessions
		WHERE tenant_id = $1 AND user_id = $2 AND id = ANY($3)`
)

// sleepFiguresFromStages sets the figures of the sessions ids that have stages
// from those stages: time asleep is the sum of deep, rem, light and asleep
// (sleep without a stage, which is in no stage figure). The stages and the sessions may be sealed, so the sums run in Go and each changed
// session is written back (rewriteRow).
func sleepFiguresFromStages(ctx context.Context, tx TxLike, sc scope, ids []int64) error {
	stages, err := collectRows(openRows(ctx, tx, sc.uv, tPhases, sleepStagesOf, []any{sc.tenant, sc.user, ids}))
	if err != nil {
		return fmt.Errorf("sleep figures from stages: %w", err)
	}
	type figures struct{ deep, rem, light, asleep, awake int64 }
	per := map[int64]*figures{}
	for _, p := range stages {
		id, _ := p.int("session_id")
		f := per[id]
		if f == nil {
			f = &figures{}
			per[id] = f
		}
		d, _ := p.int("duration_s")
		switch p.text("phase") {
		case model.SleepStageDeep:
			f.deep += d
		case model.SleepStageREM:
			f.rem += d
		case model.SleepStageLight:
			f.light += d
		case model.SleepStageAsleep:
			f.asleep += d
		case model.SleepStageAwake:
			f.awake += d
		}
	}
	if len(per) == 0 {
		return nil
	}
	withStages := make([]int64, 0, len(per))
	for id := range per {
		withStages = append(withStages, id)
	}
	sessions, err := collectRows(openRows(ctx, tx, sc.uv, tSleep, sleepSessionsOf, []any{sc.tenant, sc.user, withStages}))
	if err != nil {
		return fmt.Errorf("sleep figures from stages: %w", err)
	}
	for _, s := range sessions {
		id, _ := s.int("id")
		f := per[id]
		next := map[string]any{
			"total_sleep_seconds": f.deep + f.rem + f.light + f.asleep,
			"deep_sleep_seconds":  f.deep,
			"rem_sleep_seconds":   f.rem,
			"light_sleep_seconds": f.light,
			"awake_seconds":       f.awake,
		}
		changed := false
		for k, v := range next {
			if !sameValue(s[k], v) {
				s[k], changed = v, true
			}
		}
		// A stored clear row is converted even when its figures hold, as the
		// statement this replaces rewrote every session it touched.
		if !changed && (sc.uv == nil || s["sealed"] != nil) {
			continue
		}
		if err := rewriteRow(ctx, tx, sc, tSleep, s); err != nil {
			return fmt.Errorf("sleep figures from stages: %w", err)
		}
	}
	return nil
}

// writeSleepNights writes stages that name no session, and gathers the nights
// of the batch's sessions without figures (sessions), as the comment at the
// top of this file says.
func (w *Writer) writeSleepNights(ctx context.Context, tx TxLike, sc scope, stages []model.SleepPhase, sessions []nightSession, c Counts) error {
	if _, err := tx.Exec(ctx, sleepNightLock, sc.tenant.String()+"/"+sc.user.String()); err != nil {
		return fmt.Errorf("lock sleep nights: %w", err)
	}
	stored, err := storedNightSessions(ctx, tx, sc, stages, sessions)
	if err != nil {
		return err
	}
	batch := make(map[int64]bool, len(sessions))
	for _, s := range sessions {
		batch[s.id] = true
	}
	for i := range stored {
		stored[i].inBatch = batch[stored[i].id]
	}
	// The batch's sessions are written already, so stored has them, with what
	// an earlier batch gave them.
	plan := planSleepNights(stages, append(stored, sessions...))
	if plan.held > 0 {
		c.add(tPhases, 0, plan.held)
	}
	var touched []int64
	for _, g := range plan.groups {
		for _, n := range g.nights {
			if !n.fresh || (len(n.stages) == 0 && len(n.built) == 0) {
				continue
			}
			var ids []int64
			if len(n.anchors) > 0 {
				ids, err = w.fillNight(ctx, tx, sc, n, c)
			} else {
				ids, err = w.buildNight(ctx, tx, sc, g.source, n, c)
			}
			if err != nil {
				return err
			}
			for _, id := range ids {
				if key := sourceKey(g.source); key != "" && len(n.anchors) > 0 {
					if err := noteStagesSource(ctx, tx, sc, id, key); err != nil {
						return err
					}
				}
			}
			touched = append(touched, ids...)
		}
	}
	if len(touched) == 0 {
		return nil
	}
	return sleepFiguresFromStages(ctx, tx, sc, touched)
}

// storedNightSessions returns the provider's stored sessions within a gap of
// the batch's stages and sessions. The span widens with what it finds, since
// a stored night can reach further than the batch.
func storedNightSessions(ctx context.Context, tx TxLike, sc scope, stages []model.SleepPhase, sessions []nightSession) ([]nightSession, error) {
	var lo, hi time.Time
	widen := func(start, end time.Time) {
		if lo.IsZero() || start.Before(lo) {
			lo = start
		}
		hi = latest(latest(hi, start), end)
	}
	for _, p := range stages {
		widen(p.StartDate, p.EndDate)
	}
	for _, s := range sessions {
		widen(s.start, s.end)
	}
	var stored []nightSession
	for range 3 {
		wantLo, wantHi := lo, hi
		if err := convertLegacy(ctx, tx, sc, tSleep, `r.provider = $3 AND r.bedtime_start <= $5
			AND coalesce(r.bedtime_end, r.bedtime_start) >= $4`, sc.provider, lo.Add(-sleepSessionGap), hi.Add(sleepSessionGap)); err != nil {
			return nil, err
		}
		rows, err := collectRows(openRows(ctx, tx, sc.uv, tSleep, sleepNightsAround, []any{sc.tenant, sc.user, sc.provider,
			lo.Add(-sleepSessionGap), hi.Add(sleepSessionGap)}))
		if err != nil {
			return nil, fmt.Errorf("stored sleep nights: %w", err)
		}
		stored = make([]nightSession, len(rows))
		for i, r := range rows {
			s, md := &stored[i], r["metadata"]
			s.id, _ = r.int("id")
			s.hash = r.text("content_hash")
			s.start, _ = r["bedtime_start"].(time.Time)
			s.end, _ = r["until"].(time.Time)
			s.synthesized, _ = r["synthesized"].(bool)
			s.source = model.SleepSource{Name: textOf(metaText(md, "sourceName")), BundleID: textOf(metaText(md, "sourceBundleId")),
				Device: textOf(metaText(md, "device")), Zone: textOf(metaText(md, "timezone"))}
			s.stagesSource = textOf(metaText(md, metaStagesSource))
			widen(s.start, s.end)
		}
		if lo.Equal(wantLo) && hi.Equal(wantHi) {
			break
		}
	}
	return stored, heldStages(ctx, tx, sc, stored)
}

// heldStages sets the stages each stored session has.
func heldStages(ctx context.Context, tx TxLike, sc scope, stored []nightSession) error {
	if len(stored) == 0 {
		return nil
	}
	ids, at := make([]int64, len(stored)), make(map[int64]*nightSession, len(stored))
	for i := range stored {
		ids[i], at[stored[i].id] = stored[i].id, &stored[i]
	}
	for r, err := range openRows(ctx, tx, sc.uv, tPhases, sleepStagesHeld, []any{sc.tenant, sc.user, ids}) {
		if err != nil {
			return fmt.Errorf("stages of stored sleep nights: %w", err)
		}
		phase := r.text("phase")
		if phase == "in_bed" {
			continue
		}
		id, _ := r.int("session_id")
		start, _ := r["start_date"].(time.Time)
		end, _ := r["until"].(time.Time)
		seconds, _ := r.int("duration_s")
		s := at[id]
		if s.held == nil {
			s.held = map[stageID]int{}
		}
		s.held[stageIDOf(phase, start, end)] = int(seconds)
	}
	return nil
}

// noteStagesSource writes in the metadata of the time in bed id which source
// its stages come from.
func noteStagesSource(ctx context.Context, tx TxLike, sc scope, id int64, key string) error {
	rows, err := collectRows(openRows(ctx, tx, sc.uv, tSleep, sleepSessionsOf, []any{sc.tenant, sc.user, []int64{id}}))
	if err != nil {
		return fmt.Errorf("source of sleep stages: %w", err)
	}
	for _, r := range rows {
		if textOf(metaText(r["metadata"], metaStagesSource)) == key {
			continue
		}
		md := map[string]json.RawMessage{}
		if raw, ok := r["metadata"].(json.RawMessage); ok && len(raw) > 0 {
			if err := json.Unmarshal(raw, &md); err != nil {
				return fmt.Errorf("source of sleep stages: metadata of session %d: %w", id, err)
			}
		}
		if md == nil {
			md = map[string]json.RawMessage{}
		}
		if md[metaStagesSource], err = json.Marshal(key); err != nil {
			return fmt.Errorf("source of sleep stages: %w", err)
		}
		next, err := json.Marshal(md)
		if err != nil {
			return fmt.Errorf("source of sleep stages: %w", err)
		}
		r["metadata"] = json.RawMessage(next)
		if err := rewriteRow(ctx, tx, sc, tSleep, r); err != nil {
			return fmt.Errorf("source of sleep stages: %w", err)
		}
	}
	return nil
}

// fillNight writes a night that has a time in bed: each stage, and each stage
// of a session built earlier for the night, goes to its anchor. It returns the
// anchors that gained stages.
func (w *Writer) fillNight(ctx context.Context, tx TxLike, sc scope, n sleepNight, c Counts) ([]int64, error) {
	own := make([][]model.SleepPhase, len(n.anchors))
	for _, p := range n.stages {
		i := nearestSession(n.anchors, p)
		own[i] = append(own[i], p)
	}
	moved := make([][]model.SleepPhase, len(n.anchors))
	for _, b := range n.built {
		phases, err := takeBuiltSession(ctx, tx, sc, b.id)
		if err != nil {
			return nil, err
		}
		for _, p := range phases {
			i := nearestSession(n.anchors, p)
			moved[i] = append(moved[i], p)
		}
	}
	var touched []int64
	for i, a := range n.anchors {
		if len(own[i]) == 0 && len(moved[i]) == 0 {
			continue
		}
		if err := w.writeNightPhases(ctx, tx, sc, a.id, a.hash, own[i], moved[i], c); err != nil {
			return nil, err
		}
		touched = append(touched, a.id)
	}
	return touched, nil
}

// buildNight writes a night of source with no time in bed as one session that
// starts at the night's first stage: the one built earlier when it starts there, else a
// new one. The other sessions built for the night are folded into it.
func (w *Writer) buildNight(ctx context.Context, tx TxLike, sc scope, source model.SleepSource, n sleepNight, c Counts) ([]int64, error) {
	var target *nightSession
	for i := range n.built {
		if n.built[i].start.Equal(n.start) {
			target = &n.built[i]
			break
		}
	}
	if target == nil {
		identity := map[string]string{
			"user_id":       sc.user.String(),
			"provider":      sc.provider,
			"bedtime_start": n.start.UTC().Format(time.RFC3339Nano),
			"bedtime_end":   n.end.UTC().Format(time.RFC3339Nano),
		}
		if key := sourceKey(source); key != "" {
			identity["source"] = key
		}
		md := map[string]any{"synthesized": true}
		for k, v := range map[string]string{"sourceName": source.Name, "sourceBundleId": source.BundleID,
			"device": source.Device, MetadataTimezone: nightZone(source, n)} {
			if v != "" {
				md[k] = v
			}
		}
		s := nightSession{start: n.start, end: n.end, hash: sc.hash(model.ComputeContentHash(identity))}
		id, isNew, err := writeSleepSession(ctx, tx, sc, []any{
			sc.tenant, sc.user, sc.provider, sourceSlugOrProvider("", sc.provider), "", s.start, s.end,
			nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			s.hash, md, sc.capturedAt(),
		}, false)
		if err != nil {
			return nil, fmt.Errorf("insert sleep session: %w", err)
		}
		if isNew {
			c.add(tSleep, 1, 0)
		} else {
			c.add(tSleep, 0, 1)
		}
		s.id = id
		target = &s
	}
	var moved []model.SleepPhase
	for _, b := range n.built {
		if b.id == target.id {
			continue
		}
		phases, err := takeBuiltSession(ctx, tx, sc, b.id)
		if err != nil {
			return nil, err
		}
		moved = append(moved, phases...)
	}
	if err := w.writeNightPhases(ctx, tx, sc, target.id, target.hash, n.stages, moved, c); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, sleepSessionExtend, sc.tenant, sc.user, target.id, n.end); err != nil {
		return nil, fmt.Errorf("extend sleep session: %w", err)
	}
	return []int64{target.id}, nil
}

// nightZone is the time zone of a night built for source: that of its first
// stage that has one, else of a session folded into it.
func nightZone(source model.SleepSource, n sleepNight) string {
	if sourceKey(source) == "" {
		return ""
	}
	for _, p := range n.stages {
		if p.Source.Zone != "" {
			return p.Source.Zone
		}
	}
	for _, s := range n.built {
		if s.source.Zone != "" {
			return s.source.Zone
		}
	}
	return ""
}

// writeNightPhases writes the batch's stages (counted) and the stages moved
// from a folded session (already counted when they first landed) under one
// session.
func (w *Writer) writeNightPhases(ctx context.Context, tx TxLike, sc scope, id int64, hash string, stages, moved []model.SleepPhase, c Counts) error {
	if len(stages) > 0 {
		n, k, err := w.writeSleepPhases(ctx, tx, sc, id, hash, stages)
		if err != nil {
			return fmt.Errorf("insert sleep phases: %w", err)
		}
		c.add(tPhases, n, k)
	}
	if len(moved) > 0 {
		if _, _, err := w.writeSleepPhases(ctx, tx, sc, id, hash, moved); err != nil {
			return fmt.Errorf("move sleep phases: %w", err)
		}
	}
	return nil
}

// takeBuiltSession deletes a session built from stages and returns its phases.
func takeBuiltSession(ctx context.Context, tx TxLike, sc scope, id int64) ([]model.SleepPhase, error) {
	rows, err := collectRows(openRows(ctx, tx, sc.uv, tPhases, sleepPhasesTake, []any{sc.tenant, sc.user, id}))
	if err != nil {
		return nil, fmt.Errorf("take sleep phases: %w", err)
	}
	phases := make([]model.SleepPhase, len(rows))
	for i, r := range rows {
		d, _ := r.int("duration_s")
		phases[i] = model.SleepPhase{Phase: r.text("phase"), DurationS: int(d)}
		phases[i].StartDate, _ = r["start_date"].(time.Time)
		phases[i].EndDate, _ = r["end_date"].(time.Time)
	}
	if _, err := tx.Exec(ctx, sleepSessionDrop, sc.tenant, sc.user, id); err != nil {
		return nil, fmt.Errorf("drop sleep session: %w", err)
	}
	return phases, nil
}
