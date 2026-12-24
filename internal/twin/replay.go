// SPDX-License-Identifier: AGPL-3.0-only

package twin

import (
	"context"
	"errors"
	"math"
	"time"
)

// Score is how the forecasts made at past moments of one person compare with
// what was recorded afterwards.
type Score struct {
	Metric string
	Unit   string
	Ahead  int // steps ahead, from 1
	N      int // forecasts compared
	// MAE is the mean absolute error of the median, LastValueMAE that of
	// repeating the last known value: the forecast is worth something when it
	// is the smaller of the two.
	MAE, LastValueMAE float64
	// Within90 is the share of values inside the 90% interval; near 0.9 when
	// the stated uncertainty is right.
	Within90 float64
}

func (s *Score) add(value, last, median, low, high float64) {
	s.N++
	s.MAE += math.Abs(value - median)
	s.LastValueMAE += math.Abs(value - last)
	if value >= low && value <= high {
		s.Within90++
	}
}

// means turns the sums of the scores that hold anything into means.
func means(scores []Score) []Score {
	out := make([]Score, 0, len(scores))
	for _, s := range scores {
		if s.N > 0 {
			n := float64(s.N)
			s.MAE, s.LastValueMAE, s.Within90 = s.MAE/n, s.LastValueMAE/n, s.Within90/n
			out = append(out, s)
		}
	}
	return out
}

// Replay makes the forecast of the morning of each of the last origins days
// before today, reading only what was known then, and scores the steps ahead
// (from 1: the first day of the forecast). The last day is today, as in
// Forecast; its activity is unfinished and compared with nothing.
func (m *DailyModel) Replay(ctx context.Context, days []Day, today time.Weekday, origins int, ahead []int) ([]Score, error) {
	scores := make([]Score, 0, NumDaily*len(ahead))
	at := map[string]int{}
	for i := max(len(days)-1-origins, 0); i < len(days)-1; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		back := len(days) - 1 - i
		got, err := m.Forecast(days[:i+1], time.Weekday(((int(today)-back)%7+7)%7))
		if err != nil {
			return nil, err
		}
		for f := range got {
			g := &got[f]
			c := channelIndex(g.Metric)
			from, ok := at[g.Metric]
			if !ok {
				from = len(scores)
				at[g.Metric] = from
				for _, a := range ahead {
					scores = append(scores, Score{Metric: g.Metric, Unit: g.Unit, Ahead: a})
				}
			}
			// What was known that morning: the night, and the activity up to the day before.
			newest, end := i, len(days)
			if !dailyChannels[c].Night {
				newest, end = i-1, len(days)-1
			}
			known := math.NaN()
			for j := newest; j >= 0 && math.IsNaN(known); j-- {
				known = dailyValue(&days[j], c)
			}
			for k, a := range ahead {
				day := i + g.From + a - 1
				if day >= end {
					continue
				}
				if v := dailyValue(&days[day], c); !math.IsNaN(v) {
					low, high := g.Interval(a-1, 0.9)
					scores[from+k].add(v, known, g.Median(a-1), low, high)
				}
			}
		}
	}
	return means(scores), nil
}

func channelIndex(name string) int {
	for c := range dailyChannels {
		if dailyChannels[c].Name == name {
			return c
		}
	}
	return -1
}

// dailyValue is a day's figure, NaN when it is outside the possible range.
func dailyValue(d *Day, c int) float64 {
	if ch := &dailyChannels[c]; d[c] >= ch.Low && d[c] <= ch.High {
		return d[c]
	}
	return math.NaN()
}

// Replay forecasts from the readings of the last span steps, at least every
// steps apart, reading only what came before, and scores the steps ahead
// (from 1). slot is the last step's place in its day.
func (m *GlucoseModel) Replay(ctx context.Context, steps []GlucoseStep, slot, span, every int, ahead []int) ([]Score, error) {
	scores := make([]Score, len(ahead))
	for k, a := range ahead {
		scores[k] = Score{Metric: m.metric.Name, Unit: m.metric.Unit, Ahead: a}
	}
	n := len(steps)
	for i := max(n-1-span, 0); i < n-1; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !plausibleGlucose(steps[i].Glucose) {
			continue
		}
		f, err := m.Forecast(steps[:i+1], ((slot-(n-1-i))%GlucoseDay+GlucoseDay)%GlucoseDay)
		if errors.Is(err, ErrNotEnough) {
			continue // too little before this one
		}
		if err != nil {
			return nil, err
		}
		for k, a := range ahead {
			if i+a < n && plausibleGlucose(steps[i+a].Glucose) {
				low, high := f.Interval(a-1, 0.9)
				scores[k].add(steps[i+a].Glucose, steps[i].Glucose, f.Median(a-1), low, high)
			}
		}
		i += every - 1
	}
	return means(scores), nil
}
