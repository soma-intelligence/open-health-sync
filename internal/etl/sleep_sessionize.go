// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Nights built from stage samples: reading and writing.
//
// writeSleepNights reads the stored nights around the stages of a batch, asks
// planSleepNights (sleep_plan.go, with the rules) what changes, and writes it:
//
//   - a session built from stages starts at the first one and ends at the last
//     one, with "synthesized": true, the name, the identifier and the time zone
//     of its source in its metadata, and the key of the source in its hash;
//   - a time in bed keeps its own times and metadata, and names the source of
//     its stages in "stages_source" and "stages_source_name";
//   - a session stored before the stages kept their source names the source
//     whose stages it took since in "stages_added" and "stages_source_name";
//   - every session whose stages changed takes its figures from all of them, as
//     the Health app's time asleep does. A provider that sends stages without
//     their session reports no figures of its own.

// The metadata keys that name the source of the stages of a session.
const (
	metaStagesSource     = "stages_source"      // the key of nightSession.given
	metaStagesAdded      = "stages_added"       // the key of nightSession.added
	metaStagesSourceName = "stages_source_name" // the name of either
)

var (
	// sleepNightLock serializes the night grouping of one user, so the two
	// uploads of one night, processed at the same time, build one session.
	sleepNightLock = `SELECT pg_advisory_xact_lock(hashtextextended('ohs_data.sleep_nights:' || $1, 0))`
	// sleepPhaseSpans gives the sessions with a phase in [$3, $4], and the
	// times of those phases: a time in bed can hold stages outside its own
	// times. A stage lasts less than a day.
	sleepPhaseSpans = `SELECT session_id, min(start_date), max(coalesce(end_date, start_date)) FROM ohs_data.sleep_phases
		WHERE tenant_id = $1 AND user_id = $2 AND start_date BETWEEN $3::timestamptz - interval '1 day' AND $4
		  AND coalesce(end_date, start_date) >= $3
		GROUP BY session_id`
	// sleepNightsAround selects the provider's sessions that reach into
	// [$4, $5], and those of the ids $6, on the alias r.
	sleepNightsAround = `r.provider = $3 AND r.bedtime_start BETWEEN $4::timestamptz - interval '36 hours' AND $5::timestamptz + interval '36 hours'
		AND ((r.bedtime_start <= $5 AND coalesce(r.bedtime_end, r.bedtime_start) >= $4) OR r.id = ANY($6))`
	// sleepNightsRead reads them. Their sources are in the metadata, which may
	// be sealed: the rows are opened in Go (openRows).
	sleepNightsRead = `SELECT id, content_hash, sealed, bedtime_start, coalesce(bedtime_end, bedtime_start) AS until,
		coalesce(synthesized, false) AS synthesized, total_sleep_seconds, metadata
		FROM ohs_data.sleep_sessions r WHERE r.tenant_id = $1 AND r.user_id = $2 AND ` + sleepNightsAround
	// sleepStagesRemove deletes the stages that left their session.
	sleepStagesRemove = `DELETE FROM ohs_data.sleep_phases
		WHERE tenant_id = $1 AND user_id = $2 AND content_hash = ANY($3)`
	sleepSessionDrop = `DELETE FROM ohs_data.sleep_sessions
		WHERE tenant_id = $1 AND user_id = $2 AND id = ANY($3)`
	sleepSessionEnd = `UPDATE ohs_data.sleep_sessions SET bedtime_end = $5
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND bedtime_start = $4`
	sleepSessionWorn = `UPDATE ohs_data.sleep_sessions SET worn = $5
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3 AND bedtime_start = $4`
	// sleepStagesOf lists the stages of the sessions $3, for their figures.
	sleepStagesOf = `SELECT session_id, content_hash, sealed, phase, duration_s FROM ohs_data.sleep_phases
		WHERE tenant_id = $1 AND user_id = $2 AND session_id = ANY($3)`
	// sleepStagesHeld lists the stages of the sessions $3 with their times.
	sleepStagesHeld = `SELECT session_id, content_hash, sealed, phase, start_date, end_date, duration_s
		FROM ohs_data.sleep_phases WHERE tenant_id = $1 AND user_id = $2 AND session_id = ANY($3)`
	sleepSessionsOf = `SELECT * FROM ohs_data.sleep_sessions
		WHERE tenant_id = $1 AND user_id = $2 AND id = ANY($3)`
	// sleepSessionsAt is sleepSessionsOf for sessions that start in [$4, $5],
	// so that the read goes through their chunks alone.
	sleepSessionsAt = sleepSessionsOf + ` AND bedtime_start BETWEEN $4 AND $5`
)

// writeSleepNights writes stages that name no session, and gathers the nights
// of the batch's sessions without figures (sessions), as the comment at the
// top of this file says.
func (w *Writer) writeSleepNights(ctx context.Context, tx TxLike, sc scope, stages []model.SleepPhase, sessions []nightSession, c Counts) error {
	if _, err := tx.Exec(ctx, sleepNightLock, sc.tenant.String()+"/"+sc.user.String()); err != nil {
		return fmt.Errorf("lock sleep nights: %w", err)
	}
	batch := make([]sleepStage, len(stages))
	for i, p := range stages {
		batch[i].SleepPhase = p
	}
	// The batch's sessions are written already, so stored has them, with what
	// an earlier batch gave them.
	stored, err := storedNightSessions(ctx, tx, sc, batch, sessions)
	if err != nil {
		return err
	}
	plan := planSleepNights(batch, stored)
	if plan.held > 0 {
		c.add(tPhases, 0, plan.held)
	}
	for i := range plan.sessions {
		if err := w.writePlanned(ctx, tx, sc, &plan.sessions[i], c); err != nil {
			return err
		}
	}
	if len(plan.remove) > 0 {
		if _, err := tx.Exec(ctx, sleepStagesRemove, sc.tenant, sc.user, plan.remove); err != nil {
			return fmt.Errorf("remove moved sleep stages: %w", err)
		}
	}
	if len(plan.drop) > 0 {
		if _, err := tx.Exec(ctx, sleepSessionDrop, sc.tenant, sc.user, plan.drop); err != nil {
			return fmt.Errorf("drop sleep sessions: %w", err)
		}
	}
	return settleSleepSessions(ctx, tx, sc, plan)
}

// writePlanned writes one session of the plan with the stages it gains: those
// of the batch are counted, those of another session were when they landed.
func (w *Writer) writePlanned(ctx context.Context, tx TxLike, sc scope, p *plannedSession, c Counts) error {
	if p.id == 0 {
		if err := buildSleepSession(ctx, tx, sc, &p.nightSession, c); err != nil {
			return err
		}
	} else if p.synthesized {
		if _, err := tx.Exec(ctx, sleepSessionEnd, sc.tenant, sc.user, p.id, p.start, p.end); err != nil {
			return fmt.Errorf("end sleep session: %w", err)
		}
	}
	if len(p.add) > 0 {
		n, k, err := w.writeSleepPhases(ctx, tx, sc, p.id, p.hash, p.add)
		if err != nil {
			return fmt.Errorf("insert sleep phases: %w", err)
		}
		c.add(tPhases, n, k)
	}
	if len(p.move) > 0 {
		if _, _, err := w.writeSleepPhases(ctx, tx, sc, p.id, p.hash, p.move); err != nil {
			return fmt.Errorf("move sleep phases: %w", err)
		}
	}
	return nil
}

// buildSleepSession inserts a session built from stages and sets its id and
// hash.
func buildSleepSession(ctx context.Context, tx TxLike, sc scope, s *nightSession, c Counts) error {
	identity := map[string]string{
		"user_id":       sc.user.String(),
		"provider":      sc.provider,
		"bedtime_start": s.start.UTC().Format(time.RFC3339Nano),
		"bedtime_end":   s.end.UTC().Format(time.RFC3339Nano),
	}
	if key := sourceKey(s.source); key != "" {
		identity["source"] = key
	}
	md := map[string]any{"synthesized": true}
	for k, v := range map[string]string{"sourceName": s.source.Name, "sourceBundleId": s.source.BundleID,
		"device": s.source.Device, MetadataTimezone: s.source.Zone,
		metaStagesAdded: sourceKey(s.added), metaStagesSourceName: s.added.Name} {
		if v != "" {
			md[k] = v
		}
	}
	s.hash = sc.hash(model.ComputeContentHash(identity))
	id, isNew, err := writeSleepSession(ctx, tx, sc, []any{
		sc.tenant, sc.user, sc.provider, sourceSlugOrProvider("", sc.provider), "", s.start, s.end,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		s.hash, md, sc.capturedAt(),
	}, false)
	if err != nil {
		return fmt.Errorf("insert sleep session: %w", err)
	}
	if isNew {
		c.add(tSleep, 1, 0)
	} else {
		c.add(tSleep, 0, 1)
	}
	s.id = id
	return nil
}

// settleSleepSessions gives the sessions the plan changed the figures of their
// stages (the time asleep is the sum of deep, rem, light and asleep, which is
// sleep without a stage and in no stage figure) and the source they are from.
// The times in bed the plan released lose both. The rows may be sealed, so the
// sums run in Go and each changed session is written back once.
func settleSleepSessions(ctx context.Context, tx TxLike, sc scope, plan sleepPlan) error {
	type figures struct{ deep, rem, light, asleep, awake int64 }
	per, notes := map[int64]*figures{}, map[int64]nightSession{}
	var ids []int64
	var from, to time.Time
	add := func(s nightSession) {
		if _, ok := notes[s.id]; !ok {
			ids = append(ids, s.id)
		}
		notes[s.id] = s
		if from.IsZero() || s.start.Before(from) {
			from = s.start
		}
		to = latest(to, s.start)
	}
	for _, p := range plan.sessions {
		add(p.nightSession)
		per[p.id] = &figures{}
	}
	for _, s := range plan.release {
		s.given = model.SleepSource{}
		add(s)
	}
	if len(ids) == 0 {
		return nil
	}
	for p, err := range openRows(ctx, tx, sc.uv, tPhases, sleepStagesOf, []any{sc.tenant, sc.user, ids}) {
		if err != nil {
			return fmt.Errorf("sleep figures from stages: %w", err)
		}
		id, _ := p.int("session_id")
		f := per[id]
		if f == nil {
			continue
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
	rows, err := collectRows(openRows(ctx, tx, sc.uv, tSleep, sleepSessionsAt, []any{sc.tenant, sc.user, ids, from, to}))
	if err != nil {
		return fmt.Errorf("sleep figures from stages: %w", err)
	}
	for _, r := range rows {
		id, _ := r.int("id")
		next := map[string]any{"total_sleep_seconds": nil, "deep_sleep_seconds": nil, "rem_sleep_seconds": nil,
			"light_sleep_seconds": nil, "awake_seconds": nil}
		if f := per[id]; f != nil {
			next = map[string]any{"total_sleep_seconds": f.deep + f.rem + f.light + f.asleep, "deep_sleep_seconds": f.deep,
				"rem_sleep_seconds": f.rem, "light_sleep_seconds": f.light, "awake_seconds": f.awake}
		}
		changed := false
		for k, v := range next {
			if !sameValue(r[k], v) {
				r[k], changed = v, true
			}
		}
		noted, err := noteStagesSource(r, notes[id])
		if err != nil {
			return fmt.Errorf("source of the stages of sleep session %d: %w", id, err)
		}
		// A stored clear row is converted even when its figures hold.
		if !changed && !noted && (sc.uv == nil || r["sealed"] != nil) {
			continue
		}
		if err := rewriteRow(ctx, tx, sc, tSleep, r); err != nil {
			return fmt.Errorf("sleep figures from stages: %w", err)
		}
		if noted {
			// rewriteRow leaves the promoted columns as they are.
			if _, err := tx.Exec(ctx, sleepSessionWorn, sc.tenant, sc.user, id, r["bedtime_start"], parentWorn(r["metadata"])); err != nil {
				return fmt.Errorf("sleep session worn: %w", err)
			}
		}
	}
	return nil
}

// noteStagesSource writes in the metadata of the stored session r which source
// its stages come from, and reports whether that changed it.
func noteStagesSource(r Row, s nightSession) (bool, error) {
	want := map[string]string{metaStagesSource: sourceKey(s.given), metaStagesAdded: sourceKey(s.added),
		metaStagesSourceName: firstNonEmpty(s.given.Name, s.added.Name)}
	changed := false
	for k, v := range want {
		changed = changed || textOf(metaText(r["metadata"], k)) != v
	}
	if !changed {
		return false, nil
	}
	md := map[string]json.RawMessage{}
	if raw, ok := r["metadata"].(json.RawMessage); ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &md); err != nil {
			return false, err
		}
	}
	if md == nil {
		md = map[string]json.RawMessage{}
	}
	for k, v := range want {
		delete(md, k)
		if v == "" {
			continue
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return false, err
		}
		md[k] = raw
	}
	next, err := json.Marshal(md)
	if err != nil {
		return false, err
	}
	r["metadata"] = json.RawMessage(next)
	return true, nil
}

// storedNightSessions returns the provider's stored sessions of the nights of
// the batch's stages and sessions, with their stages. The span it reads widens
// with what it finds, since a stored night can reach further than the batch.
func storedNightSessions(ctx context.Context, tx TxLike, sc scope, stages []sleepStage, sessions []nightSession) ([]nightSession, error) {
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
	batch := make(map[int64]bool, len(sessions))
	for _, s := range sessions {
		widen(s.start, s.end)
		batch[s.id] = true
	}
	var stored []nightSession
	for {
		wantLo, wantHi := lo, hi
		from, to := lo.Add(-sleepSessionGap), hi.Add(sleepSessionGap)
		spans, holders, err := phaseSpans(ctx, tx, sc, from, to)
		if err != nil {
			return nil, err
		}
		around := []any{sc.provider, from, to, holders}
		if err := convertLegacy(ctx, tx, sc, tSleep, sleepNightsAround, around...); err != nil {
			return nil, err
		}
		rows, err := collectRows(openRows(ctx, tx, sc.uv, tSleep, sleepNightsRead, append([]any{sc.tenant, sc.user}, around...)))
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
			s.inBatch = batch[s.id]
			_, figures := r.int("total_sleep_seconds")
			s.bare = !figures
			s.from, s.to = spans[s.id].from, spans[s.id].to
			s.source = model.SleepSource{Name: textOf(metaText(md, "sourceName")), BundleID: textOf(metaText(md, "sourceBundleId")),
				Device: textOf(metaText(md, "device")), Zone: textOf(metaText(md, MetadataTimezone))}
			name := textOf(metaText(md, metaStagesSourceName))
			s.given = notedSource(textOf(metaText(md, metaStagesSource)), name)
			s.added = notedSource(textOf(metaText(md, metaStagesAdded)), name)
			widen(s.span())
		}
		if lo.Equal(wantLo) && hi.Equal(wantHi) {
			break
		}
	}
	// A long batch can have few nights in its span: the others are left alone.
	var near []nightSession
	for _, n := range groupSleepNights(stages, stored) {
		if n.fresh {
			near = append(append(near, n.anchors...), n.built...)
		}
	}
	return near, heldStages(ctx, tx, sc, near)
}

// notedSource is the source a session's metadata names by its key and name.
func notedSource(key, name string) model.SleepSource {
	switch key {
	case "":
		return model.SleepSource{}
	case name:
		return model.SleepSource{Name: name}
	}
	return model.SleepSource{Name: name, BundleID: key}
}

type timeSpan struct{ from, to time.Time }

// phaseSpans returns the times of the phases that reach into [from, to] by
// session, and the ids of those sessions.
func phaseSpans(ctx context.Context, tx TxLike, sc scope, from, to time.Time) (map[int64]timeSpan, []int64, error) {
	rows, err := tx.Query(ctx, sleepPhaseSpans, sc.tenant, sc.user, from, to)
	if err != nil {
		return nil, nil, fmt.Errorf("sessions of stored sleep stages: %w", err)
	}
	spans, ids := map[int64]timeSpan{}, []int64{}
	var id int64
	var span timeSpan
	if _, err := pgx.ForEachRow(rows, []any{&id, &span.from, &span.to}, func() error {
		spans[id], ids = span, append(ids, id)
		return nil
	}); err != nil {
		return nil, nil, fmt.Errorf("sessions of stored sleep stages: %w", err)
	}
	return spans, ids, nil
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
		p := sleepStage{hash: r.text("content_hash")}
		if p.Phase = r.text("phase"); p.Phase == "in_bed" {
			continue
		}
		p.session, _ = r.int("session_id")
		p.StartDate, _ = r["start_date"].(time.Time)
		p.EndDate, _ = r["end_date"].(time.Time)
		seconds, _ := r.int("duration_s")
		p.DurationS = int(seconds)
		s := at[p.session]
		p.Source = s.source
		if !s.synthesized {
			p.Source = s.given
			p.Source.Zone = s.source.Zone
		}
		s.held = append(s.held, p)
		if s.from.IsZero() || p.StartDate.Before(s.from) {
			s.from = p.StartDate
		}
		s.to = latest(s.to, latest(p.StartDate, p.EndDate))
	}
	return nil
}
