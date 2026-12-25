// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports round 3's int4 weight-only Marlin
// pricing and vLLM's fused grouped top-k at 88021c79a: breadth/lower_moe.py lower_marlin
// (:1403-1422: weight bytes WB["int4_wo_g32"] = 0.5 + 2/32, step/recipes/_arch_kimi.py:87-89;
// cc_per_welem_tile 3.5 for int4, 5.5 for MXFP4) and _router kind "grouped" (:850-855).
// Kernel source at vLLM 3b3ffc97: csrc/libtorch_stable/moe/grouped_topk_kernels.cu:925-975
// (grid = num_tokens, one CTA per token).

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelGroupedTopk is vLLM's fused grouped_topk (row vllm-csrc _moe_C.routing).
const KernelGroupedTopk facts.KernelID = 39

// FlagScaleG32 states an int4 weight's scale group: one bf16 scale per 32 elements (compressed-tensors
// group_size 32). An int4 weight without it is not lowered.
const FlagScaleG32 uint32 = 1 << 12

// FlagActFP8 states a grouped GEMM's activations as block FP8: e4m3 with one fp32 scale per 128
// elements of a row, quantized ahead of the GEMM (Humming's W4A8, kFp8Dynamic128Sym). Unset: bf16. Its bit is
// none of EPFlags', which a grouped GEMM states beside it.
const FlagActFP8 uint32 = 1 << 19

// FlagGroupedTopk marks a routing problem whose router is the grouped top-k (DeepSeek-V3 routing:
// use_grouped_topk), not topk_softmax; Layer 4 reads it.
const FlagGroupedTopk uint32 = 1 << 13

const (
	int4Group32      = 32
	int4ScaleBits    = 16
	mxfp8Group       = 32
	groupedThreads   = 256
	groupedOpsPerExp = 4 // CUDA-core operations per logit besides the k selection passes
)

// marlinWeight is a Marlin weight's stored bytes per element (num/den) and its dequantisation
// operations per weight element per tile (ccNum/ccDen): MXFP4 11/2, int4 7/2 (round 3).
func marlinWeight(s *motif.Shape) (num, den, ccNum, ccDen int64, err error) {
	switch s.In {
	case plan.DtypeMXFP4:
		num, den, err = weightBytes(s.In)
		return num, den, 11, 2, err
	case plan.DtypeINT4:
		if s.Flags&FlagScaleG32 == 0 {
			return 0, 0, 0, 0, fmt.Errorf("marlin: an int4 weight states no scale group")
		}
		return int64(s.In.Bits())*int4Group32 + int4ScaleBits, 8 * int4Group32, 7, 2, nil
	case plan.DtypeFP8:
		if s.Flags&FlagMicroscaled == 0 {
			return 0, 0, 0, 0, fmt.Errorf("marlin: an fp8 weight is lowered with microscaling scales only")
		}
		return mxfp8Group + 1, mxfp8Group, 1, 1, nil // e4m3 and an e8m0 scale per 32; its work is the issued instructions alone
	}
	return 0, 0, 0, 0, fmt.Errorf("marlin: weight type %q has no lowering", s.In)
}

// GroupedTopk (KernelGroupedTopk): one CTA of 256 threads per token over its router logits (fp32
// scores, the correction bias), the group and expert top-k. Shape: M tokens, Groups experts, Batch
// top_k; FlagGraph.
func GroupedTopk(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, e, k := max(s.M, 1), s.Groups, s.Batch
	if e <= 0 || k <= 0 {
		return dst, fmt.Errorf("grouped_topk: experts %d, top_k %d", e, k)
	}
	return append(dst, small(t, groupedThreads, t*e*(groupedOpsPerExp+k), t*e,
		t*e*idx+e*idx+t*k*rowBytesTopk, 1, motifs.Graph(&s))), nil
}

func init() { motifs.Register(KernelGroupedTopk, GroupedTopk) }
