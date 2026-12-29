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
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
)

// Chooser answers the family's tagged problems and passes every other to Next.
type Chooser struct{ Next dispatch.Chooser }

var _ dispatch.RowChooser = Chooser{}

// rows are the rows the family's kernels run on.
var rows = map[[2]string]bool{
	{"vllm-csrc", "mhc.tilelang[jit]"}: true, {"deep_gemm", "fp8_gemm_nt[jit]"}: true,
	{"flashmla", "flash_mla_with_kvcache"}: true, {"vllm-csrc", "_C_stable_libtorch[other]"}: true,
	{"vllm-csrc", "triton.elementwise[jit]"}: true, {"pytorch", "aten"}: true,
}

// loops are the rows where the family's tile loops and FlashInfer's sampled top-k and planned latent attention run beside
// other kernels, whose problems may set the tag's bits: only those three tags, and a streaming problem's, are read there. A
// window that spells one is 53248 to 54015 tokens long, which no lowered model's is.
var loops = map[[2]string]bool{
	{"vllm-csrc", "cute_dsl.linear[jit]"}: true, {"vllm-csrc", "triton.gemm[jit]"}: true, {"vllm-csrc", "triton.attention[jit]"}: true,
	{"flashinfer", "BatchPrefillWithPagedKVCacheWrapper[fa2]"}: true,
}

// Choose is the tagged kernel on one of the family's rows; else Next's choice. The tag is read
// only on the family's own rows: elsewhere bits 24-31 of Shape.Flags are another rule's (an
// attention problem's window, motifs.WindowShift, reaches them at a window of 256 or more, as
// Gemma 4's 1024-token sliding layers do).
func (c Chooser) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	return c.ForRow(&q.Row).Choose(q, env)
}

// ForRow is Next's chooser for a row that is not the family's (dispatch.RowChooser).
func (c Chooser) ForRow(row *facts.Row) dispatch.Chooser {
	next := dispatch.ForRow(c.Next, row)
	name := [2]string{row.Library, row.Variant}
	if !rows[name] && !loops[name] {
		return next
	}
	return tagged{next, loops[name]}
}

// tagged is the family's chooser on one of its rows, for the tags of loops alone where narrow.
type tagged struct {
	next   dispatch.Chooser
	narrow bool
}

func (c tagged) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if k, ok := mcsa.KernelOf(q.Desc.Shape.Flags); ok && (!c.narrow || k == mcsa.KernelTileLoop || k == mcsa.KernelTopKSampled || k == mcsa.KernelPlannedMLA || q.Desc.Kind == dispatch.ProblemElementwise) {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: k}), nil
	}
	return c.next.Choose(q, env)
}
