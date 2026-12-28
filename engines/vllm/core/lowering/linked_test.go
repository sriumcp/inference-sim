// Original to blis-vllm.

package lowering

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

// GIVEN an output projection whose kernel can start behind the one before it, after each of vLLM's attentions and norms
// WHEN the forward's launches are linked
// THEN its launch is hidden behind the kernels whose launchers turn dependent launches on where nothing is stated
// (FlashInfer's generated attention, XQA, its Gemma norm) and MiniMax-M3's Triton decode, and behind no other; and the same
// kernels start behind a projection that triggers, but for M3's decode where the library scores its blocks first.
func TestAProjectionStartsBehindTheAttentionsThatTrigger(t *testing.T) {
	entry := func(r forwardRow, role string, m int) plan.LoweredLayer {
		var l plan.LoweredLayer
		l.Primitive, l.KernelImpl.Library, l.KernelImpl.Variant, l.Role = r.prim, r.lib, r.variant, role
		l.Shape.M = m
		return l
	}
	for _, c := range []struct {
		name          string
		l             plan.LoweredLayer
		before, after bool
	}{
		{"FlashInfer's generated attention", entry(rowTRTAttn, plan.RoleAttention, 0), true, true},
		{"FlashInfer's XQA", entry(rowXQA, plan.RoleAttention, 0), true, true},
		{"FlashInfer's Gemma norm", entry(rowGemmaNorm, plan.RoleTokenStream, 0), true, true},
		{"M3's Triton blocks on Hopper", entry(rowTritonEW, plan.RoleBlockSparseAttention, shapeflag.TritonBlocks), true, true},
		{"M3's Triton decode", entry(rowTritonEW, plan.RoleBlockSparseAttention, shapeflag.LibraryBlocks|shapeflag.TritonDecode), true, true},
		{"M3's Triton decode and prefill scores", entry(rowTritonEW, plan.RoleBlockSparseAttention, shapeflag.TritonScore|shapeflag.TritonDecode), true, true},
		{"M3's Triton decode after the library's scores", entry(rowTritonEW, plan.RoleBlockSparseAttention, shapeflag.ScoreBuffer|shapeflag.TritonDecode|shapeflag.FillsBuffer), false, true},
		{"M3's library blocks", entry(rowTritonEW, plan.RoleBlockSparseAttention, shapeflag.LibraryBlocks), false, false},
		{"latent attention", entry(rowTRTAttn, plan.RoleMLAAttention, 0), false, false},
		{"FlashAttention 3", entry(rowFA3, plan.RoleAttention, 0), false, false},
		{"another Triton launch", entry(rowTritonEW, plan.RoleTokenStream, 0), false, false},
	} {
		linear := entry(rowCuteDSLLinear, plan.RoleLinear, 0)
		p := &plan.PoolPlan{Forward: []plan.LoweredLayer{linear, c.l, linear}}
		linkLaunches(p, engineconfig.Runs{}, "sm_100a")
		if got := p.Forward[1].Linked > 0; got != c.before {
			t.Errorf("%s starts behind the projection before it: %t, want %t", c.name, got, c.before)
		}
		if got := p.Forward[2].Linked > 0; got != c.after {
			t.Errorf("the projection starts behind %s: %t, want %t", c.name, got, c.after)
		}
	}
}
