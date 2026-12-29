// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Qwen3.5's gated-delta-net kernels at the rows that run them, at vllm@3b3ffc977c: the Triton conv
// and FLA recurrent kernels (vllm-csrc triton.recurrent[jit]: causal_conv1d.py, flash_linear_attention
// ops/fused_recurrent.py and ops/fused_sigmoid_gating.py, the gated norm and gate prep); the CUDA
// prefill conv and fused MTP decode (vllm-csrc _C_stable_libtorch[other]: csrc/mamba/gdn_prefill_conv.cu,
// csrc/gdn/fused_gdn_decode_kernel.cu); FlashInfer's CuTe DSL chunked delta rule (flashinfer
// gdn_prefill.chunk_gated_delta_rule[cute-dsl], qwen_gdn_linear_attn.py:529-567,643), and Kimi delta attention's
// (motif/gdn kda.go), whose packed decode has no row of its own and takes that one of the same library.

// Package gdn is Layer 4 for those kernels. Each launches with a geometry its launcher fixes from the
// shape, so a problem names its kernel (motif/gdn Tag) and the rule returns it; any other problem goes
// to Next.
package gdn

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mgdn "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gdn"
)

// Chooser answers the family's tagged problems and passes every other to Next.
type Chooser struct{ Next dispatch.Chooser }

var _ dispatch.RowChooser = Chooser{}

// rows are the rows the family's kernels run on.
var rows = map[[2]string]bool{
	{"vllm-csrc", "triton.recurrent[jit]"}:                         true,
	{"vllm-csrc", "_C_stable_libtorch[other]"}:                     true,
	{"vllm-csrc", "triton.elementwise[jit]"}:                       true,
	{"flashinfer", "gdn_prefill.chunk_gated_delta_rule[cute-dsl]"}: true,
	{"flashkda", "flash_kda_fwd"}:                                  true,
}

// Choose is the tagged kernel on one of the family's rows; else Next's choice. The tag (bits 8-15)
// is read only on these rows and only when bits 24-31 are clear (motif/csa's tags share
// _C_stable_libtorch[other] and triton.elementwise[jit]); no other family's problem on these rows
// sets bits 8-15 (motif/csa FlagNormFused runs on the TileLang row, motifs.FlagSplitCap on FA3's,
// motif/coll FlagNorm on the collectives', motif/moe FlagDown on the MoE rows).
func (c Chooser) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	return c.ForRow(&q.Row).Choose(q, env)
}

// ForRow is Next's chooser for a row that is not the family's (dispatch.RowChooser).
func (c Chooser) ForRow(row *facts.Row) dispatch.Chooser {
	next := dispatch.ForRow(c.Next, row)
	if !rows[[2]string{row.Library, row.Variant}] {
		return next
	}
	return tagged{next}
}

// tagged is the family's chooser on one of its rows.
type tagged struct{ next dispatch.Chooser }

func (c tagged) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if k, ok := mgdn.KernelOf(q.Desc.Shape.Flags); ok {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: k}), nil
	}
	return c.next.Choose(q, env)
}
