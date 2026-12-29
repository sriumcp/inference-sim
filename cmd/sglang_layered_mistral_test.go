// EXPERIMENTAL (DESIGN_R4 §2): Mistral-Large-3 on SGLang.

package cmd

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"

	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
)

var mistralB200 = []string{"mistral-large-3-fp8-b200-tp8-sglang.yaml", "mistral-large-3-nvfp4-b200-tp8-sglang.yaml"}

// GIVEN Mistral-Large-3's FP8 and NVFP4 checkpoints on a B200 node
// WHEN the pool is lowered
// THEN each of its 58 expert layers chooses 4 of 128 experts in PyTorch, before FlashInfer's call, and adds the shared expert's
// output in a launch at every size, with a separate activation; the prefill has no graph and the sums over the ranks no fused
// norm; and the FP8 checkpoint's projections run on FlashInfer, the NVFP4 one's attention in bf16.
func TestMistralChoosesItsExpertsBeforeTheirKernel(t *testing.T) {
	for i, name := range mistralB200 {
		in, _, _ := sglangLayeredOf(t, name)
		p := &in.Lowered.Plan
		if p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchPiecewise {
			t.Errorf("%s: decode %s, prefill %s", name, p.Graphs.Decode, p.Graphs.Other)
		}
		chosen, experts, linears := false, 0, map[string]int{}
		for k, l := range p.Forward {
			switch l.Role {
			case plan.RoleTopK:
				chosen = l.Shape.N == 128 && l.Shape.K == 4
			case plan.RoleExperts:
				if experts++; !chosen || l.Shape.Experts != 128 || l.Shape.N != 512 {
					t.Fatalf("%s: experts entry %+v, chosen before %t", name, l, chosen)
				}
				chosen = false
				shared, sum := p.Forward[k+1], p.Forward[k+2]
				if shared.Role != plan.RoleGatedMLP || shared.Shape.Heads != 0 || shared.Shape.N != 512 || sum.Role != plan.RoleTokenStream || sum.When != (plan.StepWhen{}) {
					t.Fatalf("%s: after the experts: %+v, %+v", name, shared, sum)
				}
			case plan.RoleAllReduceNorm:
				if l.KernelImpl.Library != "sglang" {
					t.Fatalf("%s: fused all-reduce %+v", name, l)
				}
			case plan.RoleLinear:
				if l.When == (plan.StepWhen{}) {
					linears[l.KernelImpl.Library]++
				}
			}
		}
		if experts != 58 {
			t.Errorf("%s: %d expert layers, want 58", name, experts)
		}
		// q_b_proj and o_proj of every layer; the latent projection is bf16 in both, with its kernel for few rows.
		if want := []string{"flashinfer-cubin", "cublas"}[i]; linears[want] != 2*61 {
			t.Errorf("%s: linears by library %v, want %d on %s", name, linears, 2*61, want)
		}
	}
}

// GIVEN that pool's gate
// WHEN steps of few and many tokens run
// THEN one product scores the experts at every size, the small kernel's up to 16 tokens, and the choice is two PyTorch top-ks and
// no routing kernel of the experts' own.
func TestMistralGateRunsOneProduct(t *testing.T) {
	in, _, _ := sglangLayeredOf(t, mistralB200[1])
	o, err := forward.New(&in.Lowered.Plan)
	if err != nil {
		t.Fatal(err)
	}
	o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
	for _, tokens := range []int{1, 16, 17, 512} {
		products, tops := 0, 0
		c := &op.Counts{Tokens: tokens, Padded: tokens, Requests: tokens, Launch: plan.LaunchEager}
		for i := range in.Lowered.Plan.Forward {
			l := &in.Lowered.Plan.Forward[i]
			if l.Layer != 10 || !l.When.Holds(false, int64(tokens)) {
				continue
			}
			if l.Role != plan.RoleGateFP32 && l.Role != plan.RoleRouter && l.Role != plan.RoleTopK {
				continue
			}
			ps, err := o.Counts(l, c, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range ps {
				switch p.Desc.Kind {
				case dispatch.ProblemGEMM:
					if products++; p.Desc.Shape.N != 128 || p.Desc.Shape.M != int64(tokens) {
						t.Errorf("%d tokens: product %+v", tokens, p.Desc.Shape)
					}
				case dispatch.ProblemReduction:
					tops++
				default:
					t.Errorf("%d tokens: %+v", tokens, p.Desc)
				}
			}
		}
		if products != 1 || tops != 2 {
			t.Errorf("%d tokens: %d products and %d top-ks, want 1 and 2", tokens, products, tops)
		}
	}
}

// GIVEN both checkpoints
// WHEN steps grow
// THEN no step gets cheaper, and the 4-bit checkpoint's steps cost less than the 8-bit one's.
func TestMistralStepLaws(t *testing.T) {
	var took [2][]kernel.StepEstimate
	for i, name := range mistralB200 {
		_, _, l := sglangLayeredOf(t, name)
		for _, n := range []int{256, 1024, 4096, 8192} {
			took[i] = append(took[i], l.StepTime(prefillBatch(n)))
		}
		for _, b := range []int{1, 2, 8, 16} {
			took[i] = append(took[i], l.StepTime(decodeBatch(b, 8448)))
		}
		for k := range took[i] {
			if k%4 > 0 && took[i][k].Overlap < took[i][k-1].Overlap {
				t.Errorf("%s: step %d takes %v, a smaller one %v", name, k, took[i][k].Overlap, took[i][k-1].Overlap)
			}
		}
	}
	for k := range took[0] {
		if took[1][k].Overlap > took[0][k].Overlap {
			t.Errorf("step %d: NVFP4 %v, FP8 %v", k, took[1][k].Overlap, took[0][k].Overlap)
		}
	}
}
