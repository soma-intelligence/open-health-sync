// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// Repairing the nights stored twice.
//
// Up to 0.6.0 the stages of a night kept no source, and those of two
// applications went to one session, which adds them up. The source is in the raw
// files alone, and reading these again does not help: rule 5 of sleep_plan.go
// keeps what such a session holds. NightRepairer takes the stages out of it and
// writes them again with their sources, as if the files had just come in.
//
// An operator asks for it (ohs admin repair-nights); nothing runs it alone. The
// rules that keep the data safe:
//
//   - a night is written again only when every stage it holds is found in the raw
//     files; else it stays as it is and is reported;
//   - only the stages that are stored are written: one a file has and the store
//     has not was deleted or refused since, and stays out;
//   - after the write every stage must still be there and count less often than
//     before, else the night is rolled back;
//   - each night is one transaction, under the locks of the writer. A repaired
//     night names its sources and is not looked at again, so a run that was cut,
//     or a second one, goes on with what is left.

// stageProvider is the one provider whose stages come without their session.
const stageProvider = "apple_health"

// NightOutcome says what happened to a night stored twice.
type NightOutcome string

const (
	// NightRepaired: its stages are now with their sources (in a preview: would be).
	NightRepaired NightOutcome = "repaired"
	// NightRawMissing: a stage is in no raw file that can be read.
	NightRawMissing NightOutcome = "raw_missing"
	// NightNotSeparable: the raw files give nothing to tell the copies apart.
	NightNotSeparable NightOutcome = "not_separable"
	// NightChanged: an upload changed it meanwhile; the next run looks again.
	NightChanged NightOutcome = "changed"
)

// NightReport is a night stored twice and what was done with it.
type NightReport struct {
	Tenant, User uuid.UUID
	Start, End   time.Time
	Outcome      NightOutcome
	Stages       int // that the night holds
	Missing      int // of them, in no raw file (NightRawMissing)
	// Before and After are the time asleep of each session of the night that
	// holds stages, in time order. They are health data: never log them.
	Before, After []time.Duration
}

// NightSummary counts a run.
type NightSummary struct {
	Users  int // looked at
	Nights map[NightOutcome]int
	// FilesMissing and FilesUnreadable count the registered raw files of the
	// users with such a night that are gone from the store, or do not open.
	FilesMissing, FilesUnreadable int
}

// NightRepairer finds the nights stored twice and repairs them.
type NightRepairer struct {
	Pool   *pgxpool.Pool
	Raw    rawstore.Store
	Vault  *vault.Vault // nil without a vault
	Lookup Lookup       // the connector registry when nil
	// Apply writes the repair. Without it every night is rolled back: the run
	// shows what it would change.
	Apply bool
	// Tenant and User, when set, limit the run to one tenant or one user.
	Tenant, User uuid.UUID
	// Limit stops the run after that many repaired nights, zero for no limit.
	Limit int
	// OnNight, when set, is told every night stored twice.
	OnNight func(NightReport)
}

var (
	errNightPreview = errors.New("etl: repair nights: preview")
	errNightLeft    = errors.New("etl: repair nights: left as it is")
)

const (
	repairUsers = `SELECT tenant_id, id FROM ohs_core.end_users
		WHERE status = 'active' AND id > $1 AND ($2::uuid IS NULL OR tenant_id = $2) AND ($3::uuid IS NULL OR id = $3)
		ORDER BY id LIMIT 100`
	// repairSessions reads the sessions of the provider $3, all or those of the ids $4.
	repairSessions = `SELECT id, content_hash, sealed, bedtime_start, coalesce(bedtime_end, bedtime_start) AS until,
		coalesce(synthesized, false) AS synthesized, total_sleep_seconds, captured_at, metadata
		FROM ohs_data.sleep_sessions WHERE tenant_id = $1 AND user_id = $2 AND provider = $3
		  AND ($4::bigint[] IS NULL OR id = ANY($4)) ORDER BY bedtime_start, id`
	// repairHolders are the sessions with a phase that starts in [$3, $4].
	repairHolders = `SELECT DISTINCT session_id FROM ohs_data.sleep_phases
		WHERE tenant_id = $1 AND user_id = $2 AND start_date BETWEEN $3 AND $4`
	// repairFiles are the raw files of the provider $3 received from $4 on.
	repairFiles = `SELECT key, data_type FROM ohs_sync.raw_objects
		WHERE tenant_id = $1 AND user_id = $2 AND provider = $3 AND created_at >= $4 ORDER BY created_at, key`
)

// Run goes over the users. It goes on past a user who fails and returns those
// errors together; the keys, the raw store or the database out of reach, or ctx
// done, stop it. The summary counts what was done either way.
func (n *NightRepairer) Run(ctx context.Context) (NightSummary, error) {
	sum := NightSummary{Nights: map[NightOutcome]int{}}
	var failed []error
	last := uuid.Nil
	for {
		rows, err := n.Pool.Query(ctx, repairUsers, last, nullUUID(n.Tenant), nullUUID(n.User))
		if err != nil {
			return sum, fmt.Errorf("etl: repair nights: list users: %w", err)
		}
		users, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (restateUser, error) {
			var u restateUser
			return u, r.Scan(&u.tenant, &u.user)
		})
		if err != nil {
			return sum, fmt.Errorf("etl: repair nights: list users: %w", err)
		}
		if len(users) == 0 {
			return sum, errors.Join(failed...)
		}
		for _, u := range users {
			last = u.user
			err := n.user(ctx, u, &sum)
			if ctx.Err() != nil {
				return sum, ctx.Err()
			}
			if err != nil {
				err = fmt.Errorf("user %s: %w", u.user, err)
				if errors.Is(err, vault.ErrProviderUnavailable) || n.Pool.Ping(ctx) != nil || rawstore.Ping(ctx, n.Raw) != nil {
					return sum, errors.Join(append(failed, err)...)
				}
				failed = append(failed, err)
				continue
			}
			sum.Users++
			if n.full(sum) {
				return sum, errors.Join(failed...)
			}
		}
	}
}

func (n *NightRepairer) full(sum NightSummary) bool {
	return n.Limit > 0 && sum.Nights[NightRepaired] >= n.Limit
}

func nullUUID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

// twiceNight is a night stored twice: its sessions that hold stages and do not
// say whose.
type twiceNight struct {
	start, end time.Time
	sessions   []nightSession
}

func (t twiceNight) ids() []int64 {
	out := make([]int64, len(t.sessions))
	for i, s := range t.sessions {
		out[i] = s.id
	}
	return out
}

// held are the stages of the night.
func (t twiceNight) held() (out []sleepStage) {
	for _, s := range t.sessions {
		out = append(out, s.held...)
	}
	return out
}

func (n *NightRepairer) user(ctx context.Context, u restateUser, sum *NightSummary) error {
	tx := &Restater{Pool: n.Pool, Vault: n.Vault}
	var nights []twiceNight
	active, err := tx.inTx(ctx, u, func(tx pgx.Tx, sc scope) error {
		sc.provider = stageProvider
		sessions, _, err := unknownSessions(ctx, tx, sc, nil)
		nights = twiceNights(sessions)
		return err
	})
	if err != nil || !active || len(nights) == 0 {
		return err
	}
	found, err := n.rawStages(ctx, u, nights, sum)
	if err != nil {
		return err
	}
	var failed []error
	for _, night := range nights {
		if n.full(*sum) {
			break
		}
		rep := NightReport{Tenant: u.tenant, User: u.user, Start: night.start, End: night.end, Stages: len(night.held())}
		var stages []model.SleepPhase
		added := map[stageID]bool{}
		for _, h := range night.held() {
			id := h.id()
			switch {
			case len(found[id]) == 0:
				rep.Missing++
			case !added[id]:
				added[id] = true
				stages = append(stages, found[id]...)
			}
		}
		if rep.Missing > 0 {
			rep.Outcome = NightRawMissing
		} else {
			active, err := tx.inTx(ctx, u, func(tx pgx.Tx, sc scope) error {
				sc.provider = stageProvider
				return n.night(ctx, tx, sc, night, stages, &rep)
			})
			if err != nil && !errors.Is(err, errNightPreview) && !errors.Is(err, errNightLeft) {
				failed = append(failed, fmt.Errorf("night from %s: %w", night.start.UTC().Format(time.RFC3339), err))
				if ctx.Err() != nil || errors.Is(err, vault.ErrProviderUnavailable) || n.Pool.Ping(ctx) != nil {
					break
				}
				continue // rolled back; the others can still be repaired
			}
			if err == nil && !active {
				return nil // being erased
			}
		}
		sum.Nights[rep.Outcome]++
		if n.OnNight != nil {
			n.OnNight(rep)
		}
	}
	return errors.Join(failed...)
}

// unknownSessions are the stored sessions that hold stages and do not say whose,
// with these stages, and the latest time one of them was captured. ids limits
// them, nil for all.
func unknownSessions(ctx context.Context, tx TxLike, sc scope, ids []int64) ([]nightSession, time.Time, error) {
	sessions, captured, err := repairRead(ctx, tx, sc, ids, func(s *nightSession) bool {
		return sourceKey(s.source) == "" || (!s.synthesized && sourceKey(s.given) == "")
	})
	return slices.DeleteFunc(sessions, func(s nightSession) bool { return len(s.held) == 0 || !s.unknown() }), captured, err
}

// repairRead reads the sessions of the provider want takes, with their stages.
func repairRead(ctx context.Context, tx TxLike, sc scope, ids []int64, want func(*nightSession) bool) (out []nightSession, captured time.Time, err error) {
	for r, err := range openRows(ctx, tx, sc.uv, tSleep, repairSessions, []any{sc.tenant, sc.user, sc.provider, ids}) {
		if err != nil {
			return nil, captured, fmt.Errorf("stored sleep nights: %w", err)
		}
		var s nightSession
		s.id, _ = r.int("id")
		s.hash = r.text("content_hash")
		s.start, _ = r["bedtime_start"].(time.Time)
		s.end, _ = r["until"].(time.Time)
		s.synthesized, _ = r["synthesized"].(bool)
		s.readSources(r["metadata"])
		if !want(&s) {
			continue
		}
		if at, ok := r["captured_at"].(time.Time); ok {
			captured = latest(captured, at)
		}
		out = append(out, s)
	}
	return out, captured, heldStages(ctx, tx, sc, out)
}

// twiceNights are the nights of sessions in which two stages are at one time.
func twiceNights(sessions []nightSession) (out []twiceNight) {
	for _, g := range groupSleepNights(nil, sessions) {
		t := twiceNight{start: g.start, end: g.end, sessions: slices.Concat(g.anchors, g.built)}
		if overlapSeconds(t.held()) > 0 {
			out = append(out, t)
		}
	}
	return out
}

// overlapSeconds is the time the stages count more than once.
func overlapSeconds(stages []sleepStage) (n int64) {
	ids := make([]stageID, len(stages))
	for i := range stages {
		ids[i] = stages[i].id()
	}
	slices.SortFunc(ids, func(a, b stageID) int { return int(a.start - b.start) })
	var end int64
	for i, s := range ids {
		if i > 0 {
			n += max(0, min(end, s.end)-s.start)
		}
		end = max(end, s.end)
	}
	return n
}

// rawStages reads the raw files that can hold the stages of nights and returns
// those stages, each once per source that has it.
func (n *NightRepairer) rawStages(ctx context.Context, u restateUser, nights []twiceNight, sum *NightSummary) (map[stageID][]model.SleepPhase, error) {
	lookup := n.Lookup
	if lookup == nil {
		lookup = connector.Get
	}
	conn, ok := lookup(stageProvider)
	if !ok {
		return nil, fmt.Errorf("unknown provider %q", stageProvider)
	}
	reader := NewReader(n.Raw)
	if n.Vault != nil {
		keys, err := n.Vault.ForUser(ctx, u.tenant, u.user)
		if err != nil {
			return nil, fmt.Errorf("user keys: %w", err)
		}
		reader = reader.WithKeys(keys.Keys)
	}
	wanted, first := map[stageID]bool{}, nights[0].start
	for _, t := range nights {
		first = minTime(first, t.start)
		for _, h := range t.held() {
			wanted[h.id()] = true
		}
	}
	type file struct{ key, dataType string }
	// A file holds what was measured before it came, a wrong clock aside.
	rows, err := n.Pool.Query(ctx, repairFiles, u.tenant, u.user, stageProvider, first.Add(-24*time.Hour))
	if err != nil {
		return nil, fmt.Errorf("list raw files: %w", err)
	}
	files, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (file, error) {
		var f file
		return f, r.Scan(&f.key, &f.dataType)
	})
	if err != nil {
		return nil, fmt.Errorf("list raw files: %w", err)
	}
	out := map[stageID][]model.SleepPhase{}
	for _, f := range files {
		rr, err := reader.StreamNDJSON(ctx, f.key, func(_ int, record map[string]any) error {
			mr, err := mapRecord(conn, connector.RawRecord{TenantID: u.tenant.String(), UserID: u.user.String(),
				Provider: stageProvider, DataType: f.dataType, SourceKey: f.key, Fields: record})
			if err != nil {
				return nil // was not stored either
			}
			model.ScrubText(mr)
			for _, p := range mr.SleepPhases {
				if p.ParentContentHash != "" || p.Phase == "in_bed" {
					continue
				}
				id := (&sleepStage{SleepPhase: p}).id()
				if wanted[id] && !slices.ContainsFunc(out[id], func(q model.SleepPhase) bool { return q.Source == p.Source }) {
					out[id] = append(out[id], p)
				}
			}
			return nil
		})
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, rawstore.ErrNotFound):
			sum.FilesMissing++
		case errors.Is(err, vault.ErrProviderUnavailable):
			return nil, err
		case err != nil || rr.Truncation == TruncationStream:
			// The store out of reach says nothing of the file.
			if perr := rawstore.Ping(ctx, n.Raw); perr != nil {
				return nil, fmt.Errorf("raw store: %w", perr)
			}
			sum.FilesUnreadable++
		}
	}
	return out, nil
}

// night writes the stages of t again, with their sources, and fills rep. It
// returns errNightPreview or errNightLeft for what must be rolled back.
func (n *NightRepairer) night(ctx context.Context, tx pgx.Tx, sc scope, t twiceNight, stages []model.SleepPhase, rep *NightReport) error {
	if _, err := tx.Exec(ctx, sleepNightLock, sc.tenant.String()+"/"+sc.user.String()); err != nil {
		return fmt.Errorf("lock sleep nights: %w", err)
	}
	now, captured, err := unknownSessions(ctx, tx, sc, t.ids())
	if err != nil {
		return err
	}
	if !sameStages(t.held(), (twiceNight{sessions: now}).held()) {
		rep.Outcome = NightChanged
		return errNightLeft
	}
	sc.captured = captured
	before, _, err := nightHolders(ctx, tx, sc, t)
	if err != nil {
		return err
	}
	// The stages leave. A session built from them goes too; a time in bed
	// stays, without figures, as before its stages came.
	var (
		hashes []string
		drop   []int64
		beds   []nightSession
	)
	for _, s := range now {
		for _, h := range s.held {
			hashes = append(hashes, h.hash)
		}
		if s.synthesized {
			drop = append(drop, s.id)
		} else {
			s.added = model.SleepSource{}
			beds = append(beds, s)
		}
	}
	if _, err := tx.Exec(ctx, sleepStagesRemove, sc.tenant, sc.user, hashes); err != nil {
		return fmt.Errorf("take the stages out: %w", err)
	}
	if len(drop) > 0 {
		if _, err := tx.Exec(ctx, sleepSessionDrop, sc.tenant, sc.user, drop); err != nil {
			return fmt.Errorf("drop sleep sessions: %w", err)
		}
	}
	if err := settleSleepSessions(ctx, tx, sc, sleepPlan{release: beds}); err != nil {
		return err
	}
	if err := NewWriter(WriterConfig{}).writeSleepNights(ctx, tx, sc, stages, nil, Counts{}); err != nil {
		return fmt.Errorf("write the stages: %w", err)
	}
	after, kept, err := nightHolders(ctx, tx, sc, t)
	if err != nil {
		return err
	}
	for _, h := range t.held() {
		if !kept[h.id()] {
			return errors.New("a stage would be lost; the night stays as it is")
		}
	}
	rep.Before, rep.After = asleepTimes(before), asleepTimes(after)
	if countedTwice(after) >= countedTwice(before) {
		rep.Outcome, rep.After = NightNotSeparable, rep.Before
		return errNightLeft
	}
	rep.Outcome = NightRepaired
	if !n.Apply {
		return errNightPreview
	}
	return nil
}

// countedTwice is the time sessions count more than once: inside each one that
// names the source of its stages, and among all those that do not together.
func countedTwice(sessions []nightSession) (n int64) {
	var unknown []sleepStage
	for i := range sessions {
		if s := &sessions[i]; s.unknown() {
			unknown = append(unknown, s.held...)
		} else {
			n += overlapSeconds(s.held)
		}
	}
	return n + overlapSeconds(unknown)
}

// nightHolders are the provider's sessions with a stage in the night t, and the
// stages they hold. A copy to the second can start before the stored one it
// stands for, so the night is read a second wider.
func nightHolders(ctx context.Context, tx pgx.Tx, sc scope, t twiceNight) ([]nightSession, map[stageID]bool, error) {
	rows, err := tx.Query(ctx, repairHolders, sc.tenant, sc.user, t.start.Add(-time.Second), t.end.Add(time.Second))
	if err != nil {
		return nil, nil, fmt.Errorf("sessions of the night: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, nil, fmt.Errorf("sessions of the night: %w", err)
	}
	if ids == nil {
		ids = []int64{} // nil is every session
	}
	sessions, _, err := repairRead(ctx, tx, sc, ids, func(*nightSession) bool { return true })
	if err != nil {
		return nil, nil, err
	}
	kept := map[stageID]bool{}
	sessions = slices.DeleteFunc(sessions, func(s nightSession) bool {
		for _, h := range s.held {
			kept[h.id()] = true
		}
		return len(s.held) == 0
	})
	return sessions, kept, nil
}

// sameStages reports whether a and b are the same stored stages.
func sameStages(a, b []sleepStage) bool {
	hashes := func(ps []sleepStage) []string {
		out := make([]string, len(ps))
		for i, p := range ps {
			out[i] = p.hash
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(hashes(a), hashes(b))
}

func asleepTimes(sessions []nightSession) []time.Duration {
	out := make([]time.Duration, len(sessions))
	for i, s := range sessions {
		out[i] = time.Duration(secondsAsleep(s.held)) * time.Second
	}
	return out
}
