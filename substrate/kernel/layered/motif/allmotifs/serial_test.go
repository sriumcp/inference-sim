package allmotifs_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/norm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// GIVEN every motif whose round-3 lowering states no dependent round trip although its code waits
// on its loads (streaming and copy kernels, the norms, the router GEMMs, the bf16 and fp8 GEMM main
// loops and their split-K reductions), at decode and prefill sizes
// WHEN each is costed with the serial path off and on (motif.SerialPath, DECODE_GAP §18) and priced
// at the θ of record
// THEN off, every launch states Dep 0 and InFlight 0 (round 3's lowering, unchanged); on, every
// launch it applies to states Dep >= 1, a kernel ending in a CTA-wide sum states ReduceRounds more
// chain and no other does, only Dep, UChain and InFlight differ, and no launch prices lower.
func TestSerialPathPricesEachKernelsDependentRoundTrips(t *testing.T) {
	c := layeredtest.Chip(t)
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: c})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: c, SMs: c.SMCount}
	bf, f8 := plan.DtypeBF16, plan.DtypeFP8
	g := motifs.FlagGraph
	// reduce: the kernel ends in a CTA-wide sum (motifs.ReduceRounds more chain); only: the launches
	// the serial path applies to (nil: all; a collective's copies, not its link-timed kernel).
	type tc struct {
		name   string
		inst   facts.Instance
		s      func(m int64) motif.Shape
		reduce bool
		only   []int
	}
	cases := []tc{
		{"stream", facts.Instance{Kernel: motifs.KernelStream}, func(m int64) motif.Shape {
			return motif.Shape{M: m * 2880, N: 4 * m * 2880, K: 2 * m * 2880, Batch: 3, Flags: g}
		}, false, nil},
		{"add+rmsnorm", facts.Instance{Kernel: coll.KernelAddRMSNorm}, func(m int64) motif.Shape { return motif.Shape{M: m, N: 2880, Flags: g} }, true, nil},
		{"row norm", facts.Instance{Kernel: norm.KernelRowNorm}, func(m int64) motif.Shape { return motif.Shape{M: m, N: 3072, Batch: 4, K: m * 3072 * 4, Flags: g} }, true, nil},
		{"mla elementwise", facts.Instance{Kernel: mla.KernelElementwise}, func(m int64) motif.Shape { return motif.Shape{M: m * 512, N: m * 512 * 4, Batch: 2, Flags: g} }, false, nil},
		{"fp32 router", facts.Instance{Kernel: gate.KernelFP32Router}, func(m int64) motif.Shape { return motif.Shape{M: m, N: 256, K: 3072, Flags: g} }, true, nil},
		{"bf16x3 router", facts.Instance{Kernel: gate.KernelBF16x3}, func(m int64) motif.Shape { return motif.Shape{M: m, N: 256, K: 7168, Flags: g} }, false, nil},
		{"symm all-reduce copies", facts.Instance{Kernel: coll.KernelSymmAR, Algo: coll.AlgoMultimem, Split: 16}, func(m int64) motif.Shape {
			return motif.Shape{M: m, N: 7168, Flags: g, Coll: motif.Collective{Group: 4, Bytes: m * 7168 * 2, NVLS: true}}
		}, false, []int{0, 2}},
		{"cublas", facts.Instance{Kernel: gemm.KernelCublas, Tile: [3]uint16{64, 128, gemm.BK}, Stages: 4, Split: 2}, func(m int64) motif.Shape {
			return motif.Shape{M: m, N: 2880, K: 4096, In: bf, Out: bf, Flags: g}
		}, false, nil},
		{"deepgemm", facts.Instance{Kernel: gemm.KernelFP8DeepGEMM, Tile: [3]uint16{64, 128, gemm.FP8BK}, Stages: 6}, func(m int64) motif.Shape {
			return motif.Shape{M: m, N: 3072, K: 3072, In: f8, Out: bf, Flags: g}
		}, false, nil},
		{"fp8 swap-ab", facts.Instance{Kernel: gemm.KernelFP8SwapAB, Tile: [3]uint16{128, 16, gemm.FP8BK}}, func(m int64) motif.Shape {
			return motif.Shape{M: m, N: 3072, K: 3072, In: f8, Out: bf, Flags: g}
		}, false, nil},
		{"fp8 scaled_mm", facts.Instance{Kernel: gemm.KernelFP8ScaledMM, Tile: [3]uint16{64, 128, 128}, Stages: 5}, func(m int64) motif.Shape {
			return motif.Shape{M: m, N: 3072, K: 3072, In: f8, Out: bf, Flags: g}
		}, false, nil},
	}
	cost := func(x tc, m int64, on bool) []motif.Work {
		s := motif.SerialPath
		motif.SerialPath = on
		defer func() { motif.SerialPath = s }()
		ws, err := motifs.Coster{}.CostAll(x.inst, x.s(m), motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil {
			t.Fatalf("%s M %d: %v", x.name, m, err)
		}
		return ws
	}
	for _, x := range cases {
		for _, m := range []int64{1, 8, 64, 512, 8192} {
			off, on := cost(x, m, false), cost(x, m, true)
			if len(on) != len(off) {
				t.Fatalf("%s M %d: %d launches on, %d off", x.name, m, len(on), len(off))
			}
			for j := range on {
				applies := x.only == nil
				for _, k := range x.only {
					applies = applies || k == j
				}
				if off[j].Dep != 0 || off[j].InFlight != 0 {
					t.Errorf("%s M %d launch %d: round 3's lowering moved: %+v", x.name, m, j, off[j])
				}
				if want := 0.0; applies && x.reduce {
					want = motifs.ReduceRounds
					if on[j].UChain-off[j].UChain != want {
						t.Errorf("%s M %d launch %d: chain +%v, want +%v (the CTA-wide sum)", x.name, m, j, on[j].UChain-off[j].UChain, want)
					}
				} else if on[j].UChain != off[j].UChain {
					t.Errorf("%s M %d launch %d: chain %v -> %v without a CTA-wide sum", x.name, m, j, off[j].UChain, on[j].UChain)
				}
				if applies && on[j].Dep < 1 {
					t.Errorf("%s M %d launch %d: no dependent round trip on the serial path", x.name, m, j)
				}
				y := on[j]
				y.Dep, y.UChain, y.InFlight = 0, off[j].UChain, 0
				if y != off[j] {
					t.Errorf("%s M %d launch %d: the serial path moved another term", x.name, m, j)
				}
				v0, v1 := th.Read(), th.Read()
				p0, p1 := waves.Pricer{}.Price(off[j], env, &v0), waves.Pricer{}.Price(on[j], env, &v1)
				if p1.Device < p0.Device {
					t.Errorf("%s M %d launch %d: the serial path lowered the price %v -> %v", x.name, m, j, p0.Device, p1.Device)
				}
			}
		}
	}
}
