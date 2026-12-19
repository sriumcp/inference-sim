// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md): the
// head/prepare_inputs op of the step recipes, keyed by (requests, tokens): the pin's MRV2 form
// (recipes/vllm-0.35.0.py head_ops prep) and the tags' MRV1 form (recipes/_vdiff.py head_ops prep),
// with the recipe's ew() and launch.frame() launch builders. Each launch that reads only the request
// count or only the token count is priced once per count when the IR is loaded; a step sums the
// launches in the recipe's order. Not a supported surface.

package expstep

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"

	"encoding/json"
	"fmt"
	"math"
)

type prepJSON struct {
	MML int `json:"mml"`
	Blk int `json:"blk"`
}

func init() {
	for _, fam := range []string{"prep_pin", "prep_mrv1"} {
		families[fam] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) {
			var a prepJSON
			if err := json.Unmarshal(raw, &a); err != nil {
				return nil, err
			}
			p := &prepOp{kind: prepPin, rep: h.Rep}
			if h.Family == "prep_mrv1" {
				if a.Blk <= 0 {
					return nil, fmt.Errorf("block %d", a.Blk)
				}
				p = &prepOp{kind: prepMRV1, rep: h.Rep, mml: a.MML, blk: a.Blk}
			}
			p.tabulate(&m.e, m.mns, m.mnbt)
			return p, nil
		}
	}
}

func (p *prepOp) clone() Op { c := *p; return &c }

const (
	prepNone = iota
	prepPin
	prepMRV1
)

const (
	byB = iota
	byT
	byBT
)

type prepLaunch struct {
	by   int
	g, h []float64 // by request count (byB) or token count (byT); nil for byBT
}

type prepOp struct {
	kind     int
	rep      float64
	mml, blk int
	ls       []prepLaunch
	buf      [1]launch
}

// ew is the recipes' elementwise launch builder (threads 256, vec 8).
func ew(elems, rbytes, wbytes, cc float64) launch {
	el := math.Max(elems, 1.0)
	grid := math.Max(1.0, math.Ceil(el/(256*8)))
	l := newLaunch()
	l.grid, l.units, l.occ = grid, grid, 8
	l.cc = cc * el / grid
	l.sfu = 0.0 * el / grid
	l.hbm = rbytes + wbytes
	l.l2 = l.hbm
	l.graph = 0
	return l
}

func h2d(bytes float64) launch {
	l := newLaunch()
	l.grid, l.units, l.occ = 1, 1, 1
	l.pcieBytes, l.pcieSteps, l.hbm, l.l2, l.graph = bytes, 1, bytes, bytes, 0
	return l
}

// launches is the op's launch list at (B, T), in the recipe's order, with what each reads.
func (p *prepOp) launches(B, T int) ([]launch, []int) {
	fB, fT := float64(B), float64(T)
	switch p.kind {
	case prepPin:
		return []launch{
				h2d(fB*64.0 + float64(T*8)),
				ew(fT, float64(T*8), float64(T*16), 4),
				ew(fT, float64(T*8), float64(T*8), 2),
				ew(float64(B*128), float64(B*128*4), float64(B*128*4), 1)},
			[]int{byBT, byT, byT, byB}
	case prepMRV1:
		nb := ceilDiv(p.mml, p.blk)
		return []launch{
				h2d(float64(B*nb) * 4.0), h2d(float64(B+1) * 4.0), h2d(fB * 1.0), h2d(fT * 4.0),
				h2d(fT * 4.0), h2d(fB * 4.0), h2d(fT * 4.0), h2d(fB * 4.0),
				ew(fB, float64(B*8), float64(B*4), 1),
				ew(fT, float64(T*12), float64(T*8), 2),
				ew(fT, float64(T*16+B*4), float64(T*8), 4),
				ew(fB, float64(B*16), float64(B*4), 1)},
			[]int{byB, byB, byB, byT, byT, byB, byT, byB, byB, byT, byBT, byB}
	}
	return nil, nil
}

// tabulate prices every single-count launch over its count's range (requests 1..mns, tokens 1..mnbt).
func (p *prepOp) tabulate(e *coefs, mns, mnbt int) {
	_, by := p.launches(1, 1)
	p.ls = make([]prepLaunch, len(by))
	for i, b := range by {
		p.ls[i].by = b
		switch b {
		case byB:
			p.ls[i].g, p.ls[i].h = make([]float64, mns+1), make([]float64, mns+1)
		case byT:
			p.ls[i].g, p.ls[i].h = make([]float64, mnbt+1), make([]float64, mnbt+1)
		}
	}
	// one launches() call per (B, T) point fills every row keyed by that coordinate
	for _, kind := range [2]int{byB, byT} {
		n := mns
		if kind == byT {
			n = mnbt
		}
		for x := 1; x <= n; x++ {
			B, T := x, 1
			if kind == byT {
				B, T = 1, x
			}
			ls, _ := p.launches(B, T)
			for i := range p.ls {
				if p.ls[i].by == kind {
					p.ls[i].g[x], p.ls[i].h[x] = e.one(&ls[i])
				}
			}
		}
	}
}

func (p *prepOp) price(e *coefs, g *geo, reqs []engine.Scheduled) (float64, float64) {
	B, T := g.B, g.T
	var G, H float64
	for i := range p.ls {
		l := &p.ls[i]
		switch l.by {
		case byB:
			G += l.g[B]
			H += l.h[B]
		case byT:
			G += l.g[T]
			H += l.h[T]
		default:
			p.buf[0] = p.mixed(i, B, T)
			g, h := e.one(&p.buf[0])
			G += g
			H += h
		}
	}
	return p.rep * G, p.rep * H
}

// mixed is launch i of the list at (B, T) for the launches that read both counts.
func (p *prepOp) mixed(i, B, T int) launch {
	switch {
	case p.kind == prepPin && i == 0:
		return h2d(float64(B)*64.0 + float64(T*8))
	case p.kind == prepMRV1 && i == 10:
		return ew(float64(T), float64(T*16+B*4), float64(T*8), 4)
	}
	panic("expstep: prepare_inputs: no mixed launch " + string(rune('0'+i)))
}
