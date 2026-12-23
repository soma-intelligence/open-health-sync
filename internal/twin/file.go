// SPDX-License-Identifier: AGPL-3.0-only

package twin

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

// A model file is "OHSTWIN1", the length of a JSON header (uint32, little
// endian), the header, then every tensor as little endian 16 bit floats, in
// the header's order. ml/twin/export.py writes it.
const magic = "OHSTWIN1"

type tensorInfo struct {
	Name  string `json:"name"`
	Shape []int  `json:"shape"`
}

type fileHeader struct {
	Version  string          `json:"version"`
	Networks []networkHeader `json:"networks"`
	// Widening is how much the calibration widens the lower and the upper
	// half of each forecast. Each model lays it out its own way.
	Widening []float64 `json:"widening"`
	// Meal is what a planned meal does, in the glucose file only.
	Meal *mealResponse `json:"meal"`
	// Personal is where a person's own regression starts, in the glucose file only.
	Personal *personalPrior `json:"personal"`
	// Metrics says, per target, what the locked test people decided.
	Metrics []Metric `json:"metrics"`
	// Constants repeats the window arithmetic of ml/twin; a mismatch with
	// this package refuses the file.
	Constants json.RawMessage `json:"constants"`
}

type networkHeader struct {
	Config     shape           `json:"config"`
	Population json.RawMessage `json:"population"`
	Tensors    []tensorInfo    `json:"tensors"`
}

// Metric is one forecast figure and its verdict on the test people.
type Metric struct {
	Name string `json:"name"`
	Unit string `json:"unit"`
	// Served is false for a metric that missed a gate: it is never forecast.
	Served bool `json:"served"`
	// Why names the missed gate.
	Why string `json:"why,omitempty"`
	// Skill is the drop in CRPS against the best simple guess on the test
	// people, over the whole horizon.
	Skill float64 `json:"skill"`
}

// parseFile reads a file of transformers.
func parseFile(b []byte) (*fileHeader, []*network, error) {
	h, tensors, err := parseTensors(b)
	if err != nil {
		return nil, nil, err
	}
	nets := make([]*network, len(tensors))
	for i, t := range tensors {
		if nets[i], err = newNetwork(h.Networks[i].Config, t); err != nil {
			return nil, nil, err
		}
	}
	return h, nets, nil
}

// parseTensors reads the header and the tensors of each network, by name.
func parseTensors(b []byte) (*fileHeader, []map[string][]float64, error) {
	if len(b) < len(magic)+4 || string(b[:len(magic)]) != magic {
		return nil, nil, errors.New("twin: not a model file")
	}
	b = b[len(magic):]
	size := int(binary.LittleEndian.Uint32(b))
	b = b[4:]
	if size > len(b) {
		return nil, nil, errors.New("twin: model file cut short")
	}
	var h fileHeader
	if err := json.Unmarshal(b[:size], &h); err != nil {
		return nil, nil, fmt.Errorf("twin: model header: %w", err)
	}
	b = b[size:]
	nets := make([]map[string][]float64, 0, len(h.Networks))
	for _, nh := range h.Networks {
		t := map[string][]float64{}
		for _, info := range nh.Tensors {
			n := 1
			for _, s := range info.Shape {
				if s <= 0 {
					return nil, nil, fmt.Errorf("twin: tensor %s has a bad shape", info.Name)
				}
				n *= s
			}
			if 2*n > len(b) {
				return nil, nil, errors.New("twin: model file cut short")
			}
			v := make([]float64, n)
			for i := range v {
				v[i] = half(binary.LittleEndian.Uint16(b[2*i:]))
			}
			b = b[2*n:]
			t[info.Name] = v
		}
		nets = append(nets, t)
	}
	if len(b) != 0 || len(nets) == 0 {
		return nil, nil, errors.New("twin: model file has the wrong size")
	}
	return &h, nets, nil
}

// half converts an IEEE 754 half precision number.
func half(u uint16) float64 {
	sign, exp, frac := 1.0, int(u>>10&0x1f), float64(u&0x3ff)
	if u>>15 == 1 {
		sign = -1
	}
	switch exp {
	case 0:
		return sign * math.Ldexp(frac, -24)
	case 31:
		if frac == 0 {
			return math.Inf(int(sign))
		}
		return math.NaN()
	}
	return sign * math.Ldexp(1+frac/1024, exp-15)
}

// newNetwork wires the tensors by their PyTorch names.
func newNetwork(s shape, t map[string][]float64) (*network, error) {
	if s.D <= 0 || s.Heads <= 0 || s.D%s.Heads != 0 || s.Layers <= 0 {
		return nil, errors.New("twin: bad network configuration")
	}
	var missing error
	take := func(name string, n int) []float64 {
		v, ok := t[name]
		if (!ok || len(v) != n) && missing == nil {
			missing = fmt.Errorf("twin: tensor %s has %d values, want %d", name, len(v), n)
		}
		delete(t, name)
		return v
	}
	lin := func(name string, in, out int) linear {
		return linear{matrix{out, in, take(name+".weight", in*out)}, take(name+".bias", out)}
	}
	norm := func(name string) layerNorm {
		return layerNorm{take(name+".weight", s.D), take(name+".bias", s.D)}
	}
	steps := s.History + s.Horizon
	n := &network{shape: s,
		step: lin("step", 2*s.Channels, s.D), who: lin("who", s.Who, s.D), simple: lin("simple", s.Targets*s.Features, s.D),
		place: matrix{steps, s.D, take("place", steps*s.D)}, clock: matrix{s.Clock, s.D, take("clock.weight", s.Clock*s.D)},
		norm: norm("norm"), head: lin("head", s.D, 3*s.Targets),
		base:   take("linear", s.Horizon*s.Targets*(s.Features+1)),
		spread: take("spread", s.Horizon*s.Targets*numLevels),
	}
	for i := range s.Layers {
		p := fmt.Sprintf("blocks.%d.", i)
		n.blocks = append(n.blocks, block{n1: norm(p + "n1"), n2: norm(p + "n2"),
			qkv: lin(p+"qkv", s.D, 3*s.D), out: lin(p+"out", s.D, s.D),
			up: lin(p+"up", s.D, 2*s.D), down: lin(p+"down", 2*s.D, s.D)})
	}
	if missing == nil && len(t) > 0 {
		missing = errors.New("twin: model file holds unknown tensors")
	}
	return n, missing
}
