// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// asleepWindow is how far around a night a source has to show deep or REM sleep for its light sleep to be
// believed.
const asleepWindow = 28 * 24 * time.Hour

var (
	// stageSel reads what the test needs of a stored night: its start and its two stages. The stream of
	// its source comes after it, as the merged view computes it (a sealed row has a clear source key).
	stageSel = vault.Select("sleep_sessions", `id, bedtime_start, deep_sleep_seconds, rem_sleep_seconds`)
)

// asleepOnly corrects what sleep without a stage was stored as. A source that wrote "asleep" had its
// nights stored as light sleep, before the phase "asleep" existed. Such a night is read as it was written
// when its source has neither deep nor REM sleep in the 28 days around it: its light sleep is 0 and its
// total stays. A source that has deep or REM sleep within 28 days of the night keeps its light sleep, which
// is then a real stage. The sessions are corrected in place.
func asleepOnly(ctx context.Context, db Querier, keys *vault.Reader, tenantID, userID uuid.UUID, ss []*SleepSession) error {
	unstaged, err := unstagedNights(ctx, db, keys, tenantID, userID, ss)
	if err != nil {
		return err
	}
	for _, s := range ss {
		if unstaged[s.ID] {
			zero := 0
			s.LightSleepSeconds = &zero
		}
	}
	return nil
}

// unstagedNights is the ids of the sessions ss that read as sleep without a stage.
func unstagedNights(ctx context.Context, db Querier, keys *vault.Reader, tenantID, userID uuid.UUID, ss []*SleepSession) (map[int64]bool, error) {
	candidates := map[int64]bool{}
	var lo, hi time.Time
	var providers []string
	seen := map[string]bool{}
	for _, s := range ss {
		if s.LightSleepSeconds == nil || *s.LightSleepSeconds <= 0 || positive(s.DeepSleepSeconds) || positive(s.REMSleepSeconds) {
			continue
		}
		candidates[s.ID] = true
		if lo.IsZero() || s.BedtimeStart.Before(lo) {
			lo = s.BedtimeStart
		}
		if s.BedtimeStart.After(hi) {
			hi = s.BedtimeStart
		}
		if !seen[s.Provider] {
			seen[s.Provider] = true
			providers = append(providers, s.Provider)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	rows, err := db.Query(ctx, `SELECT `+stageSel.List("r")+`, r.provider, `+parentStream("r")+`
		FROM ohs_data.sleep_sessions r
		WHERE r.tenant_id = $1 AND r.user_id = $2 AND r.provider = ANY($3)
		  AND r.bedtime_start >= $4 AND r.bedtime_start <= $5`,
		tenantID, userID, providers, lo.Add(-asleepWindow), hi.Add(asleepWindow))
	if err != nil {
		return nil, fmt.Errorf("read: sleep stages around: %w", err)
	}
	defer rows.Close()
	type night struct {
		start  time.Time
		stream string
	}
	var staged []night
	streamOf := map[int64]string{}
	startOf := map[int64]time.Time{}
	for rows.Next() {
		var id int64
		var start time.Time
		var deep, rem *int
		var provider, stream string
		if err := stageSel.Scan(ctx, keys, rows, []any{&id, &start, &deep, &rem}, &provider, &stream); err != nil {
			return nil, fmt.Errorf("read: sleep stages around: %w", err)
		}
		key := provider + "\x00" + stream
		streamOf[id], startOf[id] = key, start
		if positive(deep) || positive(rem) {
			staged = append(staged, night{start, key})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read: sleep stages around: %w", err)
	}
	out := map[int64]bool{}
	for id := range candidates {
		key, ok := streamOf[id]
		if !ok {
			continue // went away between the queries: leave it as stored
		}
		out[id] = true
		for _, n := range staged {
			if n.stream != key {
				continue
			}
			if d := n.start.Sub(startOf[id]); d <= asleepWindow && d >= -asleepWindow {
				out[id] = false
				break
			}
		}
	}
	return out, nil
}

func positive(v *int) bool { return v != nil && *v > 0 }

// unstagedSession says whether the session id reads as sleep without a stage (see asleepOnly).
func unstagedSession(ctx context.Context, db Querier, keys *vault.Reader, tenantID, userID uuid.UUID, id int64) (bool, error) {
	var s SleepSession
	err := sleepSel.Scan(ctx, keys, db.QueryRow(ctx, `SELECT `+sleepSel.List("")+` FROM ohs_data.sleep_sessions
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3`, tenantID, userID, id), s.dest())
	if err != nil {
		return false, fmt.Errorf("read: sleep session: %w", err)
	}
	s.utc()
	unstaged, err := unstagedNights(ctx, db, keys, tenantID, userID, []*SleepSession{&s})
	return unstaged[s.ID], err
}
