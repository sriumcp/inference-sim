package mla_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/mla"
)

// GIVEN GLM-5's index and the same one over pools of four tokens
// WHEN verifies and a long prompt are scored
// THEN the pooled one scores the same rows over a quarter of the keys, reads a quarter of them, and picks a quarter of the
// top-k; and short prompts choose their own past without a score.
func TestAPooledIndexScoresAQuarterOfTheKeys(t *testing.T) {
	g := newGLM(t)
	pooled := *g.index
	pooled.Shape.KVHeads = 4
	s := step(20, prompt(8192, 1808))
	a, b := lowered(t, g.o, g.index, s), lowered(t, g.o, &pooled, s)
	x, y := of(a, mcsa.KernelMQAPaged)[0].Desc.Shape, of(b, mcsa.KernelMQAPaged)[0].Desc.Shape
	if x.M != y.M || (y.Batch-1)*4 > x.Batch || (y.Batch+1)*4 < x.Batch {
		t.Errorf("verifies: %+v over tokens, %+v over pools", x, y)
	}
	x, y = of(a, mcsa.KernelMQARagged)[0].Desc.Shape, of(b, mcsa.KernelMQARagged)[0].Desc.Shape
	if x.M != y.M || mcsa.Float(x.Batch) != 4*mcsa.Float(y.Batch) || mcsa.Float(x.Groups) != 4*mcsa.Float(y.Groups) {
		t.Errorf("a prompt: %+v over tokens, %+v over pools", x, y)
	}
	for _, k := range of(b, mcsa.KernelTopKPerRow) {
		if k.Desc.Shape.N != topk/4 {
			t.Errorf("a row picks %d pools", k.Desc.Shape.N)
		}
	}
	short := lowered(t, g.o, &pooled, step(0, prompt(2048, 0)))
	if len(short) == 0 || len(of(short, mcsa.KernelMQARagged)) != 0 {
		t.Errorf("a short prompt: %d launches, scores %+v", len(short), of(short, mcsa.KernelMQARagged))
	}
}

// GIVEN latent attention without a rotary part on FlashInfer's two kernels, the planned one over a bf16 cache and the generated
// one over an fp8 cache, 8 ranks of 8 heads
// WHEN verifies stand beside a prompt the ranks split
// THEN each kernel runs the verifies' rows with 8 heads and an eighth of the prompt's with 64; the generated one's queries are
// exchanged in fp8, half the bytes, and its outputs in bf16; and the planned one reads 1,024 bytes a cached row.
func TestFlashInfersKernelsRunTheSplitRows(t *testing.T) {
	impl := func(r [2]string) plan.KernelImpl {
		return plan.KernelImpl{Library: r[0], Variant: r[1], Version: "test", CodeHash: "test", Toolkit: "test", Arch: "sm_90a"}
	}
	var rows []plan.KernelImpl
	for _, r := range [][2]string{{csa.Triton.Library, csa.Triton.Variant}, mla.VLLMFA3, mla.Cublas, mla.Aten} {
		rows = append(rows, impl(r))
	}
	entry := plan.LoweredLayer{Role: plan.RoleTokenAttention, KernelImpl: impl([2]string{mla.TRTRow.Library, mla.TRTRow.Variant}),
		Shape: plan.PrimitiveShape{Heads: allHeads / ranks, KVHeads: 1, HeadDim: latent, N: 256, M: 256, Window: topk, Format: units.QuantFormat{PayloadBits: 16}}}
	p := &plan.PoolPlan{ForwardRows: rows, Drafts: plan.DraftPolicy{Chain: chain}, Forward: []plan.LoweredLayer{entry, entry}}
	p.Forward[0].Shape.Dtype, p.Forward[0].Shape.Experts = plan.DtypeBF16, ranks|shapeflag.TokenPlanned
	p.Forward[1].Shape.Dtype, p.Forward[1].Shape.Experts = plan.DtypeFP8, ranks
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	s := step(6, prompt(8192, 0))
	planned, generated := lowered(t, o, &p.Forward[0], s), lowered(t, o, &p.Forward[1], s)
	var absorbed []op.Problem
	for _, q := range generated {
		if q.Desc.Kind == dispatch.ProblemAttention && q.Desc.Shape.Flags&mm.FlagAbsorbed != 0 {
			absorbed = append(absorbed, q)
		}
	}
	calls := of(planned, mcsa.KernelPlannedMLA)
	if len(calls) != 2 || len(absorbed) != 2 {
		t.Fatalf("%d planned and %d generated calls", len(calls), len(absorbed))
	}
	for i, want := range []struct{ rows, heads int64 }{{6 * (chain + 1), allHeads / ranks}, {8192 / ranks, allHeads}} {
		a, b := calls[i].Desc.Shape, absorbed[i].Desc.Shape
		if a.M != want.rows || a.Groups != want.heads || a.Batch != 1024 || b.Batch != want.rows || b.Groups>>16 != want.heads {
			t.Errorf("call %d: planned %+v, generated %+v, want %+v", i, a, b, want)
		}
	}
	x, y := pushes(planned), pushes(generated)
	if len(x) != 2 || len(y) != 2 || x[0].Desc.Shape.Coll.Bytes != 2*y[0].Desc.Shape.Coll.Bytes || x[1].Desc.Shape != y[1].Desc.Shape {
		t.Errorf("exchanges %+v and %+v", x, y)
	}
}
