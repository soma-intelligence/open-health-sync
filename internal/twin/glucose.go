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

// GlucoseStep is one five minute step: glucose in mg/dL and grams eaten. NaN
// is unknown; on a day with a food log, a step without food holds zeros.
type GlucoseStep struct {
	Glucose, Carbs, Protein, Fat float64
}

// NoGlucoseStep is a step where nothing is known.
func NoGlucoseStep() GlucoseStep {
	n := math.NaN()
	return GlucoseStep{n, n, n, n}
}

// The glucose window. ml/twin/glucose.py holds the same numbers.
const (
	glucoseChannels = 4
	glucoseHistory  = 72
	// GlucoseHorizon is the number of five minute steps the glucose model forecasts.
	GlucoseHorizon = 24
	// GlucoseDay is a day in steps.
	GlucoseDay        = 288
	glucoseMinSeen    = 36
	glucosePrior      = 144.0
	glucoseYesterday  = 3   // steps on each side of the same time on a day before
	glucoseHabit      = 13  // days before today that make a habit
	glucoseHabitPrior = 1.0 // days without any habit it is drawn towards
	glucoseFill       = 4   // a gap of up to this many steps between two readings is a line
	mealRef           = 50.0
	// MaxMealCarbs is the largest meal WithMeal answers for, in grams. Few in the
	// training data were larger.
	MaxMealCarbs = 150
)

var (
	glucoseLags  = [...]int{0, 1, 2, 3, 4, 6, 9, 12}
	glucoseMeans = [...]int{36, 72}
	glucoseMeals = [...][2]int{{0, 6}, {6, 12}, {12, 24}, {24, 48}}
	glucoseGrams = [...]float64{50, 30, 20}
)

const glucoseFeatures = len(glucoseLags) + len(glucoseMeans) + len(glucoseMeals) + 3 + 2

// ErrNotEnough says the history is too short or too sparse for a forecast.
var ErrNotEnough = errors.New("twin: not enough data")

type glucoseConstants struct {
	History    int       `json:"history"`
	Horizon    int       `json:"horizon"`
	MinSeen    int       `json:"min_seen"`
	Prior      float64   `json:"prior"`
	Clip       float64   `json:"clip"`
	Lags       []int     `json:"lags"`
	Means      []int     `json:"means"`
	Meals      [][2]int  `json:"meals"`
	Grams      []float64 `json:"grams"`
	Yesterday  int       `json:"yesterday"`
	Habit      int       `json:"habit"`
	HabitPrior float64   `json:"habit_prior"`
	Fill       int       `json:"fill"`
	// The person's own regression.
	OwnLags  []int   `json:"own_lags"`
	OwnUnit  float64 `json:"own_unit"`
	OwnLevel float64 `json:"own_level"`
	OwnWait  int     `json:"own_wait"`
}

// glucosePopulation holds the mean level, its spread between people and the
// spread within one person.
type glucosePopulation struct {
	Glucose [3]float64 `json:"glucose"`
}

// mealResponse is what a meal does to a forecast that does not know of it:
// glucose rises by Rise, given per step since a meal of 50 g of carbohydrates,
// and the lower and the upper half of the interval grow with the rise.
type mealResponse struct {
	Rise []float64  `json:"rise"`
	Grow [2]float64 `json:"grow"`
}

// GlucoseModel is the trained glucose model.
type GlucoseModel struct {
	version      string
	nets         []*network
	pops         []glucosePopulation
	widening     []float64
	personal     personalPrior
	meal         mealResponse
	metric       Metric
	mealScenario Metric
}

//go:embed glucose.bin
var glucoseFile []byte

var defaultGlucose = sync.OnceValues(func() (*GlucoseModel, error) { return parseGlucose(glucoseFile) })

// Glucose returns the embedded glucose model.
func Glucose() (*GlucoseModel, error) { return defaultGlucose() }

func parseGlucose(b []byte) (*GlucoseModel, error) {
	h, nets, err := parseFile(b)
	if err != nil {
		return nil, err
	}
	want := glucoseConstants{glucoseHistory, GlucoseHorizon, glucoseMinSeen, glucosePrior, clip,
		glucoseLags[:], glucoseMeans[:], glucoseMeals[:], glucoseGrams[:], glucoseYesterday, glucoseHabit, glucoseHabitPrior, glucoseFill,
		personalLags[:], personalUnit, personalLevel, personalWait}
	var got glucoseConstants
	if err := json.Unmarshal(h.Constants, &got); err != nil || !reflect.DeepEqual(got, want) {
		return nil, errors.New("twin: the glucose model was trained with other windows than this package")
	}
	if len(h.Widening) != GlucoseHorizon*2 || len(h.Metrics) != 2 || h.Meal == nil || len(h.Meal.Rise) != GlucoseHorizon || h.Personal == nil {
		return nil, errors.New("twin: the glucose calibration has the wrong size")
	}
	if err := h.Personal.check(); err != nil {
		return nil, err
	}
	m := &GlucoseModel{version: h.Version, nets: nets, widening: h.Widening, personal: *h.Personal, meal: *h.Meal,
		metric: h.Metrics[0], mealScenario: h.Metrics[1]}
	for i, n := range nets {
		if n.History != glucoseHistory || n.Horizon != GlucoseHorizon || n.Channels != glucoseChannels ||
			n.Targets != 1 || n.Features != glucoseFeatures || n.Who != 3 || n.Clock != 25 {
			return nil, errors.New("twin: the glucose network has another shape")
		}
		var p glucosePopulation
		if err := json.Unmarshal(h.Networks[i].Population, &p); err != nil {
			return nil, fmt.Errorf("twin: glucose population: %w", err)
		}
		m.pops = append(m.pops, p)
	}
	return m, nil
}

// Version names the trained model.
func (m *GlucoseModel) Version() string { return m.version }

// Metric is the verdict on the test people.
func (m *GlucoseModel) Metric() Metric { return m.metric }

// MealScenario is the verdict on WithMeal.
func (m *GlucoseModel) MealScenario() Metric { return m.mealScenario }

// Forecast reads consecutive steps, oldest first, and returns glucose for the
// GlucoseHorizon steps after the last one. slot is the last step's place in
// its local day, 0 to 287. The last step has to hold a glucose reading, and half
// of the six hours up to it, where a gap of 20 minutes or less counts as read:
// a sensor that reads every 15 minutes is enough. The more days the steps go
// back, the better the forecast fits the person: two weeks are plenty.
//
// The model saw nobody who takes insulin: the caller refuses them.
func (m *GlucoseModel) Forecast(steps []GlucoseStep, slot int) (*Forecast, error) {
	if slot < 0 || slot >= GlucoseDay {
		return nil, fmt.Errorf("twin: slot %d is not in a day", slot)
	}
	w, err := newGlucoseWindow(steps, &m.personal)
	if err != nil {
		return nil, err
	}
	f := &Forecast{Metric: m.metric.Name, Unit: m.metric.Unit, Ahead: make([]Quantiles, GlucoseHorizon)}
	for i, n := range m.nets {
		in, loc, scale := w.input(&m.pops[i], slot)
		q, err := n.forward(in)
		if err != nil {
			return nil, err
		}
		for h := range q {
			for l := range q[h] {
				f.Ahead[h][l] += (q[h][l]*scale + loc) / float64(len(m.nets))
			}
		}
	}
	for h := range f.Ahead {
		widen(&f.Ahead[h], m.widening[2*h], m.widening[2*h+1])
	}
	return f, nil
}

// WithMeal is the forecast f of this model once a meal of carbs grams of
// carbohydrates is eaten some steps ahead (0 is the next step). It is how the
// glucose of the training people moved after a meal of that size, not this
// person's own response.
func (m *GlucoseModel) WithMeal(f *Forecast, ahead int, carbs float64) (*Forecast, error) {
	if ahead < 0 || ahead >= len(f.Ahead) {
		return nil, fmt.Errorf("twin: a meal %d steps ahead is out of reach", ahead)
	}
	if !(carbs >= 0 && carbs <= MaxMealCarbs) {
		return nil, fmt.Errorf("twin: a meal of %g g is out of reach", carbs)
	}
	out := *f
	out.Ahead = append([]Quantiles(nil), f.Ahead...)
	for h := ahead; h < len(out.Ahead); h++ {
		q := &out.Ahead[h]
		rise := math.Sqrt(carbs/mealRef) * m.meal.Rise[h-ahead]
		var k [2]float64
		for side, half := range [2]float64{q[mid] - q[low90], q[high90] - q[mid]} {
			k[side] = math.Hypot(1, m.meal.Grow[side]*rise/max(half, 1e-6))
		}
		widen(q, k[0], k[1])
		for l := range q {
			q[l] += rise
		}
	}
	return &out, nil
}

// moments are a count, a sum and a sum of squares.
type moments struct{ n, s1, s2 float64 }

func (a *moments) add(v float64) { a.n, a.s1, a.s2 = a.n+1, a.s1+v, a.s2+v*v }

// personal is the level and the spread, drawn towards the population's.
func (a moments) personal(p [3]float64) (loc, scale float64) {
	loc = (a.s1 + glucosePrior*p[0]) / (a.n + glucosePrior)
	ss := max(a.s2-2*loc*a.s1+a.n*loc*loc, 0)
	return loc, math.Sqrt((ss + glucosePrior*p[2]*p[2]) / (a.n + glucosePrior))
}

type glucoseWindow struct {
	steps   []GlucoseStep // the last glucoseHistory
	level   []float64     // their glucose, short gaps filled, NaN where unknown
	glucose moments       // over the whole record
	// The mean around the time of each step from now (0) on: yesterday, and on
	// every day of the habit, added up.
	yesterday, habit [GlucoseHorizon + 1]moments
	// The person's own regression, in mg/dL, and the log of its error over everybody's.
	mine, doubt [GlucoseHorizon]float64
}

func plausibleGlucose(v float64) bool { return v >= 35 && v <= 450 }

func newGlucoseWindow(steps []GlucoseStep, prior *personalPrior) (*glucoseWindow, error) {
	n := len(steps)
	if n <= glucoseHistory || !plausibleGlucose(steps[n-1].Glucose) {
		return nil, ErrNotEnough
	}
	level := filledGlucose(steps)
	w := &glucoseWindow{steps: steps[n-glucoseHistory:], level: level[n-glucoseHistory:]}
	seen := 0
	for i, v := range level {
		if !math.IsNaN(v) {
			w.glucose.add(v)
			if i >= n-glucoseHistory {
				seen++
			}
		}
	}
	if seen < glucoseMinSeen {
		return nil, ErrNotEnough
	}
	w.mine, w.doubt = prior.own(newRecord(steps, level))
	for h := range w.habit {
		for day := 1; day <= glucoseHabit; day++ {
			var around moments
			at := n - 1 + h - day*GlucoseDay
			for i := max(at-glucoseYesterday, 0); i <= at+glucoseYesterday; i++ {
				if v := level[i]; !math.IsNaN(v) {
					around.add(v)
				}
			}
			if around.n > 0 {
				w.habit[h].add(around.s1 / around.n)
			}
			if day == 1 {
				w.yesterday[h] = around
			}
		}
	}
	return w, nil
}

// filledGlucose is the glucose of the steps with a line through every short
// gap, NaN where nothing is known.
func filledGlucose(steps []GlucoseStep) []float64 {
	out := make([]float64, len(steps))
	last := -1
	for i := range steps {
		v := steps[i].Glucose
		if out[i] = v; !plausibleGlucose(v) {
			out[i] = math.NaN()
			continue
		}
		if gap := i - last; last >= 0 && gap <= glucoseFill {
			for k := 1; k < gap; k++ {
				out[last+k] = out[last] + (v-out[last])*float64(k)/float64(gap)
			}
		}
		last = i
	}
	return out
}

func (w *glucoseWindow) input(p *glucosePopulation, slot int) (in *input, loc, scale float64) {
	loc, scale = w.glucose.personal(p.Glucose)
	in = &input{z: make([]float64, glucoseHistory*glucoseChannels), m: make([]float64, glucoseHistory*glucoseChannels),
		plan: make([]float64, GlucoseHorizon*glucoseChannels), given: make([]float64, GlucoseHorizon*glucoseChannels), // the networks know of no meal to come
		features: make([]float64, 0, GlucoseHorizon*glucoseFeatures), clock: make([]int, glucoseHistory+GlucoseHorizon),
		who: []float64{(loc - p.Glucose[0]) / p.Glucose[1], math.Log(scale / p.Glucose[2]), w.glucose.n / (w.glucose.n + GlucoseDay)}}
	for t, s := range w.steps {
		for c, v := range [...]float64{(w.level[t] - loc) / scale, s.Carbs / glucoseGrams[0], s.Protein / glucoseGrams[1], s.Fat / glucoseGrams[2]} {
			if !math.IsNaN(v) {
				in.z[t*glucoseChannels+c], in.m[t*glucoseChannels+c] = clamp(v), 1
			}
		}
	}
	for t := range in.clock {
		in.clock[t] = ((slot+t-(glucoseHistory-1))%GlucoseDay + GlucoseDay) % GlucoseDay / 12
	}
	simple := w.simple(in)
	// How far the person is from their level at this time of the day, by habit.
	habit := func(h int) float64 {
		a := w.habit[h]
		return clamp((a.s1 - a.n*loc) / (a.n + glucoseHabitPrior) / scale)
	}
	for h := 1; h <= GlucoseHorizon; h++ {
		y := 0.0
		if d := w.yesterday[h]; d.n > 0 {
			y = clamp((d.s1/d.n - loc) / scale)
		}
		in.features = append(append(in.features, simple...), y, habit(h), habit(0), clamp((w.mine[h-1]-loc)/scale), clamp(w.doubt[h-1]))
	}
	return in, loc, scale
}

// simple is the part of the simple forecasts every step ahead shares: recent
// values, the last known one where one is missing, recent means and the carbs
// eaten lately.
func (w *glucoseWindow) simple(in *input) []float64 {
	at := func(v []float64, back, c int) float64 { return v[(glucoseHistory-1-back)*glucoseChannels+c] }
	f := make([]float64, 0, glucoseFeatures)
	for _, k := range glucoseLags {
		v := 0.0
		for back := k; back < glucoseHistory; back++ {
			if at(in.m, back, 0) > 0 {
				v = at(in.z, back, 0)
				break
			}
		}
		f = append(f, v)
	}
	for _, k := range glucoseMeans {
		s, n := 0.0, 0.0
		for back := range k {
			s, n = s+at(in.z, back, 0), n+at(in.m, back, 0)
		}
		f = append(f, s/max(n, 1))
	}
	for _, r := range glucoseMeals {
		s := 0.0
		for back := r[0]; back < r[1]; back++ {
			s += at(in.z, back, 1)
		}
		f = append(f, s)
	}
	return f
}
