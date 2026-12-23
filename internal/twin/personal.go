// SPDX-License-Identifier: AGPL-3.0-only

package twin

import (
	"errors"
	"math"
)

// A small regression of the person's own on their recent glucose, fitted when
// a forecast is asked for and never kept. Every sensor filters its readings its
// own way, and every body moves glucose at its own pace: both show in the days
// a person already recorded. ml/twin/personal.py holds the same numbers.
const (
	personalUnit    = 10.0  // mg/dL
	personalLevel   = 144.0 // steps the population's level weighs in the person's own
	personalWait    = 72    // rows before a person's own error says anything
	personalFactors = len(personalLags) + len(glucoseMeans) + 2
)

var personalLags = [...]int{1, 2, 3, 4, 6, 9, 12}

// personalPrior is what every person's regression starts from: the weights of
// everybody, their squared error, and how stiffly a person's own are held to them.
type personalPrior struct {
	Level     float64       `json:"level"`
	Weights   [][]float64   `json:"weights"`   // factors x horizon
	Error     []float64     `json:"error"`     // horizon
	Stiffness [][][]float64 `json:"stiffness"` // horizon x factors x factors
}

func (p *personalPrior) check() error {
	bad := errors.New("twin: the personal glucose regression has the wrong size")
	if len(p.Weights) != personalFactors || len(p.Error) != GlucoseHorizon || len(p.Stiffness) != GlucoseHorizon {
		return bad
	}
	for _, w := range p.Weights {
		if len(w) != GlucoseHorizon {
			return bad
		}
	}
	for h, s := range p.Stiffness {
		if len(s) != personalFactors || !(p.Error[h] > 0) {
			return bad
		}
		for _, r := range s {
			if len(r) != personalFactors {
				return bad
			}
		}
	}
	return nil
}

type factors [personalFactors]float64

// record is a glucose record as the regression reads it: v with its short gaps
// filled, NaN where unknown, and read where a step holds a real reading.
type record struct {
	v      []float64
	read   []bool
	last   []int     // the newest known step, at or before each
	sum, n []float64 // of the known values before each step
}

func newRecord(steps []GlucoseStep, v []float64) *record {
	r := &record{v: v, read: make([]bool, len(v)), last: make([]int, len(v)), sum: make([]float64, len(v)+1), n: make([]float64, len(v)+1)}
	last := -1
	for i, x := range v {
		r.read[i] = plausibleGlucose(steps[i].Glucose)
		r.sum[i+1], r.n[i+1] = r.sum[i], r.n[i]
		if !math.IsNaN(x) {
			last = i
			r.sum[i+1] += x
			r.n[i+1]++
		}
		r.last[i] = last
	}
	return r
}

// at fills the regressors of a forecast from step t, false where none is made.
func (r *record) at(t int, level float64, x *factors) bool {
	if t < glucoseHistory || !r.read[t] || r.n[t+1]-r.n[t+1-glucoseHistory] < glucoseMinSeen {
		return false
	}
	now := r.v[t]
	level = (r.sum[t+1] + personalLevel*level) / (r.n[t+1] + personalLevel)
	i := 0
	put := func(v float64) { x[i], i = v/personalUnit, i+1 }
	for _, k := range personalLags {
		v := level
		if j := r.last[t-k]; j > t-glucoseHistory {
			v = r.v[j]
		}
		put(v - now)
	}
	for _, k := range glucoseMeans {
		put((r.sum[t+1]-r.sum[t+1-k])/max(r.n[t+1]-r.n[t+1-k], 1) - now)
	}
	put(level - now)
	put(personalUnit)
	return true
}

// own fits the person's regression on every forecast whose two hours are over,
// and forecasts from the last step, in mg/dL. doubt is the log of the
// person's error over everybody's.
func (p *personalPrior) own(r *record) (mine, doubt [GlucoseHorizon]float64) {
	var a [personalFactors]factors
	var b [GlucoseHorizon]factors
	var sq [GlucoseHorizon]float64
	var x factors
	rows, end := 0.0, len(r.v)-1
	for t := glucoseHistory; t <= end-GlucoseHorizon; t++ {
		if r.n[t+1+GlucoseHorizon]-r.n[t+1] < GlucoseHorizon || !r.at(t, p.Level, &x) {
			continue
		}
		rows++
		for i, v := range x {
			for j := 0; j <= i; j++ {
				a[i][j] += v * x[j]
			}
		}
		for h := range GlucoseHorizon {
			e := (r.v[t+1+h] - r.v[t]) / personalUnit
			for i, v := range x {
				e -= v * p.Weights[i][h]
			}
			for i, v := range x {
				b[h][i] += v * e
			}
			sq[h] += e * e
		}
	}
	known := r.at(end, p.Level, &x)
	for h := range GlucoseHorizon {
		m := a
		for i := range m {
			for j := 0; j <= i; j++ {
				m[i][j] += p.Stiffness[h][i][j]
			}
		}
		d := solve(&m, b[h])
		s := sq[h]
		for i := range d {
			// d'Ad - 2d'b, of the lower half of A.
			ad := a[i][i] * d[i]
			for j := 0; j < i; j++ {
				ad += 2 * a[i][j] * d[j]
			}
			s += d[i] * (ad - 2*b[h][i])
			mine[h] += x[i] * (p.Weights[i][h] + d[i])
		}
		mine[h] = mine[h]*personalUnit + r.v[end]
		doubt[h] = 0.5 * math.Log((max(s, 0)+personalWait*p.Error[h])/(rows+personalWait)/p.Error[h])
	}
	if !known {
		return [GlucoseHorizon]float64{}, [GlucoseHorizon]float64{}
	}
	return mine, doubt
}

// solve returns x of Mx = b, M symmetric and positive definite, its lower half
// given and used up (Cholesky).
func solve(m *[personalFactors]factors, b factors) factors {
	for i := range m {
		for j := 0; j <= i; j++ {
			s := m[i][j]
			for k := range j {
				s -= m[i][k] * m[j][k]
			}
			if i == j {
				m[i][i] = math.Sqrt(s)
			} else {
				m[i][j] = s / m[j][j]
			}
		}
	}
	for i := range b {
		for k := range i {
			b[i] -= m[i][k] * b[k]
		}
		b[i] /= m[i][i]
	}
	for i := len(b) - 1; i >= 0; i-- {
		for k := i + 1; k < len(b); k++ {
			b[i] -= m[k][i] * b[k]
		}
		b[i] /= m[i][i]
	}
	return b
}
