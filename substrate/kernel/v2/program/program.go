// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

// Package program is Layer 6's interface and vocabulary: what an engine release states about a
// step. An engine (engines/<e>) implements Resolver (settings -> resolved config, KV capacity
// included), Programmer (resolved config + model graph -> step program) and StepInputs (batch
// deltas -> the step's counts and sufficient statistics), ported from its source with
// provenance. The step program is structure and counts only: which operators run per step and
// how often, on which streams and segments, and the host actions (framework operations, graph
// replays) by count and the θ term that prices them. It holds no time (DESIGN_R4 §2.3); the
// composer (package compose) evaluates it.
package program

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/scenario"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/hw"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/op"
)

// ScenarioSettings are the raw settings Layer 6 resolves: the scenario, its deployment and the pool.
type ScenarioSettings struct {
	Scenario   *scenario.Scenario
	Deployment *deployment.Deployment
	Pool       int
}

// LibPin is one library the engine release pins, and the Lib it is known by in Layers 2 and 4.
type LibPin struct {
	Name, Version string
	Lib           facts.Lib
}

// ResolvedConfig is the engine's resolution of the settings: the bounds of a step, the KV
// capacity, the pinned libraries and the dispatch context they run in. It is recorded in the
// Result (DESIGN_R4 §3.3).
type ResolvedConfig struct {
	MaxNumSeqs, MaxNumBatchedTokens int64
	KVBlocks, BlockSize             int64
	Libraries                       []LibPin
	Dispatch                        dispatch.DispatchCtx
	// Settings are the resolved engine settings by name, for the Result's input.resolved.
	Settings map[string]string
}

// Resolver is Layer 6a: Resolve(ScenarioSettings, Model, Hardware) -> ResolvedConfig. It sees
// the chip's spec, never θ.
type Resolver interface {
	Resolve(s ScenarioSettings, g *model.Graph, spec *hw.Spec) (ResolvedConfig, error)
}

// Programmer is Layer 6b: Program(ResolvedConfig, Model) -> StepProgram.
type Programmer interface {
	Program(c *ResolvedConfig, g *model.Graph) (StepProgram, error)
}

// Mode is a step's execution mode (vLLM's CUDA-graph modes; an engine maps its own onto them).
type Mode uint8

// The modes.
const (
	ModeFull Mode = iota
	ModePiecewise
	ModeEager
	NumModes
)

// ModeSet is a set of modes, one bit per Mode.
type ModeSet uint8

// AllModes holds every mode.
const AllModes ModeSet = 1<<NumModes - 1

// Has reports whether m is in the set.
func (s ModeSet) Has(m Mode) bool { return s&(1<<m) != 0 }

// SegmentID names a segment of a step program.
type SegmentID uint8

// Segment is one span of a step that runs in series (a device stream, the host's issue path, a
// chain of host work). It starts when every segment in After has finished; segments with no
// order between them overlap. The step ends when the last segment does (the max-plus form).
type Segment struct {
	After []SegmentID
}

// Call is one operator of a step program: run Rep times per step, in the modes Modes, its device
// share on segment Device and its host share on segment Host.
type Call struct {
	Op           op.Op
	Rep          float64
	Modes        ModeSet
	Device, Host SegmentID
}

// Count is a count that is affine in the step's request count B: Const + PerRequest * B.
type Count struct {
	Const, PerRequest float64
}

// HostAction is host work of a step outside every operator (graph replays, framework operations
// between steps): Count of θ's Term, on segment Seg.
type HostAction struct {
	Seg   SegmentID
	Term  hw.Term
	Count Count
}

// StepProgram is Layer 6b's answer: the calls in order, the segments in topological order (a
// segment's After names earlier segments only), and the host actions per mode, in order.
type StepProgram struct {
	Calls    []Call
	Segments []Segment
	Host     [NumModes][]HostAction
}

// Validate refuses a program the composer cannot evaluate, naming what is wrong.
func (p *StepProgram) Validate() error {
	if len(p.Segments) == 0 {
		return fmt.Errorf("layer 6 (step program): no segments")
	}
	n := SegmentID(len(p.Segments))
	for i, s := range p.Segments {
		for _, a := range s.After {
			if a >= SegmentID(i) {
				return fmt.Errorf("layer 6 (step program): segment %d follows segment %d, which is not earlier", i, a)
			}
		}
	}
	for i, c := range p.Calls {
		if !c.Op.Kind.Valid() {
			return fmt.Errorf("layer 6 (step program): call %d: operator kind %d is not in Layer 5's set", i, c.Op.Kind)
		}
		if c.Device >= n || c.Host >= n {
			return fmt.Errorf("layer 6 (step program): call %d names a segment the program lacks", i)
		}
	}
	for m := range p.Host {
		for i, h := range p.Host[m] {
			if h.Seg >= n || !h.Term.Valid() {
				return fmt.Errorf("layer 6 (step program): mode %d host action %d names segment %d or θ term %d, which do not exist", m, i, h.Seg, h.Term)
			}
		}
	}
	return nil
}

// Request is one request's part of a batch: the tokens it computes this step and the tokens it
// has already computed.
type Request struct {
	Tokens, Computed int64
}

// StepState is what pricing reads of a batch: its token and request counts, its mode and the
// sufficient statistics of every attention operator.
type StepState struct {
	T, B  int64
	Mode  Mode
	Stats op.Stats
}

// StepInputs is Layer 6's batch interface: StepInputs(batch delta) -> sufficient statistics. The
// engine folds each request's entry (Add) and exit (Remove) into exact integer totals, so a step
// costs a fixed number of updates, independent of context length.
type StepInputs interface {
	Add(r Request)
	Remove(r Request)
	State() StepState
}
