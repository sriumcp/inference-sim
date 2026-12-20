// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// DeepSeek-V4's kernels at the rows that run them (round 3, step/recipes/_arch_deepseek_v4.py, v0.25.1
// branch, 88021c79a): the TileLang mHC kernels (vllm-csrc mhc.tilelang[jit]); DeepGEMM's tf32 prenorm
// GEMM, fp8 MQA logits (ragged and paged), paged-MQA schedule metadata and fp8 batched einsum (deep_gemm,
// whose row's kernel regex covers every DeepGEMM kernel, kernels/coverage.json); FlashMLA's SM90 sparse
// decode, combine, prefill and tile planner (flashmla flash_mla_with_kvcache); the top-k and index
// kernels (vllm-csrc _C_stable_libtorch[other], triton.elementwise[jit]).

// Package csa is Layer 4 for those kernels. Each launches with a geometry its launcher fixes from the
// shape (nothing below the kernel is chosen), so a problem names its kernel (motif/csa Tag) and the rule
// returns it; any other problem goes to the engine's other rules.
package csa

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// Chooser answers the family's tagged problems and passes every other to Next.
type Chooser struct{ Next dispatch.Chooser }

var _ dispatch.Chooser = Chooser{}

// rows are the rows the family's kernels run on.
var rows = map[[2]string]bool{
	{"vllm-csrc", "mhc.tilelang[jit]"}: true, {"deep_gemm", "fp8_gemm_nt[jit]"}: true,
	{"flashmla", "flash_mla_with_kvcache"}: true, {"vllm-csrc", "_C_stable_libtorch[other]"}: true,
	{"vllm-csrc", "triton.elementwise[jit]"}: true, {"pytorch", "aten"}: true,
}

// Choose is the tagged kernel on one of the family's rows (a tagged problem on another row is an
// error); else Next's choice.
func (c Chooser) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if k, ok := mcsa.KernelOf(q.Desc.Shape.Flags); ok {
		if k == motifs.KernelStream && !rows[[2]string{q.Row.Library, q.Row.Variant}] {
			return c.Next.Choose(q, env) // a streaming kernel elsewhere is the engine's other rules'
		}
		if !rows[[2]string{q.Row.Library, q.Row.Variant}] {
			return dispatch.KernelChoice{}, fmt.Errorf("csa: kernel %d tagged on row %s %s, which does not run it", k, q.Row.Library, q.Row.Variant)
		}
		return dispatch.NewKernelChoice(facts.Instance{Kernel: k}), nil
	}
	return c.Next.Choose(q, env)
}
