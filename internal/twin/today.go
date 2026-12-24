// SPDX-License-Identifier: AGPL-3.0-only

package twin

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
)

// The day that has begun. ml/twin/today.py holds the same numbers.
const (
	// TodayBack is how many days back say what is usual, and TodayFew how many
	// of them have to hold the figure.
	TodayBack = 28
	TodayFew  = 5

	todayRoot  = 20.0 // smallest root of a forecast of steps
	todayBeats = 4.0  // smallest width of a forecast of the heart rate, bpm
	todayWaves = 3
	todayClock = 2*todayWaves + 1
	stepFacts  = 11 + todayClock
	beatFacts  = 7 + todayClock
)

// todayHours are the parts of the day that are calibrated apart.
var todayHours = [...][2]int{{1, 9}, {9, 15}, {15, 20}, {20, 24}}

type todayConstants struct {
	Back  int      `json:"back"`
	Few   int      `json:"few"`
	Root  float64  `json:"root"`
	Beats float64  `json:"beats"`
	Waves int      `json:"waves"`
	Hours [][2]int `json:"hours"`
}

// Hours is a figure by the hour of a local day, NaN where unknown: the steps
// of the hour, or its mean heart rate.
type Hours [24]float64

// SoFar is what the hours say of a day that has begun.
type SoFar struct {
	// At is how many hours of the day have passed. The hours after it are not
	// read, and the hour it falls in is read as unfinished.
	At  float64
	Day Hours
	// Past holds the days before that hold the figure, of the last TodayBack.
	Past []PastDay
}

// PastDay is one of the days that say what is usual.
type PastDay struct {
	Hours
	SameWeekday bool // as the day that has begun
}

// rest is the small network of one figure: three layers, from the facts to the
// quantiles around where the day would end if it went on as usual.
type rest struct{ one, two, head linear }

func newRest(t map[string][]float64, facts int) (*rest, error) {
	width := len(t["one.bias"])
	lin := func(name string, in, out int) (linear, bool) {
		w, b := t[name+".weight"], t[name+".bias"]
		return linear{matrix{out, in, w}, b}, out > 0 && len(w) == in*out && len(b) == out
	}
	var n rest
	var ok [3]bool
	n.one, ok[0] = lin("one", facts, width)
	n.two, ok[1] = lin("two", width, width)
	n.head, ok[2] = lin("head", width, numLevels)
	if ok != [3]bool{true, true, true} || len(t) != 6 {
		return nil, errors.New("twin: a network of the day in progress has another shape")
	}
	return &n, nil
}

func (n *rest) forward(x []float64, start float64) (q Quantiles) {
	silu := func(l linear, x []float64) []float64 {
		out := make([]float64, len(l.b))
		l.apply(out, x)
		for i, v := range out {
			out[i] = v / (1 + math.Exp(-v))
		}
		return out
	}
	n.head.apply(q[:], silu(n.two, silu(n.one, x)))
	gap := func(v float64) float64 { return math.Log1p(math.Exp(v - 2)) }
	q[mid] += start
	for l := mid + 1; l < numLevels; l++ {
		q[l] = q[l-1] + gap(q[l])
	}
	for l := mid - 1; l >= 0; l-- {
		q[l] = q[l+1] - gap(q[l])
	}
	return q
}

// TodayModel turns the forecast a day began with into one that knows its hours so far.
type TodayModel struct {
	version  string
	nets     [2][]*rest // steps, mean heart rate
	widening []float64  // by figure, part of the day and half
	metrics  []Metric
}

//go:embed today.bin
var todayFile []byte

var defaultToday = sync.OnceValues(func() (*TodayModel, error) { return parseToday(todayFile) })

// Today returns the embedded model of the day in progress.
func Today() (*TodayModel, error) { return defaultToday() }

func parseToday(b []byte) (*TodayModel, error) {
	h, tensors, err := parseTensors(b)
	if err != nil {
		return nil, err
	}
	want := todayConstants{TodayBack, TodayFew, todayRoot, todayBeats, todayWaves, todayHours[:]}
	var got todayConstants
	if err := json.Unmarshal(h.Constants, &got); err != nil || !reflect.DeepEqual(got, want) {
		return nil, errors.New("twin: the model of the day in progress was trained with other hours than this package")
	}
	if len(h.Widening) != 2*len(todayHours)*2 || len(h.Metrics) != 2 || len(tensors)%2 != 0 ||
		h.Metrics[0].Name != dailyChannels[StepCount].Name || h.Metrics[1].Name != dailyChannels[HeartRateMean].Name {
		return nil, errors.New("twin: the calibration of the day in progress has the wrong size")
	}
	m := &TodayModel{version: h.Version, widening: h.Widening, metrics: h.Metrics}
	for i, t := range tensors {
		figure, facts := 2*i/len(tensors), stepFacts
		if figure == 1 {
			facts = beatFacts
		}
		n, err := newRest(t, facts)
		if err != nil {
			return nil, err
		}
		m.nets[figure] = append(m.nets[figure], n)
	}
	return m, nil
}

// Version names the trained model.
func (m *TodayModel) Version() string { return m.version }

// Metrics lists its two figures with their verdict on the test people.
func (m *TodayModel) Metrics() []Metric { return m.metrics }

// Forecast is f, a forecast of the daily model that begins today, with its
// first day replaced by one that knows the hours so far. It returns f and false
// for a figure without such a model or not good enough at, and when the
// hours say too little: nothing of the first hour, fewer than TodayFew days
// before, or a heart rate known for less than half of the time.
func (m *TodayModel) Forecast(f *Forecast, s SoFar) (*Forecast, bool, error) {
	return m.forecast(f, s, false)
}

func (m *TodayModel) forecast(f *Forecast, s SoFar, all bool) (*Forecast, bool, error) {
	if !(s.At >= 0 && s.At <= 24) {
		return nil, false, fmt.Errorf("twin: %g hours are not in a day", s.At)
	}
	figure := 0
	for figure < len(m.metrics) && m.metrics[figure].Name != f.Metric {
		figure++
	}
	if figure == len(m.metrics) || !all && !m.metrics[figure].Served || f.From != 0 || len(f.Ahead) == 0 ||
		s.At < 1 || s.At == 24 || len(s.Past) < TodayFew {
		return f, false, nil
	}
	var x []float64
	var start float64
	var end func(y float64) float64 // from the network's unit to the figure's
	if figure == 0 {
		x, start, end = s.steps(&f.first)
	} else if x, start, end = s.beats(&f.first); x == nil {
		return f, false, nil
	}
	var q Quantiles
	for _, n := range m.nets[figure] {
		for l, v := range n.forward(x, start) {
			q[l] += v / float64(len(m.nets[figure]))
		}
	}
	part := 0
	for part < len(todayHours)-1 && int(s.At) >= todayHours[part][1] {
		part++
	}
	k := m.widening[2*(figure*len(todayHours)+part):]
	widen(&q, k[0], k[1])
	for l, v := range q {
		q[l] = end(v)
	}
	out := *f
	out.Ahead = append([]Quantiles{q}, f.Ahead[1:]...)
	return &out, true, nil
}

// Reads tells whether the model knows a daily figure and is good enough at it.
func (m *TodayModel) Reads(metric string) bool {
	for _, x := range m.metrics {
		if x.Name == metric {
			return x.Served
		}
	}
	return false
}

// Value is what the hours so far come to: the steps taken, or the mean heart
// rate of the time on record, NaN without any.
func (s *SoFar) Value(metric string) float64 {
	total, n := 0.0, 0.0
	for h, v := range s.Day {
		p := passed(s.At, h)
		if p == 0 || math.IsNaN(v) {
			continue
		}
		if metric == dailyChannels[StepCount].Name {
			total, n = total+v, 1
		} else {
			total, n = total+p*v, n+p
		}
	}
	return total / n
}

// passed is the part of an hour that is over at time t.
func passed(t float64, hour int) float64 { return min(max(t-float64(hour), 0), 1) }

// until is the sum of the hours up to t, a part of an hour counted as it passes.
func (d *Hours) until(t float64) float64 {
	s := 0.0
	for h, v := range d {
		if p := passed(t, h); p > 0 && !math.IsNaN(v) {
			s += p * v
		}
	}
	return s
}

func root(v float64) float64 { return math.Sqrt(max(v, 0)) }

func clockFacts(x []float64, t float64) []float64 {
	for k := 1; k <= todayWaves; k++ {
		sin, cos := math.Sincos(float64(k) * 2 * math.Pi * t / 24)
		x = append(x, sin, cos)
	}
	return append(x, t/24)
}

// steps gathers the facts of a day of steps. What is left of it is forecast as
// a root, in units of the root of the morning's forecast q.
func (s *SoFar) steps(q *Quantiles) (x []float64, start float64, end func(float64) float64) {
	unit := max(q[mid], todayRoot)
	n, same, sameRest := float64(len(s.Past)), 0.0, 0.0
	// Of today and of the usual day: all until now, in the last hour, in the last three.
	var now, usual [3]float64
	left := 0.0
	since := func(d *Hours) (v [3]float64) {
		all := d.until(s.At)
		return [3]float64{all, all - d.until(max(s.At-1, 0)), all - d.until(max(s.At-3, 0))}
	}
	// The hour that is not over holds only what was counted in it so far.
	today := s.Day
	if h := int(s.At); h < 24 {
		if p := passed(s.At, h); p > 0 {
			today[h] /= p
		}
	}
	now = since(&today)
	for i := range s.Past {
		d := &s.Past[i]
		v := since(&d.Hours)
		for j := range usual {
			usual[j] += v[j] / n
		}
		after := d.until(24) - v[0]
		left += after / n
		if d.SameWeekday {
			same, sameRest = same+1, sameRest+after
		}
	}
	if same == 0 {
		same, sameRest = 1, left
	}
	x = make([]float64, 0, stepFacts)
	for _, v := range [...]float64{left, sameRest / same, now[0], usual[0], now[1], usual[1], now[2], usual[2]} {
		x = append(x, root(v)/unit)
	}
	start = x[0]
	x = append(x, (q[high90]-q[low90])/unit, math.Log(unit/80), n/TodayBack)
	return clockFacts(x, s.At), start, func(y float64) float64 {
		y = max(y, 0) * unit
		return now[0] + y*y
	}
}

// beats gathers the facts of a day's mean heart rate, nil when too little of it is known.
func (s *SoFar) beats(q *Quantiles) (x []float64, start float64, end func(float64) float64) {
	var usual Hours
	mean, hours := 0.0, 0.0
	for h := range usual {
		n := 0.0
		for i := range s.Past {
			if v := s.Past[i].Hours[h]; !math.IsNaN(v) {
				usual[h], n = usual[h]+v, n+1
			}
		}
		if usual[h] /= n; n > 0 {
			mean, hours = mean+usual[h], hours+1
		}
	}
	if hours == 0 {
		return nil, 0, nil
	}
	mean /= hours
	for h := range usual {
		if math.IsNaN(usual[h]) {
			usual[h] = mean
		}
	}
	mean = 0
	var known, day, byNow, rest, late, lately float64
	for h, v := range s.Day {
		p := passed(s.At, h)
		mean += usual[h] / 24
		rest += (1 - p) * usual[h]
		if p == 0 || math.IsNaN(v) {
			continue
		}
		known, day, byNow = known+p, day+p*v, byNow+p*usual[h]
		w := p - passed(s.At-3, h)
		late, lately = late+w, lately+w*(v-usual[h])
	}
	if known < max(1, s.At/2) {
		return nil, 0, nil
	}
	if late > 0 {
		lately /= late
	}
	unit, middle := max(q[high90]-q[low90], todayBeats), q[mid]
	// The part still to come is weighed as if it were all recorded.
	start = ((day+rest)/(known+24-s.At) - middle) / unit
	x = append(make([]float64, 0, beatFacts), (day-byNow)/known/unit, start, lately/unit, (mean-middle)/unit, unit/10, known/24, float64(len(s.Past))/TodayBack)
	return clockFacts(x, s.At), start, func(y float64) float64 { return middle + y*unit }
}
