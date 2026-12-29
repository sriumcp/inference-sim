// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports round 3's FA4 sm90 per-call decision (step/recipes/_arch_gemma4.py _fa4_call, 88021c79a) over
// vllm-flash-attn 8bfb5666 (the pin's FA build, cmake/external_projects/vllm_flash_attn.cmake:41-42
// @3b3ffc97): flash_attn/cute/config.py:278-279 (fp8-KV dequant at head dim 512: tile 64x64),
// :296-323 (native fp8 tile: 64x64 when max_q·G <= 64, else 128x64), :238-279 (bf16 query tiles),
// :194-211,1426-1459 (num_splits_heuristic and the native-fp8 clamp), :326-341 (two-CTA only for
// hdim_v <= 128). vLLM's FA4 metadata builders set no AOT split cap, so max_num_splits is 0 and the
// heuristic decides (vllm/v1/attention/backends/flash_attn.py:844-857,1048-1066@3b3ffc97). The query
// runs natively in fp8 on an fp8 cache at the head sizes FA4_SM90_FP8_HEAD_SIZES
// (vllm/v1/attention/backends/fa_utils.py:13-15@3b3ffc97); otherwise it stays bf16 and the cache is
// dequantized (flash_attn.py:427-455,1279-1287).

// Package fa4 is vLLM's FA4 (flash_attn.cute) sm90 kernel choice as a Layer 4 rule.
package fa4

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The kernel_impls row FA4 runs as.
const (
	Library = "vllm-flash-attn"
	Variant = "cute.flash_attn_varlen_func[jit]"
)

// NativeFP8HeadSizes is FA4_SM90_FP8_HEAD_SIZES (fa_utils.py:13-15@3b3ffc97).
var NativeFP8HeadSizes = map[int64]bool{64: true, 96: true, 128: true, 192: true, 256: true}

const maxSplits = 128

// Set is the rule set of vLLM's FA4 row.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{{Library: Library, Variant: Variant}: Rule}}
}

// Call is the call-wide choice of one varlen FA4 call.
type Call struct {
	TM, TN              int64
	Pack, Local, Native bool
	Splits              int64
}

// Choose is _fa4_call: the call of longest query maxq and key maxk rows over b requests, at heads
// hq/hkv, head dim d, window w (0: none), on an fp8 cache, over sms SMs.
func Choose(maxq, maxk, b, hq, hkv, d, w, sms int64) Call {
	return choose(maxq, maxk, b, hq, hkv, d, w, sms, false)
}

// choose is Choose, or on compute capability 10 its choice for an equal head dim: tiles of 128x128, and a query in fp8 at every
// head size (flash_attn/cute/config.py select_initial_fwd_tile, select_fwd_config; attention.py:512-529@3b3ffc97).
func choose(maxq, maxk, b, hq, hkv, d, w, sms int64, sm100 bool) Call {
	g := hq / hkv
	c := Call{Native: sm100 || NativeFP8HeadSizes[d], Pack: g > 1}
	c.Local = w > 0 && maxk > w
	switch {
	case sm100:
		c.TM, c.TN = 128, 128
	case c.Native && maxq*g <= 64:
		c.TM, c.TN = 64, 64
	case c.Native:
		c.TM, c.TN = 128, 64
	case d > 256:
		c.TM, c.TN = 64, 64
	case c.Local:
		c.TM, c.TN = 128, 64
	default:
		c.TM, c.TN = 128, 80
	}
	loaded := maxk
	if c.Local {
		loaded = min(maxk, w+c.TM)
	}
	pg, hm := int64(1), g
	if c.Pack {
		pg, hm = g, 1
	}
	total := b * hkv * hm * motifs.Cdiv(maxq*pg, c.TM)
	nblk := motifs.Cdiv(loaded, c.TN)
	c.Splits = 1
	if nblk > 4 && total > 0 {
		c.Splits = max(1, min(sms/total, maxSplits, nblk))
	}
	if c.Native && c.Splits > 1 {
		c.Splits = min(c.Splits, max(1, nblk), max(1, sms/max(1, total)))
	}
	return c
}

// Rule chooses FA4's tile, splits, packing, mask and query type for one attention problem: the
// motifs.FA4 encoding, from the call's extents (Shape.Wide: longest query, longest key, requests).
func Rule(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemAttention {
		return dispatch.KernelChoice{}, fmt.Errorf("fa4: problem kind %d", q.Desc.Kind)
	}
	hq, hkv := motifs.Heads(s)
	maxq, maxk, b := max(s.Wide[0], 1), max(s.Wide[1], 1), s.Wide[2]
	if s.Flags&mla.FlagMLA != 0 && s.Flags&mla.FlagAbsorbed == 0 {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mla.KernelFA4Prefill}), nil
	}
	if b <= 0 || s.N <= 0 || hkv <= 0 || hq%hkv != 0 || q.Ctx.SMs <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("fa4: call of %d requests, head dim %d, heads %d/%d, SMs %d", b, s.N, hq, hkv, q.Ctx.SMs)
	}
	if s.In.Bits() != 8 {
		return dispatch.KernelChoice{}, fmt.Errorf("fa4: a %d-bit cache (the bf16 cache runs an FA3/FA4 mix, not lowered)", s.In.Bits())
	}
	c := choose(maxq, maxk, b, hq, hkv, s.N, motifs.Window(s), int64(q.Ctx.SMs), q.Ctx.Capability == 10)
	var a uint8
	if c.Pack {
		a |= motifs.FA4Pack
	}
	if c.Local {
		a |= motifs.FA4Local
	}
	if c.Native {
		a |= motifs.FA4Native
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelFA4,
		Tile: [3]uint16{uint16(c.TM), uint16(c.TN)}, Split: uint16(c.Splits), Algo: a}), nil
}
