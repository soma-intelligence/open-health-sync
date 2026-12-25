// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// asleepWindow is how far around a night a source has to show deep or REM sleep for its light sleep to be
// believed.
const asleepWindow = 28 * 24 * time.Hour

// addedAsleepToLight are the providers whose sleep without a stage was added to the light sleep of the
// night, before the phase "asleep" existed. The light sleep of any other provider is a stage.
var addedAsleepToLight = map[string]bool{"apple_health": true, "health_connect": true}

// asleepAsLightPhase are the providers whose session can say that a night has no light sleep while its
// stored phases still say light: Fitbit never counted a classic night as light, and a Health Connect night
// read again gets new figures but keeps its phases, whose hashes did not change.
var asleepAsLightPhase = map[string]bool{"fitbit": true, "health_connect": true}

// stageSel reads what the test needs of a stored night: its start, its two stages and what names the
// stream of its source.
var stageSel = vault.Select("sleep_sessions", `id, provider, bedtime_start, deep_sleep_seconds, rem_sleep_seconds, device_id, metadata`)

// asleepOnly corrects what sleep without a stage was stored as. A source that wrote "asleep" had its
// nights stored as light sleep, before the phase "asleep" existed. Such a night is read as it was written
// when its source has neither deep nor REM sleep in the 28 days around it: its light sleep is 0 and its
// total stays. A source that has deep or REM sleep within 28 days of the night keeps its light sleep, which
// is then a real stage. The sessions are corrected in place, and marked when their light phases are sleep
// without a stage (see SleepPhasesOf).
func asleepOnly(ctx context.Context, db Querier, keys *vault.Reader, tenantID, userID uuid.UUID, ss []*SleepSession) error {
	unstaged, err := unstagedNights(ctx, db, keys, tenantID, userID, ss)
	if err != nil {
		return err
	}
	for _, s := range ss {
		if unstaged[s.ID] {
			zero := 0
			s.LightSleepSeconds, s.asleep = &zero, true
			continue
		}
		s.asleep = asleepAsLightPhase[s.Provider] && s.TotalSleepSeconds != nil && !staged(s)
	}
	return nil
}

// staged says whether the session has light, deep or REM sleep.
func staged(s *SleepSession) bool {
	return positive(s.LightSleepSeconds) || positive(s.DeepSleepSeconds) || positive(s.REMSleepSeconds)
}

// unstagedNights is the ids of the sessions ss whose light sleep reads as sleep without a stage.
func unstagedNights(ctx context.Context, db Querier, keys *vault.Reader, tenantID, userID uuid.UUID, ss []*SleepSession) (map[int64]bool, error) {
	candidates := map[int64]bool{}
	var lo, hi time.Time
	var providers []string
	seen := map[string]bool{}
	for _, s := range ss {
		if !addedAsleepToLight[s.Provider] || !positive(s.LightSleepSeconds) || positive(s.DeepSleepSeconds) || positive(s.REMSleepSeconds) {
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
	rows, err := db.Query(ctx, `SELECT `+stageSel.List("r")+`
		FROM ohs_data.sleep_sessions r
		WHERE r.tenant_id = $1 AND r.user_id = $2 AND r.provider = ANY($3)
		  AND r.bedtime_start >= $4 AND r.bedtime_start <= $5`,
		tenantID, userID, providers, lo.Add(-asleepWindow), hi.Add(asleepWindow))
	if err != nil {
		return nil, fmt.Errorf("read: sleep stages around: %w", err)
	}
	defer rows.Close()
	type stream struct{ provider, name string }
	type night struct {
		start time.Time
		of    stream
	}
	stages := map[stream][]time.Time{}
	nights := map[int64]night{}
	for rows.Next() {
		var id int64
		var n night
		var deep, rem *int
		var device *string
		var metadata json.RawMessage
		if err := stageSel.Scan(ctx, keys, rows, []any{&id, &n.of.provider, &n.start, &deep, &rem, &device, &metadata}); err != nil {
			return nil, fmt.Errorf("read: sleep stages around: %w", err)
		}
		hasStages := positive(deep) || positive(rem)
		if !hasStages && (!candidates[id] || stagesNameSource(metadata)) {
			continue
		}
		n.of.name = sessionStream(device, metadata)
		if hasStages {
			stages[n.of] = append(stages[n.of], n.start)
		} else {
			nights[id] = n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read: sleep stages around: %w", err)
	}
	// A candidate that went away between the queries, or whose stages name their source, is not in nights:
	// it stays as stored.
	out := map[int64]bool{}
	for id, n := range nights {
		out[id] = true
		for _, t := range stages[n.of] {
			if t.Sub(n.start).Abs() <= asleepWindow {
				out[id] = false
				break
			}
		}
	}
	return out, nil
}

// sessionStream is the stream of a session's source, as parentStream names that of a clear row. It is read
// from the opened row, so a source has one name while some of its rows are sealed and others are not yet:
// the key of a sealed row is a hash. A Health Connect night stored before it named its application there has
// the same name under data_origin.
func sessionStream(device *string, metadata json.RawMessage) string {
	if device != nil && *device != "" {
		return *device
	}
	var md map[string]any
	if json.Unmarshal(metadata, &md) != nil {
		return ""
	}
	for _, key := range []string{"sourceBundleId", "sourceName", "data_origin"} {
		if v, ok := md[key].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// stagesNameSource says whether the stages of an Apple Health night name the application that wrote them:
// the night was built for one application, or took the stages of one (etl/sleep_sessionize.go). Such a night
// was stored after the phase "asleep" existed, so its light sleep is a stage.
func stagesNameSource(metadata json.RawMessage) bool {
	var md struct {
		StagesSource string `json:"stages_source"`
		Synthesized  bool   `json:"synthesized"`
		BundleID     string `json:"sourceBundleId"`
		Name         string `json:"sourceName"`
	}
	if json.Unmarshal(metadata, &md) != nil {
		return false
	}
	return md.StagesSource != "" || (md.Synthesized && (md.BundleID != "" || md.Name != ""))
}

func positive(v *int) bool { return v != nil && *v > 0 }

// sleepSession reads one session of the user as Sleep serves it, ErrNotFound when there is none.
func sleepSession(ctx context.Context, db Querier, keys *vault.Reader, tenantID, userID uuid.UUID, id int64) (SleepSession, error) {
	var s SleepSession
	err := sleepSel.Scan(ctx, keys, db.QueryRow(ctx, `SELECT `+sleepSel.List("")+` FROM ohs_data.sleep_sessions
		WHERE tenant_id = $1 AND user_id = $2 AND id = $3 LIMIT 1`, tenantID, userID, id), s.dest())
	if errors.Is(err, pgx.ErrNoRows) {
		return SleepSession{}, ErrNotFound
	}
	if err != nil {
		return SleepSession{}, fmt.Errorf("read: sleep session: %w", err)
	}
	s.utc()
	// The call corrects s: it comes before s is read for the return.
	if err := asleepOnly(ctx, db, keys, tenantID, userID, []*SleepSession{&s}); err != nil {
		return SleepSession{}, err
	}
	return s, nil
}
