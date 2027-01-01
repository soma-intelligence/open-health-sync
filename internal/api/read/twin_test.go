// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ptr[T any](v T) *T { return &v }

func TestTwinNights(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Paris")
	require.NoError(t, err)
	at := func(v string) time.Time {
		x, err := time.ParseInLocation("2006-01-02 15:04", v, loc)
		require.NoError(t, err)
		return x
	}
	night := func(from, to string, minutes int) *SleepSession {
		return &SleepSession{BedtimeStart: at(from).UTC(), BedtimeEnd: ptr(at(to).UTC()), TotalSleepSeconds: ptr(minutes * 60)}
	}
	var n twinNights
	main := night("2026-03-01 23:00", "2026-03-02 07:00", 440)
	main.AwakeSeconds, main.HRVAvgMs, main.RespiratoryRate = ptr(40*60), ptr(48.0), ptr(14.5)
	nap := night("2026-03-02 14:00", "2026-03-02 14:40", 35)
	nap.HRVAvgMs = ptr(70.0)
	n.add(5, nap, loc)
	n.add(5, main, loc)
	n.add(6, night("2026-03-03 01:00", "2026-03-03 07:00", 350), loc)
	n.add(7, &SleepSession{BedtimeStart: at("2026-03-03 23:00"), BedtimeEnd: ptr(at("2026-03-04 07:00"))}, loc)

	s := n.series()
	assert.Equal(t, 475.0, s.asleep[5], "a nap adds up")
	assert.Equal(t, 40.0, s.awake[5])
	assert.Equal(t, 3.0, s.midpoint[5], "23:00 to 07:00, the nap does not move it")
	assert.Equal(t, 48.0, s.hrv[5])
	assert.Equal(t, 14.5, s.breaths[5])
	assert.Equal(t, 4.0, s.midpoint[6])
	assert.True(t, math.IsNaN(s.awake[6]), "unknown is not zero")
	assert.True(t, math.IsNaN(s.asleep[7]), "a night without a duration")
}

func TestTwinSeries(t *testing.T) {
	a, b, steps := newTwinSeries(), newTwinSeries(), newTwinSeries()
	a.set(3, ptr(60.0))
	b.set(3, ptr(50.0))
	b.set(4, ptr(52.0))
	assert.Equal(t, b, longest(a, b), "one source for the whole figure, never a mix")
	assert.Equal(t, 60.0, longest(a, newTwinSeries())[3])

	steps.set(4, ptr(8000.0))
	steps.set(5, ptr(9000.0))
	active := newTwinSeries()
	active.zeroWhere(steps)
	assert.Zero(t, active.count(), "a figure nobody records is not zero")
	active.set(4, ptr(30.0))
	active.zeroWhere(steps)
	assert.Equal(t, []float64{30, 0}, []float64(active[4:6]))
	assert.Equal(t, 2, active.count())

	// A source that starts to send the figure says nothing of the days before.
	for i := range 6 {
		steps.set(i, ptr(7000.0))
	}
	garmin := newTwinSeries()
	garmin.set(5, ptr(42.0))
	garmin.zeroWhere(steps)
	assert.Equal(t, 1, garmin.count(), "a year of steps is not a year without exercise")
	assert.Equal(t, 42.0, garmin[5])

	c := newTwinSeries()
	c.set(1, ptr(33.5))
	c.set(2, ptr(34.5))
	c.centred()
	assert.Equal(t, []float64{-0.5, 0.5}, []float64(c[1:3]))

	a.set(-1, ptr(1.0))
	a.set(twinDaysBack, ptr(1.0))
	assert.Equal(t, 1, a.count(), "a day outside the frame is dropped")
}

func TestGlucoseGrid(t *testing.T) {
	last := time.Date(2026, 3, 2, 8, 2, 10, 0, time.UTC) // 09:02 in Paris
	loc, err := time.LoadLocation("Europe/Paris")
	require.NoError(t, err)
	readings := []twinReading{{last.Add(-20 * time.Hour), 90}, {last.Add(-10*time.Minute + 20*time.Second), 100}, {last, 110}}
	meals := []NutritionLog{
		{StartDate: last.Add(-56 * time.Minute), CarbsG: ptr(50.0)}, // counts from the step before it
		{StartDate: last.Add(-60 * time.Minute), CarbsG: ptr(10.0), FatG: ptr(5.0)},
		{StartDate: last.Add(-90 * time.Hour), CarbsG: ptr(99.0)},
	}
	f := glucoseGrid(readings, meals, loc)
	n := len(f.steps)
	require.Equal(t, 241, n)
	assert.Equal(t, (9*60+2)/5, f.slot)
	assert.Equal(t, 90.0, f.steps[0].Glucose)
	assert.Equal(t, 100.0, f.steps[n-3].Glucose)
	assert.Equal(t, 110.0, f.steps[n-1].Glucose)
	assert.True(t, math.IsNaN(f.steps[n-2].Glucose))
	assert.Equal(t, 60.0, f.steps[n-13].Carbs)
	assert.Equal(t, 5.0, f.steps[n-13].Fat)
	assert.Zero(t, f.steps[n-13].Protein)
	assert.Zero(t, f.steps[n-1].Carbs, "no food on a day with a log")
	assert.True(t, math.IsNaN(f.steps[0].Carbs), "nothing is known of a day without a log")
}

func TestOneLog(t *testing.T) {
	m := func(provider string) NutritionLog { return NutritionLog{Provenance: Provenance{Provider: provider}} }
	got := oneLog([]NutritionLog{m("a"), m("b"), m("b"), m("a"), m("b")})
	require.Len(t, got, 3)
	assert.Equal(t, "b", got[0].Provider)
	assert.Empty(t, oneLog(nil))
}

func TestNamesInsulin(t *testing.T) {
	for resource, want := range map[string]bool{
		`{"medicationCodeableConcept":{"text":"Insulin glargine 100 UNT/ML"}}`:                             true,
		`{"medicationCodeableConcept":{"text":"HumaLOG KwikPen"}}`:                                         true,
		`{"medicationCodeableConcept":{"coding":[{"system":"http://www.whocc.no/atc","code":"A10AE04"}]}}`: true,
		`{"medicationCodeableConcept":{"text":"Metformin 500 MG"}}`:                                        false,
		`{"medicationCodeableConcept":{"coding":[{"system":"http://www.whocc.no/atc","code":"A10BA02"}]}}`: false,
		`{}`: false,
	} {
		assert.Equal(t, want, namesInsulin([]byte(resource)), resource)
	}
}
