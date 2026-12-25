// SPDX-License-Identifier: AGPL-3.0-only

package oura

import (
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Oura sleep period types (PublicSleepType in Oura's OpenAPI document). A
// "sleep" (a confirmed nap or short sleep, 15 minutes to 3 hours) and a
// "late_nap" (one that ended after 6 pm, counted on the next day) are stored
// like a night, without the night's resting heart rate and respiratory rate
// samples; so is a type this connector does not know yet, or none.
const (
	sleepTypeDeleted   = "deleted"    // deleted by the user
	sleepTypeRest      = "rest"       // falsely detected, rejected by the user
	sleepTypeLongSleep = "long_sleep" // longer than 3 hours: the main sleep of a day
)

// sleepRemoved reports a period type that must not be stored: Oura deleted
// it, or the user rejected it.
func sleepRemoved(typ string) bool { return typ == sleepTypeDeleted || typ == sleepTypeRest }

// hypnogramStep is the resolution of sleep_phase_5_min: one character per
// five minutes from bedtime_start.
const hypnogramStep = 5 * time.Minute

// hypnogramStages maps the characters of sleep_phase_5_min to the canonical
// stages. A character outside this set is dropped (see
// noteDroppedHypnogramSteps).
var hypnogramStages = map[byte]string{
	'1': model.SleepStageDeep,
	'2': model.SleepStageLight,
	'3': model.SleepStageREM,
	'4': model.SleepStageAwake,
}

// mapSleep turns one sleep period into a SleepSession, its stages from the 5
// minute hypnogram (consecutive steps of one stage merged into one phase), and
// for the main sleep of a day (type long_sleep) resting_heart_rate (the
// lowest heart rate of the night, Oura's definition of resting heart rate) and
// respiratory_rate samples.
//
// Identity. The session is hashed on the Oura id and its start, never on its
// values, and is Replaceable: a corrected copy of the period replaces the
// stored figures and its hypnogram replaces the stored phases (a copy whose
// start moved supersedes the stored one, by the Oura id). The three samples are
// Replaceable too, hashed on the Oura id, so they follow a corrected night.
//
// Removed periods. A period of type "deleted" (removed in the Oura app or by
// Oura) or "rest" (a period the user rejected as sleep) maps to a
// model.Deletion of its Oura id: a copy stored before is removed with its
// phases and samples, and no later copy is stored.
//
// HRV. Oura's average_hrv is an RMSSD in milliseconds. It fills the session's
// HRV column, labelled in metadata ("hrv_method": "rmssd"), and that of the main
// sleep is a sample too, hrv_rmssd, which the day takes its HRV from. It is never
// emitted as hrv_sdnn.
func mapSleep(line []byte, userID string) (*model.MapResult, error) {
	var s Sleep
	if err := decode(DataTypeSleep, line, &s); err != nil {
		return nil, err
	}
	if s.ID == "" {
		return nil, fmt.Errorf("oura: sleep: missing id")
	}
	if sleepRemoved(s.Type) {
		return &model.MapResult{Deletions: []model.Deletion{{Provider: Slug, ExternalID: s.ID}}}, nil
	}
	startLocal, err := parseTime(s.BedtimeStart)
	if err != nil {
		return nil, fmt.Errorf("oura: sleep: bedtime_start: %w", err)
	}
	endLocal, err := parseTime(s.BedtimeEnd)
	if err != nil {
		return nil, fmt.Errorf("oura: sleep: bedtime_end: %w", err)
	}
	start, end := startLocal.UTC(), endLocal.UTC()
	if end.Before(start) {
		return nil, fmt.Errorf("oura: sleep: bedtime_end before bedtime_start")
	}
	if end.Equal(start) {
		// A period of no length holds nothing to store.
		return nil, nil
	}

	md := map[string]any{"oura_type": s.Type, "day": s.Day}
	zoneMetadata(md, startLocal)
	for k, v := range map[string]*float64{
		"efficiency":         s.Efficiency,
		"average_heart_rate": s.AverageHeartRate,
	} {
		if v != nil {
			md[k] = *v
		}
	}
	for k, v := range map[string]*int{
		"time_in_bed":      s.TimeInBed,
		"latency":          s.Latency,
		"restless_periods": s.RestlessPeriods,
		"period":           s.Period,
	} {
		if v != nil {
			md[k] = *v
		}
	}
	if s.AverageHRV != nil {
		md["hrv_method"] = "rmssd"
	}

	session := model.SleepSession{
		UserID:            userID,
		Provider:          Slug,
		ExternalID:        s.ID,
		BedtimeStart:      start,
		BedtimeEnd:        end,
		TotalSleepSeconds: s.TotalSleepDuration,
		DeepSleepSeconds:  s.DeepSleepDuration,
		REMSleepSeconds:   s.REMSleepDuration,
		LightSleepSeconds: s.LightSleepDuration,
		AwakeSeconds:      s.AwakeTime,
		HRVAvgMs:          s.AverageHRV,
		RestingHR:         s.LowestHeartRate,
		RespiratoryRate:   s.AverageBreath,
		Metadata:          md,
		Replaceable:       true,
	}
	session.ContentHash = model.ComputeContentHash(map[string]string{
		"user_id":       userID,
		"provider":      Slug,
		"external_id":   s.ID,
		"bedtime_start": start.Format(time.RFC3339),
	})

	res := &model.MapResult{
		SleepSessions: []model.SleepSession{session},
		SleepPhases:   hypnogram(userID, s.SleepPhase5Min, start, end, session.ContentHash),
	}
	if s.Type == sleepTypeLongSleep {
		for _, m := range []struct {
			quantityType, unit string
			value              *float64
		}{
			{quantityType: model.QTRestingHeartRate, unit: "bpm", value: s.LowestHeartRate},
			{quantityType: model.QTRespiratoryRate, unit: "bpm", value: s.AverageBreath},
			{quantityType: model.QTHRVRMSSD, unit: "ms", value: s.AverageHRV},
		} {
			if m.value == nil || *m.value <= 0 {
				continue
			}
			res.QuantitySamples = append(res.QuantitySamples, sleepSample(userID, s.ID, m.quantityType, m.unit, *m.value, start, end, md))
		}
	}
	return res, nil
}

// sleepSample is one figure of a night, Replaceable and keyed by the Oura id.
// Its hash leaves the start out, so it is SupersedeMoved: a corrected copy
// whose start moved replaces the sample stored under the old start. The figures
// per minute are stored as "bpm".
func sleepSample(userID, ouraID, qt, unit string, v float64, start, end time.Time, md map[string]any) model.QuantitySample {
	smd := map[string]any{"oura_sleep_id": ouraID}
	if tz, ok := md["timezone"]; ok {
		smd["timezone"] = tz
	}
	s := model.QuantitySample{
		UserID:          userID,
		Provider:        Slug,
		SourceSlug:      Slug,
		SourceName:      sourceName,
		ExternalID:      fmt.Sprintf("%s_%s", ouraID, qt),
		QuantityType:    qt,
		Value:           v,
		Unit:            unit,
		IsPrimarySource: true,
		StartDate:       start,
		EndDate:         end,
		Metadata:        smd,
		Replaceable:     true,
		SupersedeMoved:  true,
	}
	s.ContentHash = model.ComputeContentHash(map[string]string{
		"user_id":       userID,
		"provider":      Slug,
		"quantity_type": qt,
		"external_id":   ouraID,
	})
	return s
}

// hypnogram expands sleep_phase_5_min into phases: step i covers
// [start + 5i min, start + 5(i+1) min), consecutive steps of one stage form one
// phase, and the last phase ends at end at the latest. Unknown characters are
// dropped and break a run.
func hypnogram(userID, steps string, start, end time.Time, parentHash string) []model.SleepPhase {
	var phases []model.SleepPhase
	dropped := 0
	flush := func(stage string, from, to time.Time) {
		if to.After(end) {
			to = end
		}
		if !to.After(from) {
			return
		}
		phases = append(phases, model.SleepPhase{
			UserID:            userID,
			Phase:             stage,
			StartDate:         from,
			EndDate:           to,
			DurationS:         int(to.Sub(from).Seconds()),
			ParentContentHash: parentHash,
		})
	}
	cur, runStart := "", time.Time{}
	for i := 0; i < len(steps); i++ {
		at := start.Add(time.Duration(i) * hypnogramStep)
		stage, ok := hypnogramStages[steps[i]]
		if !ok {
			dropped++
		}
		if stage == cur {
			continue
		}
		if cur != "" {
			flush(cur, runStart, at)
		}
		cur, runStart = stage, at
	}
	if cur != "" {
		flush(cur, runStart, start.Add(time.Duration(len(steps))*hypnogramStep))
	}
	noteDroppedHypnogramSteps(dropped)
	return phases
}

// droppedHypnogramSteps counts the hypnogram steps of an unknown character
// dropped since the process started.
var droppedHypnogramSteps atomic.Int64

// DroppedHypnogramSteps returns how many hypnogram steps of an unknown
// character were dropped so far.
func DroppedHypnogramSteps() int64 { return droppedHypnogramSteps.Load() }

// noteDroppedHypnogramSteps counts n dropped steps and logs one line for them.
func noteDroppedHypnogramSteps(n int) {
	if n == 0 {
		return
	}
	total := droppedHypnogramSteps.Add(int64(n))
	slog.Warn("oura: hypnogram steps of an unknown stage dropped", "provider", Slug, "dropped", n, "total", total)
}
