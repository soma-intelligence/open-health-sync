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
// day has to be in to count, whether a person can decide it, and whether it is
// known in the morning, once the night is over.
type channel struct {
	Name      string  `json:"name"`
	Unit      string  `json:"unit"`
	Transform string  `json:"transform"`
	Low       float64 `json:"low"`
	High      float64 `json:"high"`
	Plan      bool    `json:"plan"`
	Night     bool    `json:"night"`
}

var dailyChannels = [NumDaily]channel{
	{"resting_heart_rate", "bpm", "id", 30, 130, false, true},
	{"hrv_rmssd", "ms", "log", 3, 300, false, true},
	{"heart_rate_mean", "bpm", "id", 35, 150, false, false},
	{"respiratory_rate", "breaths/min", "id", 6, 35, false, true},
	{"skin_temperature_deviation", "degC", "id", -6, 6, false, true},
	{"sleep_minutes", "min", "id", 90, 960, true, true},
	{"awake_minutes", "min", "sqrt", 0, 360, false, true},
	{"deep_minutes", "min", "sqrt", 0, 360, false, true},
	{"rem_minutes", "min", "sqrt", 0, 360, false, true},
	{"sleep_midpoint", "h", "id", -6, 14, true, true},
	{"step_count", "count", "sqrt", 100, 80000, true, false},
	{"active_minutes", "min", "sqrt", 0, 720, true, false},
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
	speedPrior     = 7.0 // days the population's errors weigh in the choice of a person's speed
	clip           = 8.0
)

var (
	dailyMeans = [...]int{3, 7, 14, 28, dailyHistory}
	// dailySpeeds are how fast a personal level may follow the last days.
	dailySpeeds = [...]float64{0.05, 0.1, 0.2, 0.35, 0.6, 1}
)

const dailyFeatures = len(dailyMeans) + 4

type dailyConstants struct {
	History    int       `json:"history"`
	Horizon    int       `json:"horizon"`
	MinSeen    int       `json:"min_seen"`
	Few        int       `json:"few"`
	PriorDays  float64   `json:"prior_days"`
	Clip       float64   `json:"clip"`
	Means      []int     `json:"means"`
	Year       int       `json:"year"`
	Speeds     []float64 `json:"speeds"`
	SpeedPrior float64   `json:"speed_prior"`
	Channels   []channel `json:"channels"`
}

type dailyPopulation struct {
	Mean    []float64 `json:"mean"`
	Between []float64 `json:"between"`
	Within  []float64 `json:"within"`
	// Speeds is the squared error a day ahead of a level that follows at each
	// of dailySpeeds, per figure.
	Speeds [][]float64 `json:"speeds"`
}

func (p *dailyPopulation) complete() bool {
	for _, s := range p.Speeds {
		if len(s) != len(dailySpeeds) {
			return false
		}
	}
	return len(p.Mean) == NumDaily && len(p.Between) == NumDaily && len(p.Within) == NumDaily && len(p.Speeds) == NumDaily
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
	// From is the day of the first step of a daily figure: 0 for today, 1 for
	// tomorrow when today's value is known already. Zero for glucose.
	From int
	// Seen is on how many of the last 56 days a daily figure was read.
	Seen int
	// Ahead holds the distribution of each step ahead, the next one first.
	Ahead []Quantiles

	first Quantiles // the first step as the networks said it: TodayModel starts there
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
	want := dailyConstants{dailyHistory, DailyHorizon, dailyMinSeen, dailyFew, dailyPriorDays, clip, dailyMeans[:], DailyYear, dailySpeeds[:], speedPrior, dailyChannels[:]}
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
			n.Targets != NumDaily || n.Features != dailyFeatures || n.Who != 4*NumDaily || n.Clock != 8 {
			return nil, errors.New("twin: the daily network has another shape")
		}
		var p dailyPopulation
		if err := json.Unmarshal(h.Networks[i].Population, &p); err != nil || !p.complete() {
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
// can forecast. The last day is today, and today is its weekday: of today only
// the night that just ended is read, its activity being unfinished.
//
// A figure's forecast begins on the first day not known yet: today for the
// figures of the day, tomorrow for those of the night, or today for these too
// while last night is not on record. A figure seen on fewer than 7 of the last
// 56 days is left out, as is one the model is not good enough at (Metric.Served).
func (m *DailyModel) Forecast(days []Day, today time.Weekday) ([]Forecast, error) {
	return m.forecast(days, today, false)
}

func (m *DailyModel) forecast(days []Day, today time.Weekday, all bool) ([]Forecast, error) {
	if len(days) == 0 {
		return nil, nil
	}
	rows := paired(days)
	morning, err := m.run(rows, (today+6)%7, nil)
	if err != nil {
		return nil, err
	}
	var evening *dailyRun
	var out []Forecast
	for c := range NumDaily {
		ch := &dailyChannels[c]
		// The window of the evening before may hold one day more than the morning's.
		if !all && !m.metrics[c].Served || morning.w.seen[c]+1 < dailyMinSeen {
			continue
		}
		use, from := morning, 0
		if ch.Night {
			if !math.IsNaN(dailyValue(&days[len(days)-1], c)) {
				from = 1
			} else {
				// Last night is still to be told: it is forecast from the evening
				// before, when the activity of yesterday was known already.
				if evening == nil {
					n := len(rows) - 1
					if evening, err = m.run(rows[:n], (today+5)%7, &rows[n]); err != nil {
						return nil, err
					}
				}
				use = evening
			}
		}
		if use.w.seen[c] < dailyMinSeen {
			continue
		}
		k := m.widening
		if use.w.seen[c] >= dailyFew {
			k = k[len(k)/2:]
		}
		f := Forecast{Metric: ch.Name, Unit: ch.Unit, From: from, Seen: use.w.seen[c], Ahead: make([]Quantiles, DailyHorizon), first: use.q[c]}
		for h := range DailyHorizon {
			at := h*NumDaily + c
			q := use.q[at]
			widen(&q, k[2*at], k[2*at+1])
			for l, v := range q {
				f.Ahead[h][l] = ch.inverse(v)
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// paired puts a day's activity and the night after it into one row, dated by
// the day: the last row holds yesterday's activity and the night that ended
// today, the first one only a night.
func paired(days []Day) []Day {
	for len(days) > 1 && days[0].empty() {
		days = days[1:]
	}
	rows := make([]Day, len(days))
	for i := range rows {
		rows[i] = NoDay()
		for c := range NumDaily {
			if dailyChannels[c].Night {
				rows[i][c] = days[i][c]
			} else if i > 0 {
				rows[i][c] = days[i-1][c]
			}
		}
	}
	return rows
}

// dailyRun is what the networks make of one window: the mean of their
// quantiles, horizon x figures, in the channels' own spaces.
type dailyRun struct {
	w *dailyWindow
	q []Quantiles
}

// run forecasts the rows after the given ones. last is the weekday of the last
// row's day; next, if not nil, is the row after it, whose activity is told.
func (m *DailyModel) run(rows []Day, last time.Weekday, next *Day) (*dailyRun, error) {
	r := &dailyRun{newDailyWindow(rows), make([]Quantiles, DailyHorizon*NumDaily)}
	for i, n := range m.nets {
		in, loc, scale := r.w.input(&m.pops[i], last)
		for c := range NumDaily {
			if next == nil || dailyChannels[c].Night || r.w.seen[c] == 0 {
				continue
			}
			if v := dailyValue(next, c); !math.IsNaN(v) {
				in.plan[c], in.given[c] = clamp((dailyChannels[c].forward(v)-loc[c])/scale[c]), 1
			}
		}
		q, err := n.forward(in)
		if err != nil {
			return nil, err
		}
		for j := range q {
			c := j % NumDaily
			for l := range q[j] {
				r.q[j][l] += (q[j][l]*scale[c] + loc[c]) / float64(len(m.nets))
			}
		}
	}
	return r, nil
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
		features: make([]float64, DailyHorizon*NumDaily*dailyFeatures), who: make([]float64, 4*NumDaily),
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
		level, err := followed(&z, &m, p.Speeds[c])
		in.who[3*NumDaily+c] = err
		dailySimple(in.features, c, &z, &m, year, level)
	}
	for t := range in.clock {
		// Monday is 0; the last day of the history is step dailyHistory-1.
		in.clock[t] = ((int(last)+6+t-(dailyHistory-1))%7 + 7) % 7
	}
	return in, &w.loc, &scale
}

// followed is a level that moves towards each new day by a share of the
// distance. Several shares are tried and mixed by how well each would have
// forecast this person a day ahead; prior holds the population's squared
// errors. Also returns the log of the mix's error.
func followed(z, m *[dailyHistory]float64, prior []float64) (level, logError float64) {
	var at, sq, w [len(dailySpeeds)]float64
	n, begun := 0.0, false
	for t := range dailyHistory {
		if m[t] == 0 {
			continue
		}
		for i, speed := range dailySpeeds {
			if !begun {
				at[i] = z[t]
				continue
			}
			e := z[t] - at[i]
			sq[i] += e * e
			at[i] += speed * e
		}
		if begun {
			n++
		}
		begun = true
	}
	top := math.Inf(-1)
	for i := range sq {
		sq[i] = (sq[i] + speedPrior*prior[i]) / (n + speedPrior)
		w[i] = -0.5 * (n + speedPrior) * math.Log(sq[i])
		top = max(top, w[i])
	}
	total, mse := 0.0, 0.0
	for i := range w {
		w[i] = math.Exp(w[i] - top)
		total += w[i]
	}
	for i := range w {
		level += w[i] / total * at[i]
		mse += w[i] / total * sq[i]
	}
	return level, 0.5 * math.Log(mse)
}

// dailySimple fills the simple forecasts of one channel: recent means, each
// falling back to the next longer one, the last value, the same weekday's
// mean, the year's mean and the followed level.
func dailySimple(features []float64, c int, z, m *[dailyHistory]float64, year, level float64) {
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
	f[week+1], f[week+2] = year, level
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
