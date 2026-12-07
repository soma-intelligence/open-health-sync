// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"bytes"
	"time"

	"github.com/muktihari/fit/decoder"
	"github.com/muktihari/fit/profile/basetype"
	"github.com/muktihari/fit/profile/mesgdef"
	"github.com/muktihari/fit/profile/typedef"
	"github.com/muktihari/fit/profile/untyped/mesgnum"
	"github.com/muktihari/fit/proto"

	"github.com/soma-intelligence/open-health-sync/connectors/fileimport"
)

// monListener keeps the monitoring messages of a FIT file as the decoder
// streams them: heart rate readings and step counts.
type monListener struct {
	fileType  typedef.File
	hasFileID bool
	maker     typedef.Manufacturer

	last     time.Time                       // the last full timestamp
	steps    map[typedef.ActivityType]uint32 // accumulated steps by activity type
	stepsAt  map[typedef.ActivityType]time.Time
	heart    []monPoint
	stepRuns []monSteps
}

type monPoint struct {
	t  time.Time
	hr float64
}

type monSteps struct {
	start, end time.Time
	n          float64
}

// fitEpoch is where a FIT timestamp counts from.
var fitEpoch = time.Date(1989, 12, 31, 0, 0, 0, 0, time.UTC)

func (l *monListener) OnMesg(m proto.Message) {
	switch m.Num {
	case mesgnum.FileId:
		if !l.hasFileID {
			f := mesgdef.NewFileId(&m)
			l.hasFileID, l.fileType, l.maker = true, f.Type, f.Manufacturer
		}
	case mesgnum.Monitoring:
		l.monitoring(mesgdef.NewMonitoring(&m))
	}
}

// at resolves the time of a message: its timestamp, or its 16 bit
// timestamp counted from the last full one.
func (l *monListener) at(mo *mesgdef.Monitoring) (time.Time, bool) {
	if !mo.Timestamp.IsZero() && mo.Timestamp.After(fitEpoch) {
		l.last = mo.Timestamp.UTC()
		return l.last, true
	}
	if mo.Timestamp16 != basetype.Uint16Invalid && !l.last.IsZero() {
		delta := (mo.Timestamp16 - uint16(l.last.Unix()-fitEpoch.Unix())) & 0xFFFF
		l.last = l.last.Add(time.Duration(delta) * time.Second)
		return l.last, true
	}
	return time.Time{}, false
}

func (l *monListener) monitoring(mo *mesgdef.Monitoring) {
	t, ok := l.at(mo)
	if !ok {
		return
	}
	if mo.HeartRate != basetype.Uint8Invalid && mo.HeartRate > 0 {
		l.heart = append(l.heart, monPoint{t: t, hr: float64(mo.HeartRate)})
	}
	if mo.Cycles == basetype.Uint32Invalid {
		return
	}
	switch mo.ActivityType {
	case typedef.ActivityTypeWalking, typedef.ActivityTypeRunning, typedef.ActivityTypeGeneric:
	default:
		return
	}
	if l.steps == nil {
		l.steps = map[typedef.ActivityType]uint32{}
		l.stepsAt = map[typedef.ActivityType]time.Time{}
	}
	// Cycles accumulate over the day per activity type; for walking and
	// running the raw value is the step count. A smaller value is a reset.
	prev, seen := l.steps[mo.ActivityType]
	from, hasFrom := l.stepsAt[mo.ActivityType]
	n := mo.Cycles
	if seen && n >= prev {
		n -= prev
	}
	l.steps[mo.ActivityType], l.stepsAt[mo.ActivityType] = mo.Cycles, t
	if n == 0 {
		return
	}
	if !hasFrom || from.After(t) || t.Sub(from) > 24*time.Hour {
		from = t
	}
	l.stepRuns = append(l.stepRuns, monSteps{start: from, end: t, n: float64(n)})
}

// monitoring reads a FIT monitoring file: heart rate readings and step
// counts. A FIT file of another type, or one with neither, is skipped.
func (r *reader) monitoring(data []byte, source string) error {
	l := &monListener{}
	dec := decoder.New(bytes.NewReader(data), decoder.WithMesgListener(l), decoder.WithBroadcastOnly())
	ok := func() (ok bool) {
		defer func() {
			if recover() != nil {
				ok = false
			}
		}()
		files := 0
		for dec.Next() {
			if _, err := dec.Decode(); err != nil {
				return false
			}
			files++
		}
		return files > 0
	}()
	if !ok {
		r.stats.invalid(FormatFIT)
		return nil
	}
	switch l.fileType {
	case typedef.FileMonitoringA, typedef.FileMonitoringB, typedef.FileMonitoringDaily:
	default:
		r.stats.skip(FormatFIT)
		return nil
	}
	if l.maker == typedef.ManufacturerGarmin {
		source = "garmin"
	}
	for _, p := range l.heart {
		if err := r.sample(fileimport.Sample{Type: "heart_rate", Start: p.t, End: p.t, Value: p.hr,
			Unit: "bpm", Source: source}); err != nil {
			return err
		}
	}
	for _, s := range l.stepRuns {
		if err := r.sample(fileimport.Sample{Type: "step_count", Start: s.start, End: s.end, Value: s.n,
			Unit: "count", Source: source}); err != nil {
			return err
		}
	}
	return nil
}
