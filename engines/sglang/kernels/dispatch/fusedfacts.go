// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 2).

package dispatch

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// Facts is the Layer 2 source of SGLang's rows: the Triton fused MoE's compiled facts by configuration, and no facts for a
// configuration without them (the motif then estimates registers and shared memory). Every other key goes to Next.
type Facts struct{ Next facts.Source }

// Facts answers k.
func (f Facts) Facts(k facts.Key) (facts.KernelFacts, error) {
	if k.Kernel != mm.KernelFusedMoE || k.Row.Library != RowTritonMoE.Library || k.Row.Variant != RowTritonMoE.Variant {
		return f.Next.Facts(k)
	}
	return compiledFused[k.Config], nil
}

// fusedConfigID is a tile's Layer 2 key.
func fusedConfigID(t fusedTile) facts.ConfigID {
	return facts.ConfigID(t.bm<<20 | t.bn<<8 | t.bk>>4<<4 | int64(t.stages))
}

// unswappedConfig marks the key of a build that has no compiled facts: bf16, or a block-FP8 one that swaps nothing.
const unswappedConfig facts.ConfigID = 1 << 30

// compiledFused is read from the build of the kernel both engines share an ancestor of (vllm-0.30, triton 3.7.1, sm_90a:
// substrate/registry/kernelfacts/compiled/vllm-0.30-triton-3.7.1-fused-moe-fp8block-sm90a.json.gz), the gate-up GEMM's, a proxy
// of SGLang's. Every stage count takes the three-stage build's registers and instructions; shared memory is the stages'
// tiles and the build's own fixed part.
var compiledFused = func() map[facts.ConfigID]facts.KernelFacts {
	type loop struct{ mma, fp32, lds, sts, ldg, sync, other uint32 }
	out := map[facts.ConfigID]facts.KernelFacts{}
	add := func(t fusedTile, regs uint32, l loop) {
		for s := uint8(2); s <= 5; s++ {
			t.stages = s
			var k facts.KernelFacts
			k.Regs, k.Smem, k.Threads, k.Stages, k.MMA = regs, uint32((t.bm+t.bn)*t.bk*int64(s)+8*t.bn+512), uint32(t.warps)*32, uint32(s), facts.MMAWGMMA
			k.Insts[facts.InstMMA], k.Insts[facts.InstFMA], k.Insts[facts.InstLDS], k.Insts[facts.InstSTS] = l.mma, l.fp32, l.lds, l.sts
			k.Insts[facts.InstLDG], k.Insts[facts.InstBarrier], k.Insts[facts.InstOther] = l.ldg, l.sync, l.other
			out[fusedConfigID(t)] = k
		}
	}
	add(fusedTile{bm: 16, bn: 64, bk: 128, warps: 4}, 56, loop{4, 16, 7, 0, 13, 7, 88})
	add(fusedTile{bm: 16, bn: 128, bk: 128, warps: 4}, 86, loop{8, 32, 9, 1, 16, 7, 94})
	add(fusedTile{bm: 32, bn: 128, bk: 128, warps: 4}, 148, loop{8, 64, 9, 1, 21, 7, 109})
	add(fusedTile{bm: 64, bn: 64, bk: 128, warps: 4}, 162, loop{4, 64, 7, 0, 28, 7, 128})
	add(fusedTile{bm: 64, bn: 128, bk: 128, warps: 4}, 238, loop{4, 128, 15, 1, 17, 7, 97})
	return out
}()
