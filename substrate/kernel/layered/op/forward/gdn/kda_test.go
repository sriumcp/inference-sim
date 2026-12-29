package gdn

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mgdn "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gdn"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// GIVEN Kimi delta attention of 16 heads a rank under a chain of five drafts, on the kernels of either compute capability
// WHEN steps of verifies, of a prompt and of both are lowered
// THEN a verify's rows and a prompt's are walked once each, whatever stands beside them: the verifies by the Triton walk after
// its convolution, or by FlashInfer's packed decode alone where no prompt is; the prompt by FlashKDA after one convolution,
// the planar one past 2,048 tokens where that runs; and prefix caching adds one launch, which keeps the prompt's states.
func TestVerifiesAndPromptsWalkTheirOwnRows(t *testing.T) {
	names := []plan.KernelImpl{}
	for _, r := range [][2]string{{"vllm-csrc", "triton.recurrent[jit]"}, {FlashKDA.Library, FlashKDA.Variant}, {FlashInfer.Library, FlashInfer.Variant}, {Aten.Library, Aten.Variant}} {
		names = append(names, plan.KernelImpl{Library: r[0], Variant: r[1], Version: "test", CodeHash: "test", Toolkit: "test", Arch: "sm_90a"})
	}
	const verifies = 5
	run := func(bits, keep, prompt int, verify bool) (map[facts.KernelID]op.Problem, int) {
		p := &plan.PoolPlan{ForwardRows: names, Drafts: plan.DraftPolicy{Chain: 5}, Forward: []plan.LoweredLayer{{Role: plan.RoleKDACore, KernelImpl: names[0],
			Shape: plan.PrimitiveShape{Heads: 16, HeadDim: headDim, K: 4, M: bits, Window: keep, Dtype: plan.DtypeFP32}}}}
		o, err := forward.New(p)
		if err != nil {
			t.Fatal(err)
		}
		s := &op.Shape{}
		s.Launch = plan.LaunchPiecewise
		if verify {
			for range verifies {
				s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: 6, Computed: 900, PromptLen: 900})
			}
		}
		if prompt > 0 {
			s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: prompt, PromptLen: prompt})
		}
		ps, err := o.Context(&p.Forward[0], s, nil)
		if err != nil {
			t.Fatal(err)
		}
		by := map[facts.KernelID]op.Problem{}
		for _, q := range ps {
			if k, ok := mgdn.KernelOf(q.Desc.Shape.Flags); ok {
				by[k] = q
			}
		}
		return by, len(ps)
	}
	blackwell := shapeflag.KDAPacked | shapeflag.KDAPlanar
	for _, bits := range []int{0, blackwell} {
		alone, n := run(bits, 0, 0, true)
		if packed := bits != 0; packed && (n != 1 || alone[mgdn.KernelKDAPacked].Desc.Shape.M != verifies || alone[mgdn.KernelKDAPacked].Desc.Shape.N != 6) ||
			!packed && (n != 2 || alone[mgdn.KernelConvUpdate].Desc.Shape.M != verifies) {
			t.Errorf("bits %d: verifies alone take %d launches: %+v", bits, n, alone)
		}
		for _, prompt := range []int{2000, 3000} {
			own, few := run(bits, 0, prompt, false)
			both, many := run(bits, 0, prompt, true)
			if w := both[mgdn.KernelKDAWalk].Desc.Shape; w.M != verifies || w.N != 6 || both[mgdn.KernelKDAPrefill].Desc != own[mgdn.KernelKDAPrefill].Desc || own[mgdn.KernelKDAPrefill].Desc.Shape.K != int64(prompt) {
				t.Errorf("bits %d: a prompt of %d beside verifies: %+v, alone %+v", bits, prompt, both, own)
			}
			if d := many - few; d != 2+2*(partedCopies+mergedCopies) {
				t.Errorf("bits %d: verifies beside a prompt of %d add %d launches", bits, prompt, d)
			}
			if _, got := own[mgdn.KernelKDAConv]; got != (bits != 0 && prompt > 2048) {
				t.Errorf("bits %d: the planar convolution of %d tokens: %t", bits, prompt, got)
			}
			if _, kept := run(bits, 1, prompt, false); kept != few+1 {
				t.Errorf("bits %d: keeping the states takes %d launches after %d", bits, kept, few)
			}
		}
	}
}
