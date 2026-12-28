package allmotifs_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
)

var reductions = map[string]facts.Instance{
	"one-stage read": {Kernel: coll.KernelCustomAR, Algo: coll.AlgoOneStage},
	"two-stage read": {Kernel: coll.KernelCustomAR, Algo: coll.AlgoTwoStage},
	"one-shot push":  {Kernel: coll.KernelCustomAR, Algo: coll.AlgoPushOneShot},
	"two-shot push":  {Kernel: coll.KernelCustomAR, Algo: coll.AlgoPushTwoShot},
	"two-shot read":  {Kernel: coll.KernelCustomAR, Algo: coll.AlgoPullTwoShot},
	"fused one-shot": {Kernel: coll.KernelFusedARNorm},
	"fused two-shot": {Kernel: coll.KernelFusedARNorm, Algo: coll.AlgoTwoShot},
}

// eachChip runs f with a pricer of all-reduces in seconds on a GPU of each NVLink generation.
func eachChip(t *testing.T, f func(t *testing.T, linkRate float64, price func(inst facts.Instance, ranks int32, tokens int64) float64)) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"h200", "h100", "b200", "b300", "gb200-nvl72", "gb300"} {
		t.Run(name, func(t *testing.T) {
			c, err := d.Chip(name)
			if err != nil {
				t.Fatal(err)
			}
			th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: c})
			if err != nil {
				t.Fatal(err)
			}
			v, env := th.Read(), motif.Env{Chip: c, SMs: c.SMCount}
			f(t, c.IntraNodeBwGBps*1e9, func(inst facts.Instance, ranks int32, tokens int64) float64 {
				s := motif.Shape{M: tokens, N: 4096, Flags: motifs.FlagGraph, Coll: motif.Collective{Group: ranks, Bytes: tokens * 4096 * 2}}
				ws, err := motifs.Coster{}.CostAll(inst, s, motif.Load{}, facts.KernelFacts{}, &env, nil)
				if err != nil {
					t.Fatal(err)
				}
				total := 0.0
				for _, w := range ws {
					total += waves.Pricer{}.Price(w, &env, &v).Device
				}
				return total
			})
		})
	}
}

// GIVEN every all-reduce the engines run inside a node
// WHEN its message grows from one token to 8,192, on 2, 4 and 8 GPUs
// THEN it never moves its bytes faster than the GPU's NVLink can carry one way, and never gets cheaper with a larger
// message; but for FlashInfer's two-shot form, whose few blocks at a short message must write the flags of all the others.
func TestAnAllReduceIsNeverFasterThanItsLink(t *testing.T) {
	eachChip(t, func(t *testing.T, link float64, price func(facts.Instance, int32, int64) float64) {
		for name, inst := range reductions {
			for _, n := range []int32{2, 4, 8} {
				before := 0.0
				for tokens := int64(1); tokens <= 8192; tokens *= 2 {
					at := price(inst, n, tokens)
					least := float64(n-1) / float64(n) * float64(tokens*4096*2) / link // a rank must at least receive the others' parts
					if at < least {
						t.Errorf("%s, %d GPUs, %d tokens: %.3g s, the link needs %.3g", name, n, tokens, at, least)
					}
					if at < before*(1-1e-9) && (inst != reductions["fused two-shot"] || tokens > 1024) {
						t.Errorf("%s, %d GPUs: %d tokens take %.4g s, half as many %.4g", name, n, tokens, at, before)
					}
					before = at
				}
			}
		}
	})
}

// GIVEN vLLM's one-stage all-reduce, whose threads read every peer at once
// WHEN the GPUs go from 2 to 4, three times the bytes read
// THEN a long message takes less than twice as long, because a round trip's wait covers most of the added bytes; while the
// two-stage form, which visits the peers one after the other, is the dearer one for a short message and the cheaper one
// for a long message on 8 GPUs.
func TestReadsOfSeveralPeersShareOneRoundTrip(t *testing.T) {
	eachChip(t, func(t *testing.T, _ float64, price func(facts.Instance, int32, int64) float64) {
		one, two := reductions["one-stage read"], reductions["two-stage read"]
		const short, long = 4, 4096
		if a, b := price(one, 2, long), price(one, 4, long); b >= 2*a {
			t.Errorf("4 GPUs %.4g s, 2 GPUs %.4g: the peers are read one after the other", b, a)
		}
		if a, b := price(one, 8, short), price(two, 8, short); b <= a {
			t.Errorf("short message on 8 GPUs: two stages %.4g s, one %.4g", b, a)
		}
		if a, b := price(one, 8, long), price(two, 8, long); b >= a {
			t.Errorf("long message on 8 GPUs: two stages %.4g s, one %.4g", b, a)
		}
	})
}

// GIVEN SGLang's push and FlashInfer's fused all-reduce, whose data are their own flag
// WHEN a one-token message is reduced on 2, 4 and 8 GPUs
// THEN the wait is one meeting of the ranks whatever their number: 8 GPUs cost at most a quarter more than 2.
func TestAPushMeetsItsPeersOnce(t *testing.T) {
	eachChip(t, func(t *testing.T, _ float64, price func(facts.Instance, int32, int64) float64) {
		for _, name := range []string{"one-shot push", "fused one-shot"} {
			two, eight := price(reductions[name], 2, 1), price(reductions[name], 8, 1)
			if eight < two || eight > 1.25*two {
				t.Errorf("%s: %.4g s on 2 GPUs, %.4g on 8", name, two, eight)
			}
		}
	})
}
