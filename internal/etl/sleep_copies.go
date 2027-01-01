// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Copies of one night, with stages and without.
//
// A provider can send a Replaceable night twice: once with its stages, once
// saying only that the person slept (Health Connect, when an application
// rewrites its record). The newer copy gives the times of the night, and
// takesStages decides where its stages come from. It is asked in three places:
// a new copy without stages against the stored one (keepStoredStages), a stale
// copy with stages against the newer stored one (giveStages), and the two
// copies inside one upload (settleCopies). The result is then the same
// whichever copy is processed first.

// nightCopy is what one copy of a night says.
type nightCopy struct {
	start, end time.Time // the time in bed
	// from and to are the start of its first phase and the end of its last
	// one, zero when it has no phase.
	from, to time.Time
	figures  stageFigures
}

// stageFigures are the sleep figures of a night, in seconds.
type stageFigures struct{ total, deep, rem, light, awake *int }

// staged reports whether a stage has time in it. Four zeros are not stages:
// a night that is only asleep has them too.
func (f stageFigures) staged() bool {
	for _, v := range []*int{f.deep, f.rem, f.light, f.awake} {
		if v != nil && *v > 0 {
			return true
		}
	}
	return false
}

func figuresOf(s model.SleepSession) stageFigures {
	return stageFigures{s.TotalSleepSeconds, s.DeepSleepSeconds, s.REMSleepSeconds, s.LightSleepSeconds, s.AwakeSeconds}
}

// setOn gives s the figures f.
func (f stageFigures) setOn(s *model.SleepSession) {
	s.TotalSleepSeconds, s.DeepSleepSeconds, s.REMSleepSeconds, s.LightSleepSeconds, s.AwakeSeconds = f.total, f.deep, f.rem, f.light, f.awake
}

// takesStages reports whether the newer copy of a night takes the stages
// (figures and phases) of the older one:
//   - a copy that has stages of its own keeps them;
//   - a copy without takes those of the other when every phase lies in its own
//     time in bed, within sleepPhaseAttachTolerance;
//   - else the times were corrected, the old stages no longer fit, and the
//     night is only asleep.
func takesStages(newer, older nightCopy) bool {
	if newer.figures.staged() || !older.figures.staged() {
		return false
	}
	from, to := older.from, older.to
	if from.IsZero() {
		from, to = older.start, older.end // figures without phases
	}
	return !from.Before(newer.start.Add(-sleepPhaseAttachTolerance)) && !to.After(newer.end.Add(sleepPhaseAttachTolerance))
}

// nightCopyOf is the copy a session and its phases make.
func nightCopyOf(s model.SleepSession, own []model.SleepPhase) nightCopy {
	n := nightCopy{start: s.BedtimeStart, end: s.BedtimeEnd, figures: figuresOf(s)}
	for i, p := range own {
		if i == 0 || p.StartDate.Before(n.from) {
			n.from = p.StartDate
		}
		n.to = latest(n.to, latest(p.StartDate, p.EndDate))
	}
	return n
}

// onlyAsleep reports whether the session has phases, all of them "asleep", and
// no stage: it says that the person slept and nothing more.
func onlyAsleep(s model.SleepSession, own []model.SleepPhase) bool {
	for _, p := range own {
		if p.Phase != model.SleepStageAsleep {
			return false
		}
	}
	return len(own) > 0 && !figuresOf(s).staged()
}

// settleCopies settles the nights an upload holds more than once, when one of
// the copies at least is without stages. The copies of a night have one hash,
// and so do their phases, which would be mixed: only the last copy is kept, as
// the later line replaces the earlier one, with the phases that go with it
// (those of the copy with stages when it takes them, see takesStages). It marks the other phases attached and
// returns the sessions left to write. byParent lists the phases by hash.
func settleCopies(sessions []model.SleepSession, phases []model.SleepPhase, byParent map[string][]int, attached []bool) []model.SleepSession {
	copies := make(map[string][]int, len(sessions))
	for i, s := range sessions {
		if s.Replaceable {
			copies[s.ContentHash] = append(copies[s.ContentHash], i)
		}
	}
	drop := map[int]bool{}
	settled := map[int]model.SleepSession{}
	for hash, at := range copies {
		if len(at) < 2 {
			continue
		}
		// The last copy with stages, and the phases that cover a copy without.
		staged, bare := -1, map[int]bool{}
		for _, i := range at {
			if figuresOf(sessions[i]).staged() {
				staged = i
				continue
			}
			for _, j := range byParent[hash] {
				if coversAsleep(sessions[i], phases[j]) {
					bare[j] = true
				}
			}
		}
		if len(bare) == 0 {
			continue
		}
		var stages []model.SleepPhase
		for _, j := range byParent[hash] {
			if !bare[j] {
				stages = append(stages, phases[j])
			}
		}
		last := at[len(at)-1]
		s, withStages := sessions[last], last == staged
		switch {
		case staged < 0:
			// No copy has a stage. The last one is "asleep" from its start to
			// its end, or in pieces, the phases that cover no copy; with no
			// phase at all it replaces none.
			covers := func(j int) bool { return coversAsleep(s, phases[j]) }
			if withStages = !slices.ContainsFunc(byParent[hash], covers); withStages && len(stages) == 0 {
				continue
			}
		case !withStages && takesStages(nightCopyOf(s, nil), nightCopyOf(sessions[staged], stages)):
			figuresOf(sessions[staged]).setOn(&s)
			withStages = true
		}
		for _, j := range byParent[hash] {
			keep := !bare[j]
			if !withStages {
				keep = coversAsleep(s, phases[j])
			}
			attached[j] = attached[j] || !keep
		}
		settled[last] = s
		for _, i := range at[:len(at)-1] {
			drop[i] = true
		}
	}
	if len(settled) == 0 {
		return sessions
	}
	out := make([]model.SleepSession, 0, len(sessions)-len(drop))
	for i, s := range sessions {
		if drop[i] {
			continue
		}
		if t, ok := settled[i]; ok {
			s = t
		}
		out = append(out, s)
	}
	return out
}

// coversAsleep reports whether p is the one phase of a session without stages:
// "asleep" from its start to its end.
func coversAsleep(s model.SleepSession, p model.SleepPhase) bool {
	return p.Phase == model.SleepStageAsleep && p.StartDate.Equal(s.BedtimeStart) && p.EndDate.Equal(s.BedtimeEnd)
}

// sleepPhasesSpan is the start of the first phase of the session $3 and the
// end of its last one.
const sleepPhasesSpan = `SELECT min(start_date), max(coalesce(end_date, start_date)) FROM ohs_data.sleep_phases
	WHERE tenant_id = $1 AND user_id = $2 AND session_id = $3`

// storedNightCopy is the copy a stored session and its phases make.
func storedNightCopy(ctx context.Context, tx TxLike, sc scope, r Row) (nightCopy, error) {
	figure := func(name string) *int {
		v, ok := r.int(name)
		if !ok {
			return nil
		}
		n := int(v)
		return &n
	}
	n := nightCopy{figures: stageFigures{figure("total_sleep_seconds"), figure("deep_sleep_seconds"),
		figure("rem_sleep_seconds"), figure("light_sleep_seconds"), figure("awake_seconds")}}
	n.start, _ = r["bedtime_start"].(time.Time)
	n.end, _ = r["bedtime_end"].(time.Time)
	id, _ := r.int("id")
	var from, to *time.Time
	if err := tx.QueryRow(ctx, sleepPhasesSpan, sc.tenant, sc.user, id).Scan(&from, &to); err != nil {
		return nightCopy{}, fmt.Errorf("phases of stored sleep session: %w", err)
	}
	if from != nil && to != nil {
		n.from, n.to = *from, *to
	}
	return n, nil
}

// keepStoredStages gives s, a new copy that is only asleep, the figures of its
// newest stored copy whose stages it takes, and reports whether there is one:
// the stored phases then stay too. When there is none, the stage figures of s
// become 0 if a stored copy has some, since a figure left out keeps the stored
// value.
func keepStoredStages(ctx context.Context, tx TxLike, sc scope, provider string, s *model.SleepSession) (bool, error) {
	rows, err := collectRows(openRows(ctx, tx, sc.uv, tSleep, sleepSessionCopies,
		[]any{sc.tenant, sc.user, s.ContentHash, s.BedtimeStart, provider, s.ExternalID}))
	if err != nil {
		return false, fmt.Errorf("stored copies of sleep session: %w", err)
	}
	stored := false
	for _, r := range rows {
		older, err := storedNightCopy(ctx, tx, sc, r)
		if err != nil {
			return false, err
		}
		if takesStages(nightCopyOf(*s, nil), older) {
			older.figures.setOn(s)
			return true, nil
		}
		f := older.figures
		stored = stored || f.deep != nil || f.rem != nil || f.light != nil || f.awake != nil
	}
	if stored {
		zero := 0
		stageFigures{s.TotalSleepSeconds, &zero, &zero, &zero, &zero}.setOn(s)
	}
	return false, nil
}

// giveStages gives the stored session id, which is newer than s, the figures
// and the phases own of s when it takes them, and reports whether it did. Its
// times, its other figures and its capture time stay.
func (w *Writer) giveStages(ctx context.Context, tx TxLike, sc scope, id int64, s model.SleepSession, own []model.SleepPhase, c Counts) (bool, error) {
	if !figuresOf(s).staged() {
		return false, nil
	}
	rows, err := collectRows(openRows(ctx, tx, sc.uv, tSleep, sleepSessionsOf, []any{sc.tenant, sc.user, []int64{id}}))
	if err != nil {
		return false, fmt.Errorf("newer copy of sleep session: %w", err)
	}
	if len(rows) == 0 {
		return false, nil
	}
	r := rows[0]
	newer, err := storedNightCopy(ctx, tx, sc, r)
	if err != nil {
		return false, err
	}
	if !takesStages(newer, nightCopyOf(s, own)) {
		return false, nil
	}
	hash := r.text("content_hash")
	if sc.uv != nil && r["sealed"] == nil {
		hash = sc.hash(hash) // rewriteRow converts a clear row
	}
	for name, v := range map[string]*int{
		"total_sleep_seconds": s.TotalSleepSeconds, "deep_sleep_seconds": s.DeepSleepSeconds, "rem_sleep_seconds": s.REMSleepSeconds,
		"light_sleep_seconds": s.LightSleepSeconds, "awake_seconds": s.AwakeSeconds,
	} {
		r[name] = nil
		if v != nil {
			r[name] = int64(*v)
		}
	}
	if err := rewriteRow(ctx, tx, sc, tSleep, r); err != nil {
		return false, fmt.Errorf("stages of sleep session: %w", err)
	}
	// Every phase goes, also one with the hash of a new one: "asleep" has the
	// hash of "light".
	if _, err := tx.Exec(ctx, sleepPhasesReplace, sc.tenant, sc.user, []int64{}, id, []string{}); err != nil {
		return false, fmt.Errorf("replace sleep phases: %w", err)
	}
	c.add(tSleep, 1, 0)
	if len(own) > 0 {
		n, k, err := w.writeSleepPhases(ctx, tx, sc, id, hash, own)
		if err != nil {
			return false, fmt.Errorf("insert sleep phases: %w", err)
		}
		c.add(tPhases, n, k)
	}
	return true, nil
}
