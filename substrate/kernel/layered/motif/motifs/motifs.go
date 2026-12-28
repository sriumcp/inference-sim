// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

// Package motifs is the layered core's kernel-cost layer (L3): each motif turns a chosen kernel
// instance (Layer 4's facts.Instance, whose Kernel names the motif), a problem shape and load, the
// instance's compiled facts and the chip into the work vectors of the launches it runs. Shape
// arithmetic and counts only: no θ, no time. Each motif file states its Shape convention (which
// motif.Shape field carries what) and cites the round-3 lowering it ports.
//
// Counts are computed in integer arithmetic where they are integers (bytes, elements, operations),
// so no numeric constant meets a float (the P1 architecture test).
package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// Func is one motif: it appends the work of each launch it runs to dst, in launch order.
type Func func(inst facts.Instance, s motif.Shape, ld motif.Load, f facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error)

// The motifs, by facts.Instance.Kernel. Ranges are reserved per family so files never collide:
// 1-9 streaming, attention, cache writes and host work (this package); 10-19 dense GEMM
// (motif/gemm); 20-39 MoE (motif/moe); 40-59 collectives (motif/coll). Each family declares its own.
const (
	KernelNone    facts.KernelID = 0
	KernelStream  facts.KernelID = 1
	KernelFA3     facts.KernelID = 2
	KernelKVStore facts.KernelID = 3
	KernelHost    facts.KernelID = 4
	KernelH2D     facts.KernelID = 5
)

// registry holds the motifs; each motif family's package registers its motifs in init
// (motifs.Register), and an engine's assembly imports the families it prices with.
var registry = map[facts.KernelID]Func{}

// Register adds motif fn as kernel id. A second registration of an id panics.
func Register(id facts.KernelID, fn Func) {
	if _, dup := registry[id]; dup || id == KernelNone {
		panic(fmt.Sprintf("motifs: kernel %d registered twice", id))
	}
	registry[id] = fn
	for len(byID) <= int(id) {
		byID = append(byID, nil)
	}
	byID[id] = fn
}

// byID is registry as a slice, by id: CostAll reads it once a price.
var byID []Func

// Coster is the registry as a motif.Coster and motif.MultiCoster.
type Coster struct{}

var (
	_ motif.Coster      = Coster{}
	_ motif.MultiCoster = Coster{}
)

// CostAll is the motif's launches.
func (Coster) CostAll(inst facts.Instance, s motif.Shape, ld motif.Load, f facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	var fn Func
	if int(inst.Kernel) < len(byID) {
		fn = byID[inst.Kernel]
	}
	if fn == nil {
		return dst, fmt.Errorf("layer 3 (cost): no motif for kernel %d", inst.Kernel)
	}
	return fn(inst, s, ld, f, env, dst)
}

// Cost is a motif's single launch; a motif of several launches is an error here (the core uses
// CostAll).
func (c Coster) Cost(inst facts.Instance, s motif.Shape, ld motif.Load, f facts.KernelFacts, env *motif.Env) (motif.Work, error) {
	ws, err := c.CostAll(inst, s, ld, f, env, nil)
	if err != nil {
		return motif.Work{}, err
	}
	if len(ws) != 1 {
		return motif.Work{}, fmt.Errorf("layer 3 (cost): kernel %d runs %d launches", inst.Kernel, len(ws))
	}
	return ws[0], nil
}

// Flags common to every motif's Shape.Flags (bits 0-7; a motif's own flags start at bit 8).
const (
	// FlagGraph: the launch is captured in a CUDA graph (Work.Graph 1); else eager.
	FlagGraph uint32 = 1 << iota
)

// Graph is Work.Graph for s.
func Graph(s *motif.Shape) float64 {
	if s.Flags&FlagGraph != 0 {
		return 1
	}
	return 0
}

// Cdiv is the ceiling of a / b for positive b.
func Cdiv(a, b int64) int64 { return (a + b - 1) / b }

// Ratio is a / b.
func Ratio(a, b int64) float64 { return float64(a) / float64(b) }

// readers are the kernels whose motif reads compiled facts (registers, shared memory, stages):
// for them Layer 2 must hold an entry.
var readers = map[facts.KernelID]bool{}

// ReadsFacts declares that kernel's motif reads its facts.KernelFacts.
func ReadsFacts(kernel facts.KernelID) { readers[kernel] = true }

// FactFree is the Layer 2 source of a forward whose motifs read no compiled facts: a registered
// kernel that does not read them gets the zero facts, which its work does not depend on; a kernel
// with no motif, or one whose motif reads facts, is refused (it needs a facts table entry).
type FactFree struct{}

// Facts answers k as stated above.
func (FactFree) Facts(k facts.Key) (facts.KernelFacts, error) {
	if _, ok := registry[k.Kernel]; !ok {
		return facts.KernelFacts{}, fmt.Errorf("layer 2 (compiled facts): no motif for %s", k)
	}
	if readers[k.Kernel] {
		return facts.KernelFacts{}, fmt.Errorf("layer 2 (compiled facts): kernel %d's motif reads compiled facts and none are loaded for %s", k.Kernel, k)
	}
	return facts.KernelFacts{}, nil
}
