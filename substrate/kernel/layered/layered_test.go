// Original to blis. EXPERIMENTAL: the layered core's construction, its Kernel conformance with
// stand-in layers, and its cost per steady step.

package layered

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts"
	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/kerneltest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/dispatchtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// base stands in for today's core: the methods the layered core delegates answer sentinels.
type base struct{ kernel.Kernel }

func (base) FixedBytes() kernel.MemoryBreakdown { return kernel.MemoryBreakdown{Weights: 42} }
func (base) Provenance() []kernel.CoefficientOrigin {
	return []kernel.CoefficientOrigin{{Name: "today", Set: "cost-model"}}
}
func (base) PDTransferTime(tokens int, _, _ kernel.Placement) time.Duration {
	return time.Duration(tokens)
}
func (base) OutputTokenOverhead() time.Duration { return 7 }

// ops lowers every plan layer into a token-count GEMM on stream 0, an attention problem from the
// decode totals and the listed requests on stream 0, and an elementwise problem on stream 1.
type ops struct{}

func (ops) Lower(l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	if l.Primitive == "unknown" {
		return dst, errors.New("no rule")
	}
	ctx := s.Decodes.Context
	for _, r := range s.Prefill {
		ctx += int64(r.Computed + r.Scheduled)
	}
	return append(dst,
		op.Problem{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: motif.Shape{M: int64(s.Padded), N: 4096, K: 4096}}, TokenCount: true},
		op.Problem{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemAttention, Shape: motif.Shape{M: int64(s.Requests), K: ctx, N: int64(s.Decodes.Longest)}}},
		op.Problem{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: int64(s.Padded), N: 4096}}, Stream: 1, TokenCount: true},
	), nil
}

type factsSrc struct{}

func (factsSrc) Facts(k facts.Key) (facts.KernelFacts, error) {
	if k.CodeHash == "" {
		return facts.KernelFacts{}, fmt.Errorf("layer 2: %s", k)
	}
	return facts.KernelFacts{Regs: 128, Threads: 256}, nil
}

type costs struct{}

func (costs) Cost(inst facts.Instance, s motif.Shape, _ facts.KernelFacts, _ *hardware.Chip) (motif.Work, error) {
	w := motif.NewWork()
	switch dispatch.ProblemKind(inst.Kernel) {
	case dispatch.ProblemGEMM:
		w.TCBF16 = float64(2 * s.M * s.N * s.K)
		w.HBM = float64(2 * s.N * s.K)
	case dispatch.ProblemAttention:
		w.HBM = float64(s.K * 2 * 8 * 128 * 2)
		w.HostOps = 1
	default:
		w.HBM = float64(4 * s.M * s.N)
	}
	return w, nil
}

type prices struct{}

func (prices) Price(w motif.Work, chip *hardware.Chip, th *theta.Theta) motif.Priced {
	tc := w.TCBF16 / (chip.BF16Peak * 1e12 * th.At(theta.EpsBF16))
	hbm := w.HBM / (chip.MemoryBandwidthTBs * 1e12 * th.At(theta.EtaHBM))
	p := motif.Priced{Device: max(tc, hbm) + th.At(theta.TLaunch), Host: w.HostOps * th.At(theta.TPyop),
		Resource: kernel.ResourceHBM, Class: kernel.ClassElementwise}
	if tc > hbm {
		p.Resource, p.Class = kernel.ResourceSM, kernel.ClassDenseGEMM
	}
	return p
}

func layers() Layers {
	return Layers{Facts: factsSrc{}, Costs: costs{}, Prices: prices{},
		Dispatch: dispatchtest.Chooser{Libraries: map[string]bool{"lib": true}}, Ops: ops{}}
}

func inputs(t testing.TB, stages ...int) Inputs {
	t.Helper()
	chip, err := contracts.LoadChip("../../catalog/hardware/h200.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sets, err := theta.Load(os.DirFS("../../registry"))
	if err != nil {
		t.Fatal(err)
	}
	p := &plan.PoolPlan{Hardware: "h200"}
	for i, s := range stages {
		p.Layers = append(p.Layers, plan.LoweredLayer{Layer: i, Stage: s, Primitive: "gemm",
			KernelImpl: plan.KernelImpl{Library: "lib", Variant: "v", CodeHash: "c0ffee", Toolkit: "cuda-12.9"}})
	}
	return Inputs{Base: base{}, Plan: p, Chip: chip, Theta: sets, Layers: layers()}
}

func layerCore(t testing.TB, stages ...int) *Core {
	t.Helper()
	c, err := New(inputs(t, stages...))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Each missing input is refused at construction, naming its layer; there is no fallback.
func TestMissingLayersAreRefused(t *testing.T) {
	for want, drop := range map[int]func(*Inputs){
		6: func(in *Inputs) { in.Plan = nil },
		1: func(in *Inputs) { in.Chip = nil },
		2: func(in *Inputs) { in.Layers.Facts = nil },
		3: func(in *Inputs) { in.Layers.Prices = nil },
		4: func(in *Inputs) { in.Layers.Dispatch = nil },
		5: func(in *Inputs) { in.Layers.Ops = nil },
	} {
		in := inputs(t, 0)
		drop(&in)
		_, err := New(in)
		var m *MissingLayerError
		if !errors.As(err, &m) || m.Layer != want {
			t.Errorf("layer %d missing: %v", want, err)
		}
	}
	in := inputs(t, 0)
	in.Theta = nil
	if _, err := New(in); err == nil || err.Error()[:12] != "layer 1 (θ)" {
		t.Errorf("no θ: %v", err)
	}
	in = inputs(t, 0)
	in.Base = nil
	if _, err := New(in); err == nil {
		t.Error("no standard core accepted")
	}
}

func batches() []kernel.Batch {
	var b []kernel.Batch
	for _, n := range []int{1, 8, 64} {
		var d kernel.DecodeTotals
		for i := 0; i < n; i++ {
			d.Add(1000+37*i, nil)
		}
		b = append(b, kernel.Batch{Decodes: d})
		b = append(b, kernel.Batch{Decodes: d, Reqs: []kernel.ReqShape{{Scheduled: 512, PromptLen: 2048, Computed: 1024}}, PadTokens: 1024})
	}
	return b
}

// The Kernel contract's step laws (kerneltest), on stand-in layers: one stage and two
// pipeline stages.
func TestKernelConformanceWithStandInLayers(t *testing.T) {
	for _, stages := range [][]int{{0, 0, 0}, {0, 0, 1, 1}} {
		k := layerCore(t, stages...)
		kerneltest.TestStages(t, k, batches())
		kerneltest.TestTrust(t, k, batches())
		e := k.StepTime(batches()[3])
		if e.Overlap <= 0 || e.Overlap > e.NoOverlap || e.PerClass[kernel.ClassUncoveredHost] == 0 || e.Bottleneck == "" {
			t.Errorf("stages %v: estimate %+v", stages, e)
		}
		if (len(e.Stages) == 2) != (stages[len(stages)-1] == 1) {
			t.Errorf("stages %v: %d stage figures", stages, len(e.Stages))
		}
	}
}

// The real slice: W4 supplies the first priced layers (dense GEMM, FA3, gpt-oss on vLLM
// 0.35.0). Until then no deployment can construct the layered core, so there is nothing real to
// hold to the contract.
func TestKernelConformanceOfThePricedSlice(t *testing.T) {
	t.Skip("W4 supplies the first priced slice (Layers 2-5 for dense GEMM, FA3, gpt-oss); until then " +
		"pricing: {core: layered} is refused at construction (TestMissingLayersAreRefused)")
}

// Non-step methods are today's core's (DESIGN_R4 §5); Provenance adds θ's entries.
func TestDelegatesTheMethodsThatAreNotStepTime(t *testing.T) {
	k := layerCore(t, 0)
	if k.FixedBytes().Weights != 42 || k.PDTransferTime(5, kernel.Placement{}, kernel.Placement{}) != 5 || k.OutputTokenOverhead() != 7 {
		t.Error("a delegated method answered something else")
	}
	p := k.Provenance()
	if len(p) != 1+len(theta.Terms())-2 || p[0].Name != "today" {
		t.Errorf("provenance %d entries (one node: no fabric terms), first %+v", len(p), p[0])
	}
}

// Memos are transparent: a core that has priced other steps, a fresh clone, and (under
// -tags blis_nomemo, CI's memos-off job) a build without memos price every batch the same.
func TestMemosAreTransparent(t *testing.T) {
	k := layerCore(t, 0, 0, 1)
	var first []kernel.StepEstimate
	for _, b := range batches() {
		first = append(first, k.StepTime(b))
	}
	for i, b := range batches() {
		if again, fresh := k.StepTime(b), k.Clone().StepTime(b); !reflect.DeepEqual(again, first[i]) || !reflect.DeepEqual(fresh, first[i]) {
			t.Fatalf("batch %d: first %+v, again %+v, fresh %+v", i, first[i], again, fresh)
		}
	}
}

// A layer that cannot answer at step time panics naming its layer (construction accepted it).
func TestStepTimeNamesTheLayerThatFails(t *testing.T) {
	in := inputs(t, 0)
	in.Plan.Layers[0].KernelImpl.Library = "other"
	k, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r == nil || fmt.Sprint(r)[:30] != "plan layer 0 (gemm): layer 4 (" {
			t.Fatalf("panic %v", r)
		}
	}()
	k.StepTime(batches()[0])
}

// steady is a batch of n steady decoders of context ctx each, as the engine's Steady delta
// keeps them: exact totals, never a list.
func steady(n, ctx int) kernel.Batch {
	return kernel.Batch{Decodes: kernel.DecodeTotals{Count: n, Context: int64(n) * int64(ctx), Longest: ctx}}
}

// A steady step's price is computed from the totals alone: decoders given one by one and the
// same decoders given as totals price the same (macro-stepping calls StepTime with totals).
func TestSteadyDecodesPriceFromTotals(t *testing.T) {
	k := layerCore(t, 0, 0)
	var d kernel.DecodeTotals
	for i := 0; i < 512; i++ {
		d.Add(8192, nil)
	}
	if a, b := k.StepTime(kernel.Batch{Decodes: d}), k.StepTime(steady(512, 8192)); !reflect.DeepEqual(a, b) {
		t.Fatalf("accumulated %+v, totals %+v", a, b)
	}
}

// BenchmarkSteadyDecode is ns per steady step for 64 vs 512 running requests and 1k vs 8k
// context: with Layers 2-5 standing in, it measures the core's own work, which must not grow
// with either (no per-request walk, no per-token loop).
func BenchmarkSteadyDecode(b *testing.B) {
	k := layerCore(b, make([]int, 64)...) // 64 plan layers, one stage
	for _, n := range []int{64, 512} {
		for _, ctx := range []int{1024, 8192} {
			b.Run(fmt.Sprintf("requests=%d/context=%d", n, ctx), func(b *testing.B) {
				batch := steady(n, ctx)
				k.StepTime(batch)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					k.StepTime(batch)
				}
			})
		}
	}
}
