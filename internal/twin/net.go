// SPDX-License-Identifier: AGPL-3.0-only

package twin

import (
	"fmt"
	"math"
)

// Levels are the probabilities of the quantiles a forecast holds.
var Levels = [...]float64{0.025, 0.05, 0.1, 0.15, 0.2, 0.25, 0.3, 0.35, 0.4, 0.45, 0.5,
	0.55, 0.6, 0.65, 0.7, 0.75, 0.8, 0.85, 0.9, 0.95, 0.975}

const (
	numLevels = len(Levels)
	low90     = 1
	mid       = 10 // the median's place in Levels
	high90    = numLevels - 1 - low90
	layerEps  = 1e-5
	maxWidth  = 3 // bound of the log width correction
)

// Quantiles are the values at Levels, in increasing order.
type Quantiles [numLevels]float64

// shape is what a network reads and forecasts, as ml/twin/model.py names it.
type shape struct {
	History  int `json:"history"`
	Horizon  int `json:"horizon"`
	Channels int `json:"channels"`
	Targets  int `json:"targets"`
	Features int `json:"features"`
	Who      int `json:"who"`
	Clock    int `json:"clock"`
	D        int `json:"d"`
	Layers   int `json:"layers"`
	Heads    int `json:"heads"`
}

// matrix is a dense row major matrix.
type matrix struct {
	rows, cols int
	v          []float64
}

func (m matrix) row(i int) []float64 { return m.v[i*m.cols : (i+1)*m.cols] }

// linear is y = Wx + b, W stored outputs by inputs.
type linear struct {
	w matrix
	b []float64
}

func (l linear) apply(dst, x []float64) {
	for i := range dst {
		s := l.b[i]
		for j, w := range l.w.row(i) {
			s += w * x[j]
		}
		dst[i] = s
	}
}

type layerNorm struct{ scale, shift []float64 }

func (n layerNorm) apply(dst, x []float64) {
	mean, sq := 0.0, 0.0
	for _, v := range x {
		mean += v
	}
	mean /= float64(len(x))
	for _, v := range x {
		sq += (v - mean) * (v - mean)
	}
	inv := 1 / math.Sqrt(sq/float64(len(x))+layerEps)
	for i, v := range x {
		dst[i] = (v-mean)*inv*n.scale[i] + n.shift[i]
	}
}

type block struct {
	n1, n2   layerNorm
	qkv, out linear
	up, down linear
}

// network is one trained transformer with the linear baseline it corrects.
type network struct {
	shape
	step, who, simple linear
	place, clock      matrix
	blocks            []block
	norm              layerNorm
	head              linear
	base              []float64 // horizon x targets x (features + 1)
	spread            []float64 // horizon x targets x levels
}

// input is one window. Slices are row major: steps, then channels.
type input struct {
	z, m        []float64 // history x channels: values and which exist (1 or 0)
	plan, given []float64 // horizon x channels: what a scenario fixes
	features    []float64 // horizon x targets x features
	who         []float64
	clock       []int // history + horizon
}

func (n *network) check(in *input) error {
	switch {
	case len(in.z) != n.History*n.Channels || len(in.m) != len(in.z):
		return fmt.Errorf("twin: history holds %d values, want %d", len(in.z), n.History*n.Channels)
	case len(in.plan) != n.Horizon*n.Channels || len(in.given) != len(in.plan):
		return fmt.Errorf("twin: plan holds %d values, want %d", len(in.plan), n.Horizon*n.Channels)
	case len(in.features) != n.Horizon*n.Targets*n.Features:
		return fmt.Errorf("twin: %d features, want %d", len(in.features), n.Horizon*n.Targets*n.Features)
	case len(in.who) != n.Who || len(in.clock) != n.History+n.Horizon:
		return fmt.Errorf("twin: window has the wrong size")
	}
	for _, c := range in.clock {
		if c < 0 || c >= n.Clock {
			return fmt.Errorf("twin: clock %d out of range", c)
		}
	}
	return nil
}

// forward returns the quantiles, horizon x targets, in the window's units.
func (n *network) forward(in *input) ([]Quantiles, error) {
	if err := n.check(in); err != nil {
		return nil, err
	}
	T, d, c := n.History+n.Horizon, n.D, n.Channels
	x := matrix{T, d, make([]float64, T*d)}
	who, tmp, pair := make([]float64, d), make([]float64, d), make([]float64, 2*c)
	n.who.apply(who, in.who)
	lived := make([]bool, T)
	for t := range T {
		values, mask, i := in.z, in.m, t
		if t >= n.History {
			values, mask, i = in.plan, in.given, t-n.History
		}
		copy(pair, values[i*c:(i+1)*c])
		copy(pair[c:], mask[i*c:(i+1)*c])
		row := x.row(t)
		n.step.apply(row, pair)
		if t >= n.History {
			k := n.Targets * n.Features
			n.simple.apply(tmp, in.features[i*k:(i+1)*k])
			for j, v := range tmp {
				row[j] += v
			}
			lived[t] = true
		} else {
			for _, v := range pair[c:] {
				lived[t] = lived[t] || v > 0
			}
		}
		place, clock := n.place.row(t), n.clock.row(in.clock[t])
		for j := range row {
			row[j] += who[j] + place[j] + clock[j]
		}
	}
	for i := range n.blocks {
		// Only the future steps are read after the last block.
		from := 0
		if i == len(n.blocks)-1 {
			from = n.History
		}
		n.attend(&n.blocks[i], x, lived, from)
		n.blocks[i].feed(x, from)
	}
	out := make([]Quantiles, n.Horizon*n.Targets)
	o := make([]float64, 3*n.Targets)
	for h := range n.Horizon {
		n.norm.apply(tmp, x.row(n.History+h))
		n.head.apply(o, tmp)
		for k := range n.Targets {
			n.quantiles(&out[h*n.Targets+k], h, k, in.features, o[3*k:3*k+3])
		}
	}
	return out, nil
}

// quantiles applies the network's three corrections (shift, width of the lower
// half, width of the upper half) to the linear baseline.
func (n *network) quantiles(q *Quantiles, h, k int, features, o []float64) {
	at := h*n.Targets + k
	w := n.base[at*(n.Features+1) : (at+1)*(n.Features+1)]
	spread := n.spread[at*numLevels : (at+1)*numLevels]
	m := w[n.Features] + spread[mid] + o[0]
	for j, f := range features[at*n.Features : (at+1)*n.Features] {
		m += w[j] * f
	}
	low := math.Exp(min(max(o[1], -maxWidth), maxWidth))
	up := math.Exp(min(max(o[2], -maxWidth), maxWidth))
	for l := range q {
		around := spread[l] - spread[mid]
		if around < 0 {
			q[l] = m + around*low
		} else {
			q[l] = m + around*up
		}
	}
}

// attend adds multi-head attention to the steps of x from the given one on. A
// step sees the history steps that hold a value, the future steps up to
// itself, and itself.
func (n *network) attend(b *block, x matrix, lived []bool, from int) {
	T, d, H := x.rows, x.cols, n.Heads
	dh := d / H
	qkv := matrix{T, 3 * d, make([]float64, T*3*d)}
	tmp := make([]float64, d)
	for t := range T {
		b.n1.apply(tmp, x.row(t))
		b.qkv.apply(qkv.row(t), tmp)
	}
	scale := 1 / math.Sqrt(float64(dh))
	mix, score := make([]float64, d), make([]float64, T)
	for t := from; t < T; t++ {
		clear(mix)
		for h := range H {
			q := qkv.row(t)[h*dh : (h+1)*dh]
			top := math.Inf(-1)
			for s := range T {
				if s != t && (!lived[s] || (s >= n.History && s > t)) {
					score[s] = math.Inf(-1)
					continue
				}
				k, a := qkv.row(s)[d+h*dh:d+(h+1)*dh], 0.0
				for j, v := range q {
					a += v * k[j]
				}
				score[s] = a * scale
				top = max(top, score[s])
			}
			sum := 0.0
			for s, a := range score {
				score[s] = math.Exp(a - top)
				sum += score[s]
			}
			m := mix[h*dh : (h+1)*dh]
			for s, a := range score {
				if a == 0 {
					continue
				}
				a /= sum
				for j, v := range qkv.row(s)[2*d+h*dh : 2*d+(h+1)*dh] {
					m[j] += a * v
				}
			}
		}
		b.out.apply(tmp, mix)
		for j, v := range tmp {
			x.v[t*d+j] += v
		}
	}
}

func (b *block) feed(x matrix, from int) {
	d := x.cols
	in, wide, out := make([]float64, d), make([]float64, len(b.up.b)), make([]float64, d)
	for t := from; t < x.rows; t++ {
		row := x.row(t)
		b.n2.apply(in, row)
		b.up.apply(wide, in)
		for i, v := range wide {
			wide[i] = v / (1 + math.Exp(-v)) // SiLU
		}
		b.down.apply(out, wide)
		for i, v := range out {
			row[i] += v
		}
	}
}
