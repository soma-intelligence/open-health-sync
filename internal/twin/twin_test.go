// SPDX-License-Identifier: AGPL-3.0-only

package twin

import (
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func load[T any](t testing.TB, path string) T {
	t.Helper()
	var v T
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &v))
	return v
}

func value(p *float64) float64 {
	if p == nil {
		return math.NaN()
	}
	return *p
}

func toDays(rows [][]*float64) []Day {
	out := make([]Day, len(rows))
	for i, r := range rows {
		for c := range r {
			out[i][c] = value(r[c])
		}
	}
	return out
}

type dailyGolden struct {
	Ahead []int
	Cases []struct {
		Days         [][]*float64
		WeekdayFirst int `json:"weekday_first"`
		From         []int
		Seen         []int
		Quantiles    [NumDaily][][]float64
	}
}

// The windows, the network and the calibration are written once in Python and
// once here. Both have to say the same.
func TestDailyMatchesPython(t *testing.T) {
	m, err := Daily()
	require.NoError(t, err)
	g := load[dailyGolden](t, "testdata/daily_golden.json")
	require.NotEmpty(t, g.Cases)
	for i, c := range g.Cases {
		today := time.Weekday((c.WeekdayFirst + len(c.Days)) % 7) // Python counts from Monday
		got, err := m.forecast(toDays(c.Days), today, true)
		require.NoError(t, err)
		byName := map[string]Forecast{}
		for _, f := range got {
			byName[f.Metric] = f
		}
		for ch := range NumDaily {
			f, ok := byName[dailyChannels[ch].Name]
			require.Equal(t, c.Seen[ch] >= dailyMinSeen, ok, "case %d %s", i, dailyChannels[ch].Name)
			if !ok {
				continue
			}
			assert.Equal(t, c.From[ch], f.From, "case %d %s", i, f.Metric)
			assert.Equal(t, c.Seen[ch], f.Seen, "case %d %s", i, f.Metric)
			for j, h := range g.Ahead {
				for l, want := range c.Quantiles[ch][j] {
					assert.InDelta(t, want, f.Ahead[h][l], 2e-4*math.Max(1, math.Abs(want)), "case %d %s day %d level %d", i, f.Metric, h, l)
				}
			}
		}
	}
}

type todayGolden struct {
	Cases []struct {
		Metric      string
		At          float64
		First       Quantiles // of the morning's forecast, in the network's space
		Day         []*float64
		Past        [][]*float64
		SameWeekday []bool `json:"same_weekday"`
		Quantiles   Quantiles
	}
}

func toHours(row []*float64) (h Hours) {
	for i, v := range row {
		h[i] = value(v)
	}
	return h
}

func TestTodayMatchesPython(t *testing.T) {
	m, err := Today()
	require.NoError(t, err)
	g := load[todayGolden](t, "testdata/today_golden.json")
	require.NotEmpty(t, g.Cases)
	for i, c := range g.Cases {
		s := SoFar{At: c.At, Day: toHours(c.Day)}
		for j, row := range c.Past {
			s.Past = append(s.Past, PastDay{toHours(row), c.SameWeekday[j]})
		}
		f := &Forecast{Metric: c.Metric, Ahead: make([]Quantiles, DailyHorizon), first: c.First}
		got, ok, err := m.forecast(f, s, true)
		require.NoError(t, err)
		require.True(t, ok)
		for l, want := range c.Quantiles {
			assert.InDelta(t, want, got.Ahead[0][l], 2e-4*math.Max(1, math.Abs(want)), "case %d %s level %d", i, c.Metric, l)
		}
	}
}

type glucoseGolden struct {
	Ahead []int
	Cases []struct {
		Steps     [][]*float64
		SlotFirst int `json:"slot_first"`
		Meal      *struct {
			Ahead int
			Carbs float64
		}
		Quantiles [][]float64
	}
}

func toSteps(rows [][]*float64) []GlucoseStep {
	out := make([]GlucoseStep, len(rows))
	for i, r := range rows {
		out[i] = GlucoseStep{value(r[0]), value(r[1]), value(r[2]), value(r[3])}
	}
	return out
}

func TestGlucoseMatchesPython(t *testing.T) {
	m, err := Glucose()
	require.NoError(t, err)
	g := load[glucoseGolden](t, "testdata/glucose_golden.json")
	require.NotEmpty(t, g.Cases)
	for i, c := range g.Cases {
		f, err := m.Forecast(toSteps(c.Steps), (c.SlotFirst+len(c.Steps)-1)%GlucoseDay)
		require.NoError(t, err)
		if c.Meal != nil {
			f, err = m.WithMeal(f, c.Meal.Ahead, c.Meal.Carbs)
			require.NoError(t, err)
		}
		for j, h := range g.Ahead {
			for l, want := range c.Quantiles[j] {
				assert.InDelta(t, want, f.Ahead[h][l], 0.01, "case %d step %d level %d", i, h, l)
			}
		}
	}
}

func someDays(n int) []Day {
	out := make([]Day, n)
	for i := range out {
		wave := math.Sin(float64(i))
		out[i] = NoDay()
		out[i][RestingHeartRate] = 58 + 2*wave
		out[i][SleepMinutes] = 430 + 40*wave
		out[i][StepCount] = 9000 + 3000*wave
	}
	return out
}

func someSteps(n int) []GlucoseStep {
	out := make([]GlucoseStep, n)
	for i := range out {
		out[i] = NoGlucoseStep()
		out[i].Glucose = 100 + 10*math.Sin(float64(i)/20)
	}
	return out
}

func TestDailyForecastsWhatItSaw(t *testing.T) {
	m, err := Daily()
	require.NoError(t, err)
	days := someDays(60)
	for i := range days {
		if i >= 53 {
			days[i][HeartRateMean] = 70 // six days and an unfinished one: one too few
		}
	}
	got, err := m.forecast(days, time.Monday, true)
	require.NoError(t, err)
	var names []string
	for _, f := range got {
		names = append(names, f.Metric)
		require.Len(t, f.Ahead, DailyHorizon)
		for h, q := range f.Ahead {
			for l := 1; l < len(q); l++ {
				assert.GreaterOrEqual(t, q[l], q[l-1], "%s day %d", f.Metric, h)
			}
			low, high := f.Interval(h, 0.9)
			assert.True(t, low <= f.Median(h) && f.Median(h) <= high)
		}
	}
	assert.Equal(t, []string{"resting_heart_rate", "sleep_minutes", "step_count"}, names)

	for n := range 2 {
		got, err = m.forecast(days[:n], time.Monday, true)
		require.NoError(t, err)
		assert.Empty(t, got, "no history, no forecast")
	}
}

func TestDailyReadsOnlyTheNightOfToday(t *testing.T) {
	m, err := Daily()
	require.NoError(t, err)
	days := someDays(60)
	want, err := m.forecast(days, time.Monday, true)
	require.NoError(t, err)
	require.Len(t, want, 3)
	assert.Equal(t, []int{1, 1, 0}, []int{want[0].From, want[1].From, want[2].From}, "last night is known, today is not over")

	days[59][StepCount] = 40000
	got, err := m.forecast(days, time.Monday, true)
	require.NoError(t, err)
	assert.Equal(t, want, got, "the steps of a day in progress say nothing of the day")

	days[59][RestingHeartRate] += 15
	got, err = m.forecast(days, time.Monday, true)
	require.NoError(t, err)
	assert.Greater(t, got[0].Median(0), want[0].Median(0)+1)

	days[59][RestingHeartRate] = math.NaN()
	got, err = m.forecast(days, time.Monday, true)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1, 0}, []int{got[0].From, got[1].From, got[2].From}, "a night not on record is forecast")
}

// aDay is 500 steps an hour from 8 to 20, or a heart rate of 60 and 80 bpm.
func aDay(figure int) (h Hours) {
	for i := range h {
		awake := i >= 8 && i < 20
		switch {
		case figure == StepCount && awake:
			h[i] = 500
		case figure == HeartRateMean && awake:
			h[i] = 80
		case figure == HeartRateMean:
			h[i] = 60
		}
	}
	return h
}

func TestTodayNarrowsAsTheDayGoes(t *testing.T) {
	daily := everythingServed(t)
	m, err := Today()
	require.NoError(t, err)
	days := someDays(60)
	for i := range days {
		days[i][StepCount], days[i][HeartRateMean] = 6000+500*math.Sin(float64(i)), 70+math.Sin(float64(i))
	}
	all, err := daily.Forecast(days, time.Monday)
	require.NoError(t, err)
	for _, figure := range []int{StepCount, HeartRateMean} {
		var f *Forecast
		for i := range all {
			if all[i].Metric == dailyChannels[figure].Name {
				f = &all[i]
			}
		}
		require.NotNil(t, f)
		s := SoFar{Day: aDay(figure)}
		for i := range TodayBack {
			s.Past = append(s.Past, PastDay{aDay(figure), i%7 == 0})
		}
		low, high := f.Interval(0, 0.9)
		width := high - low
		for _, at := range []float64{13, 17.5, 22} {
			s.At = at
			got, ok, err := m.forecast(f, s, true)
			require.NoError(t, err)
			require.True(t, ok)
			low, high := got.Interval(0, 0.9)
			assert.Less(t, high-low, width, "%s at %g", f.Metric, at)
			width = high - low
			for l := 1; l < numLevels; l++ {
				assert.GreaterOrEqual(t, got.Ahead[0][l], got.Ahead[0][l-1])
			}
			assert.Equal(t, f.Ahead[1:], got.Ahead[1:], "the days after are left alone")
			if figure == StepCount {
				assert.GreaterOrEqual(t, got.Ahead[0][0], s.Day.until(at), "steps taken stay taken")
			}
		}
		assert.InDelta(t, map[int]float64{StepCount: 6000, HeartRateMean: 70}[figure], f.Median(0), 400, "the forecast given is left alone")

		later := s
		later.Day[23] = 5000
		want, _, err := m.forecast(f, s, true)
		require.NoError(t, err)
		got, _, err := m.forecast(f, later, true)
		require.NoError(t, err)
		assert.Equal(t, want, got, "an hour to come is not read")
	}
}

func TestTodayAbstains(t *testing.T) {
	m, err := Today()
	require.NoError(t, err)
	past := func(figure, n int) []PastDay {
		out := make([]PastDay, n)
		for i := range out {
			out[i].Hours = aDay(figure)
		}
		return out
	}
	forecast := func(figure, from int) *Forecast {
		f := &Forecast{Metric: dailyChannels[figure].Name, From: from, Ahead: make([]Quantiles, DailyHorizon)}
		for l := range f.first {
			f.first[l] = 70 + float64(l-mid)
		}
		return f
	}
	gone := aDay(HeartRateMean)
	for h := range 8 {
		gone[h] = math.NaN()
	}
	for name, c := range map[string]struct {
		f *Forecast
		s SoFar
	}{
		"before one":        {forecast(StepCount, 0), SoFar{0.5, aDay(StepCount), past(StepCount, 28)}},
		"few days":          {forecast(StepCount, 0), SoFar{12, aDay(StepCount), past(StepCount, TodayFew-1)}},
		"tomorrow":          {forecast(StepCount, 1), SoFar{12, aDay(StepCount), past(StepCount, 28)}},
		"another figure":    {forecast(SleepMinutes, 0), SoFar{12, aDay(StepCount), past(StepCount, 28)}},
		"most hours silent": {forecast(HeartRateMean, 0), SoFar{12, gone, past(HeartRateMean, 28)}},
	} {
		got, ok, err := m.forecast(c.f, c.s, true)
		require.NoError(t, err, name)
		assert.False(t, ok, name)
		assert.Same(t, c.f, got, name)
	}
	for _, at := range []float64{-1, 25, math.NaN()} {
		_, _, err := m.Forecast(forecast(StepCount, 0), SoFar{At: at})
		assert.Error(t, err)
	}

	strict := *m
	strict.metrics = append([]Metric(nil), m.metrics...)
	strict.metrics[0].Served, strict.metrics[1].Served = false, true
	_, ok, err := strict.Forecast(forecast(StepCount, 0), SoFar{12, aDay(StepCount), past(StepCount, 28)})
	require.NoError(t, err)
	assert.False(t, ok, "a figure that failed its test is not served")
	_, ok, err = strict.Forecast(forecast(HeartRateMean, 0), SoFar{12, aDay(HeartRateMean), past(HeartRateMean, 28)})
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestDailyServesOnlyWhatPassed(t *testing.T) {
	m, err := Daily()
	require.NoError(t, err)
	strict := *m
	strict.metrics = append([]Metric(nil), m.metrics...)
	for i := range strict.metrics {
		strict.metrics[i].Served = i == StepCount
	}
	got, err := strict.Forecast(someDays(60), time.Monday)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "step_count", got[0].Metric)
}

func TestDailyIgnoresImpossibleValues(t *testing.T) {
	m, err := Daily()
	require.NoError(t, err)
	clean, dirty := someDays(60), someDays(60)
	for _, i := range []int{10, 58} {
		clean[i][RestingHeartRate] = math.NaN()
		dirty[i][RestingHeartRate] = 0
	}
	dirty[30][StepCount], clean[30][StepCount] = math.Inf(1), math.NaN()
	want, err := m.forecast(clean, time.Monday, true)
	require.NoError(t, err)
	got, err := m.forecast(dirty, time.Monday, true)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestGlucoseAbstains(t *testing.T) {
	m, err := Glucose()
	require.NoError(t, err)
	_, err = m.Forecast(someSteps(200), 100)
	require.NoError(t, err)

	_, err = m.Forecast(someSteps(glucoseHistory), 100)
	require.ErrorIs(t, err, ErrNotEnough, "too short")
	gone := someSteps(200)
	gone[199].Glucose = math.NaN()
	_, err = m.Forecast(gone, 100)
	require.ErrorIs(t, err, ErrNotEnough, "nothing now")
	every := func(n int) []GlucoseStep {
		out := someSteps(200)
		for i := range out {
			if (199-i)%n > 0 {
				out[i].Glucose = math.NaN()
			}
		}
		return out
	}
	_, err = m.Forecast(every(3), 100)
	require.NoError(t, err, "a sensor that reads every 15 minutes")
	_, err = m.Forecast(every(6), 100)
	require.ErrorIs(t, err, ErrNotEnough, "every half hour is too sparse")

	_, err = m.Forecast(someSteps(200), GlucoseDay)
	assert.Error(t, err)
}

func TestGlucoseWithMeal(t *testing.T) {
	m, err := Glucose()
	require.NoError(t, err)
	base, err := m.Forecast(someSteps(200), 100)
	require.NoError(t, err)
	before := append([]Quantiles(nil), base.Ahead...)

	none, err := m.WithMeal(base, 3, 0)
	require.NoError(t, err)
	for h := range none.Ahead {
		assert.InDeltaSlice(t, base.Ahead[h][:], none.Ahead[h][:], 1e-9, "a meal without carbohydrates")
	}
	small, err := m.WithMeal(base, 3, 20)
	require.NoError(t, err)
	large, err := m.WithMeal(base, 3, 80)
	require.NoError(t, err)
	assert.Equal(t, base.Ahead[:3], large.Ahead[:3], "nothing moves before the meal")
	for h := 3; h < GlucoseHorizon; h++ {
		assert.InDelta(t, 2*(small.Median(h)-base.Median(h)), large.Median(h)-base.Median(h), 1e-9, "the square root of the dose")
		low, high := base.Interval(h, 0.9)
		l, u := large.Interval(h, 0.9)
		assert.Greater(t, u-l, high-low, "a meal makes the forecast less certain")
	}
	assert.Greater(t, large.Median(12)-base.Median(12), 5.0, "45 minutes after 80 g")
	assert.Equal(t, before, base.Ahead, "the forecast given is left alone")

	for _, bad := range []struct {
		ahead int
		carbs float64
	}{{-1, 50}, {GlucoseHorizon, 50}, {0, -1}, {0, MaxMealCarbs + 1}, {0, math.NaN()}} {
		_, err := m.WithMeal(base, bad.ahead, bad.carbs)
		assert.Error(t, err, "%+v", bad)
	}
}

func TestModelFileErrors(t *testing.T) {
	for name, b := range map[string][]byte{
		"empty":       nil,
		"not a model": []byte("something else entirely"),
		"long header": append([]byte(magic), 0xff, 0xff, 0xff, 0x7f, '{'),
		"cut short":   dailyFile[:len(dailyFile)-2],
		"too long":    append(append([]byte(nil), dailyFile...), 0, 0),
		"glucose":     glucoseFile,
	} {
		_, err := parseDaily(b)
		assert.Error(t, err, name)
	}
	_, err := parseGlucose(dailyFile)
	assert.Error(t, err)
	for name, b := range map[string][]byte{"empty": nil, "daily": dailyFile, "cut short": todayFile[:len(todayFile)-2]} {
		_, err := parseToday(b)
		assert.Error(t, err, name)
	}
}

func TestHalf(t *testing.T) {
	for bits, want := range map[uint16]float64{0: 0, 0x3c00: 1, 0xc000: -2, 0x3555: 0.333251953125, 1: math.Ldexp(1, -24), 0x7bff: 65504, 0xfc00: math.Inf(-1)} {
		assert.Equal(t, want, half(bits))
	}
	assert.True(t, math.IsNaN(half(0x7e00)))
}

func BenchmarkDaily(b *testing.B) {
	m, err := Daily()
	require.NoError(b, err)
	days := someDays(365)
	for b.Loop() {
		_, _ = m.Forecast(days, time.Monday)
	}
}

func BenchmarkGlucose(b *testing.B) {
	m, err := Glucose()
	require.NoError(b, err)
	steps := someSteps(14 * GlucoseDay)
	for b.Loop() {
		_, _ = m.Forecast(steps, 100)
	}
}

// everythingServed is the daily model with every gate open.
func everythingServed(t *testing.T) *DailyModel {
	t.Helper()
	m, err := Daily()
	require.NoError(t, err)
	open := *m
	open.metrics = append([]Metric(nil), m.metrics...)
	for i := range open.metrics {
		open.metrics[i].Served = true
	}
	return &open
}

// A replayed forecast is the forecast that morning would have had: nothing
// recorded later changes it.
func TestDailyReplay(t *testing.T) {
	m := everythingServed(t)
	days := someDays(60) // the last one is a Thursday, and not over
	got, err := m.Replay(t.Context(), days, time.Thursday, 1, []int{1})
	require.NoError(t, err)
	require.Len(t, got, 3)

	then, err := m.Forecast(days[:59], time.Wednesday)
	require.NoError(t, err)
	for i, f := range then {
		c := channelIndex(f.Metric)
		// Wednesday morning knew its night, and forecast Thursday's and its own steps.
		is, was := 59, 58
		if c == StepCount {
			is, was = 58, 57
		}
		assert.Equal(t, f.Metric, got[i].Metric)
		assert.Equal(t, 1, got[i].N)
		assert.InDelta(t, math.Abs(days[is][c]-f.Median(0)), got[i].MAE, 1e-9)
		assert.InDelta(t, math.Abs(days[is][c]-days[was][c]), got[i].LastValueMAE, 1e-9)
	}

	got, err = m.Replay(t.Context(), days, time.Thursday, 20, []int{1, 14})
	require.NoError(t, err)
	require.Len(t, got, 6)
	assert.Equal(t, 20, got[0].N)
	assert.Equal(t, 7, got[1].N, "14 days ahead of day i is on record for 7 of the 20")
	for _, s := range got {
		assert.True(t, s.Within90 >= 0 && s.Within90 <= 1)
	}

	days[59][StepCount] = 70000
	again, err := m.Replay(t.Context(), days, time.Thursday, 20, []int{1, 14})
	require.NoError(t, err)
	assert.Equal(t, got, again, "a day in progress is compared with nothing")

	got, err = m.Replay(t.Context(), nil, time.Thursday, 20, []int{1})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestGlucoseReplay(t *testing.T) {
	m, err := Glucose()
	require.NoError(t, err)
	steps := someSteps(200)
	got, err := m.Replay(t.Context(), steps, 5, 1, 1, []int{1, 2})
	require.NoError(t, err)
	require.Len(t, got, 1, "two steps ahead of the one before last is not known")
	then, err := m.Forecast(steps[:199], 4)
	require.NoError(t, err)
	assert.InDelta(t, math.Abs(steps[199].Glucose-then.Median(0)), got[0].MAE, 1e-9)

	got, err = m.Replay(t.Context(), steps, 5, 100, 12, []int{6})
	require.NoError(t, err)
	assert.Equal(t, 8, got[0].N, "one an hour, where six hours came before and half an hour comes after")

	got, err = m.Replay(t.Context(), steps[:50], 5, 100, 12, []int{6})
	require.NoError(t, err)
	assert.Empty(t, got, "too short a record")
}
