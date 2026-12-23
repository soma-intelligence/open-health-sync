// SPDX-License-Identifier: AGPL-3.0-only

package twin

import (
	_ "embed"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"sync"
	"time"
)

// Daily channels, in the order the network reads them.
const (
	RestingHeartRate = iota
	HRV
	HeartRateMean
	RespiratoryRate
	SkinTemperatureDeviation
	SleepMinutes
	AwakeMinutes
	DeepMinutes
	REMMinutes
	SleepMidpoint
	StepCount
	ActiveMinutes
	NumDaily
)

// channel is one daily figure: the space the network works in, the range a
// day has to be in to count, and whether a person can decide it.
type channel struct {
	Name      string  `json:"name"`
	Unit      string  `json:"unit"`
	Transform string  `json:"transform"`
	Low       float64 `json:"low"`
	High      float64 `json:"high"`
	Plan      bool    `json:"plan"`
}

var dailyChannels = [NumDaily]channel{
	{"resting_heart_rate", "bpm", "id", 30, 130, false},
	{"hrv_rmssd", "ms", "log", 3, 300, false},
	{"heart_rate_mean", "bpm", "id", 35, 150, false},
	{"respiratory_rate", "breaths/min", "id", 6, 35, false},
	{"skin_temperature_deviation", "degC", "id", -6, 6, false},
	{"sleep_minutes", "min", "id", 90, 960, true},
	{"awake_minutes", "min", "sqrt", 0, 360, false},
	{"deep_minutes", "min", "sqrt", 0, 360, false},
	{"rem_minutes", "min", "sqrt", 0, 360, false},
	{"sleep_midpoint", "h", "id", -6, 14, true},
	{"step_count", "count", "sqrt", 100, 80000, true},
	{"active_minutes", "min", "sqrt", 0, 720, true},
}

func (c *channel) forward(v float64) float64 {
	switch c.Transform {
	case "log":
		return math.Log(v)
	case "sqrt":
		return math.Sqrt(v)
	}
	return v
}

func (c *channel) inverse(z float64) float64 {
	switch c.Transform {
	case "log":
		return math.Exp(z)
	case "sqrt":
		return max(z, 0) * max(z, 0)
	}
	return z
}

// The daily window. ml/twin/windows.py holds the same numbers.
const (
	dailyHistory   = 56
	DailyHorizon   = 14  // days the daily model forecasts
	DailyYear      = 365 // days of history the daily model uses at most
	dailyMinSeen   = 7   // days a figure needs in the window to be forecast
	dailyFew       = 14  // days in the window under which a figure's interval is calibrated apart
	dailyPriorDays = 7.0 // weight of the population's spread in the personal one
	clip           = 8.0
)

var dailyMeans = [...]int{3, 7, 14, 28, dailyHistory}

const dailyFeatures = len(dailyMeans) + 3

type dailyConstants struct {
	History   int       `json:"history"`
	Horizon   int       `json:"horizon"`
	MinSeen   int       `json:"min_seen"`
	Few       int       `json:"few"`
	PriorDays float64   `json:"prior_days"`
	Clip      float64   `json:"clip"`
	Means     []int     `json:"means"`
	Year      int       `json:"year"`
	Channels  []channel `json:"channels"`
}

type dailyPopulation struct {
	Mean    []float64 `json:"mean"`
	Between []float64 `json:"between"`
	Within  []float64 `json:"within"`
}

// Day holds one local day's figures in their units, NaN where unknown. The
// night that ends on a day's morning belongs to that day; a midpoint is in
// hours from its midnight, negative before it.
type Day [NumDaily]float64

// NoDay is a day without any figure.
func NoDay() Day {
	var d Day
	for i := range d {
		d[i] = math.NaN()
	}
	return d
}

func (d *Day) empty() bool {
	for i := range d {
		if !math.IsNaN(d[i]) {
			return false
		}
	}
	return true
}

// Forecast is one figure over the steps ahead.
type Forecast struct {
	Metric string
	Unit   string
	// Ahead holds the distribution of each step ahead, the next one first.
	Ahead []Quantiles
}

// Median is the forecast's middle value h steps ahead, from 0.
func (f *Forecast) Median(h int) float64 { return f.Ahead[h][mid] }

// Interval is the central interval that holds the value with probability p
// (0.5, 0.8, 0.9 or 0.95), h steps ahead, from 0.
func (f *Forecast) Interval(h int, p float64) (low, high float64) {
	for i, l := range Levels {
		if math.Abs(l-(1-p)/2) < 1e-9 {
			return f.Ahead[h][i], f.Ahead[h][numLevels-1-i]
		}
	}
	return math.NaN(), math.NaN()
}

// DailyModel is the trained daily model.
type DailyModel struct {
	version  string
	nets     []*network
	pops     []dailyPopulation
	widening []float64 // by few days or not, step ahead, figure and half
	metrics  []Metric
}

//go:embed daily.bin
var dailyFile []byte

var defaultDaily = sync.OnceValues(func() (*DailyModel, error) { return parseDaily(dailyFile) })

// Daily returns the embedded daily model.
func Daily() (*DailyModel, error) { return defaultDaily() }

func parseDaily(b []byte) (*DailyModel, error) {
	h, nets, err := parseFile(b)
	if err != nil {
		return nil, err
	}
	want := dailyConstants{dailyHistory, DailyHorizon, dailyMinSeen, dailyFew, dailyPriorDays, clip, dailyMeans[:], DailyYear, dailyChannels[:]}
	var got dailyConstants
	if err := json.Unmarshal(h.Constants, &got); err != nil || !reflect.DeepEqual(got, want) {
		return nil, errors.New("twin: the daily model was trained with other windows than this package")
	}
	if len(h.Widening) != 2*DailyHorizon*NumDaily*2 || len(h.Metrics) != NumDaily {
		return nil, errors.New("twin: the daily calibration has the wrong size")
	}
	m := &DailyModel{version: h.Version, nets: nets, widening: h.Widening, metrics: h.Metrics}
	for i, n := range nets {
		if n.History != dailyHistory || n.Horizon != DailyHorizon || n.Channels != NumDaily ||
			n.Targets != NumDaily || n.Features != dailyFeatures || n.Who != 3*NumDaily || n.Clock != 8 {
			return nil, errors.New("twin: the daily network has another shape")
		}
		var p dailyPopulation
		if err := json.Unmarshal(h.Networks[i].Population, &p); err != nil ||
			len(p.Mean) != NumDaily || len(p.Between) != NumDaily || len(p.Within) != NumDaily {
			return nil, errors.New("twin: the daily population has the wrong size")
		}
		m.pops = append(m.pops, p)
	}
	return m, nil
}

// Version names the trained model.
func (m *DailyModel) Version() string { return m.version }

// Metrics lists every figure with its verdict on the test people.
func (m *DailyModel) Metrics() []Metric { return m.metrics }

// Forecast reads consecutive days, oldest first, and returns the figures it
// can forecast for the DailyHorizon days after the last one. last is the
// weekday of the last day. A figure seen on fewer than 7 of the last 56 days
// is left out, as is one the model is not good enough at (Metric.Served).
func (m *DailyModel) Forecast(days []Day, last time.Weekday) ([]Forecast, error) {
	return m.forecast(days, last, false)
}

func (m *DailyModel) forecast(days []Day, last time.Weekday, all bool) ([]Forecast, error) {
	w := newDailyWindow(days)
	var out []Forecast
	sum := make([]Quantiles, DailyHorizon*NumDaily)
	for i, n := range m.nets {
		in, loc, scale := w.input(&m.pops[i], last)
		q, err := n.forward(in)
		if err != nil {
			return nil, err
		}
		for j := range q {
			c := j % NumDaily
			for l := range q[j] {
				sum[j][l] += (q[j][l]*scale[c] + loc[c]) / float64(len(m.nets))
			}
		}
	}
	for c := range NumDaily {
		if w.seen[c] < dailyMinSeen || !all && !m.metrics[c].Served {
			continue
		}
		k := m.widening
		if w.seen[c] >= dailyFew {
			k = k[len(k)/2:]
		}
		f := Forecast{Metric: dailyChannels[c].Name, Unit: dailyChannels[c].Unit, Ahead: make([]Quantiles, DailyHorizon)}
		for h := range DailyHorizon {
			at := h*NumDaily + c
			widen(&sum[at], k[2*at], k[2*at+1])
			for l, v := range sum[at] {
				f.Ahead[h][l] = dailyChannels[c].inverse(v)
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// widen stretches the lower and the upper half around the median.
func widen(q *Quantiles, low, up float64) {
	m := q[mid]
	for l := range q {
		if around := q[l] - m; around < 0 {
			q[l] = m + around*low
		} else {
			q[l] = m + around*up
		}
	}
}

// dailyWindow is the part of a window that no population enters.
type dailyWindow struct {
	z, m  [dailyHistory][NumDaily]float64 // transformed values (0 where unknown) and which exist
	seen  [NumDaily]int
	loc   [NumDaily]float64
	sq    [NumDaily]float64 // sum of squares around loc
	year  [NumDaily]float64 // mean of the year, valid where older
	older [NumDaily]bool
}

func newDailyWindow(days []Day) *dailyWindow {
	for len(days) > 0 && days[0].empty() {
		days = days[1:]
	}
	if len(days) > DailyYear {
		days = days[len(days)-DailyYear:]
	}
	w := &dailyWindow{}
	for c := range NumDaily {
		ch := &dailyChannels[c]
		total, n := 0.0, 0
		for i := range days {
			v := dailyValue(&days[i], c)
			if math.IsNaN(v) {
				continue
			}
			v = ch.forward(v)
			total += v
			n++
			if at := i - len(days) + dailyHistory; at >= 0 {
				w.z[at][c], w.m[at][c] = v, 1
				w.seen[c]++
				w.loc[c] += v
			}
		}
		w.loc[c] /= float64(max(w.seen[c], 1))
		for t := range dailyHistory {
			if w.m[t][c] > 0 {
				w.sq[c] += (w.z[t][c] - w.loc[c]) * (w.z[t][c] - w.loc[c])
			}
		}
		if len(days) > dailyHistory && n > 0 {
			w.older[c], w.year[c] = true, total/float64(n)
		}
	}
	return w
}

func clamp(v float64) float64 { return min(max(v, -clip), clip) }

// input builds the window one network reads: personal units, with the spread
// drawn towards that network's population.
func (w *dailyWindow) input(p *dailyPopulation, last time.Weekday) (*input, *[NumDaily]float64, *[NumDaily]float64) {
	in := &input{z: make([]float64, dailyHistory*NumDaily), m: make([]float64, dailyHistory*NumDaily),
		plan: make([]float64, DailyHorizon*NumDaily), given: make([]float64, DailyHorizon*NumDaily), // nothing is told
		features: make([]float64, DailyHorizon*NumDaily*dailyFeatures), who: make([]float64, 3*NumDaily),
		clock: make([]int, dailyHistory+DailyHorizon)}
	var scale [NumDaily]float64
	for c := range NumDaily {
		n := float64(w.seen[c])
		scale[c] = math.Sqrt((dailyPriorDays*p.Within[c]*p.Within[c] + w.sq[c]) / (dailyPriorDays + n))
		if w.seen[c] > 0 {
			in.who[c] = (w.loc[c] - p.Mean[c]) / p.Between[c]
		}
		in.who[NumDaily+c] = math.Log(scale[c] / p.Within[c])
		in.who[2*NumDaily+c] = n / dailyHistory
		var z, m [dailyHistory]float64
		for t := range dailyHistory {
			if w.m[t][c] > 0 {
				z[t], m[t] = clamp((w.z[t][c]-w.loc[c])/scale[c]), 1
				in.z[t*NumDaily+c], in.m[t*NumDaily+c] = z[t], 1
			}
		}
		year := 0.0
		if w.older[c] {
			year = clamp((w.year[c] - w.loc[c]) / scale[c])
		}
		dailySimple(in.features, c, &z, &m, year)
	}
	for t := range in.clock {
		// Monday is 0; the last day of the history is step dailyHistory-1.
		in.clock[t] = ((int(last)+6+t-(dailyHistory-1))%7 + 7) % 7
	}
	return in, &w.loc, &scale
}

// dailySimple fills the simple forecasts of one channel: recent means, each
// falling back to the next longer one, the last value, the same weekday's
// mean and the year's mean.
func dailySimple(features []float64, c int, z, m *[dailyHistory]float64, year float64) {
	var f [dailyFeatures]float64
	prev := 0.0
	for i := len(dailyMeans) - 1; i >= 0; i-- {
		s, n := 0.0, 0.0
		for t := dailyHistory - dailyMeans[i]; t < dailyHistory; t++ {
			s, n = s+z[t], n+m[t]
		}
		if n > 0 {
			prev = s / n
		}
		f[i] = prev
	}
	last, week, longest := len(dailyMeans), len(dailyMeans)+1, f[len(dailyMeans)-1]
	f[last] = f[0]
	for t := dailyHistory - 1; t >= 0; t-- {
		if m[t] > 0 {
			f[last] = z[t]
			break
		}
	}
	f[week+1] = year
	for h := range DailyHorizon {
		s, n := 0.0, 0.0
		for t := dailyHistory + h - 7*((h+7)/7); t >= 0; t -= 7 {
			s, n = s+z[t], n+m[t]
		}
		f[week] = longest
		if n > 0 {
			f[week] = s / n
		}
		copy(features[(h*NumDaily+c)*dailyFeatures:], f[:])
	}
}
