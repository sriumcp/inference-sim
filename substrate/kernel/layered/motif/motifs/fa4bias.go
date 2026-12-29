// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). FlashAttention 4's kernel for compute capability 10 with a relative
// bias on its scores (kernels/ops/attention/flash_attn/cute/{flash_fwd_sm100,interface}.py@c4af57ff, SGLang's copy).

package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// KernelFA4Bias is that kernel, and with splits the sum of their partial results.
const KernelFA4Bias facts.KernelID = 119

// The launch of a 128-wide head (interface.py): scores in tiles of FA4Tile queries by FA4Tile keys, the query heads that
// share a key head packed into one run of rows (pack_gqa), two query tiles a block where there are more than one, a block an
// SM. BiasPad is the columns the bias gains when it is sheared into the keys' places.
const (
	FA4Tile = 128
	BiasPad = 256
)

// FA4Bias is KernelFA4Bias. Shape {Batch requests, M queries, K keys per request, N head dim, Groups Hq<<16|Hkv, Spread the
// positions the bias spans, In the cache type (bf16), Flags FlagGraph and the window}; Split the blocks a unit's keys are
// split over.
//
// Its pipeline is the generated prefill's (PrefillLaunch): the queries and keys are multiplied into tensor memory, one group
// of warps for each of a block's two query tiles turns the scores into probabilities, and those multiply the values. That
// kernel's counts stand in for this one's softmax loop, final stage and restart; what the bias adds is counted here.
func FA4Bias(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hkv := Heads(&s)
	split := max(int64(inst.Split), 1)
	if s.Batch <= 0 || s.M <= 0 || s.K < s.M || s.N != FA4Tile || hkv <= 0 || hq%hkv != 0 || s.Spread <= 0 || s.In.Bits() != 16 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("fa4 with a relative bias: requests %d, queries %d, keys %d, head dim %d, heads %d/%d, bias %d, a %d-bit cache on %+v",
			s.Batch, s.M, s.K, s.N, hq, hkv, s.Spread, s.In.Bits(), env)
	}
	group := hq / hkv
	p := PrefillLaunch{Units: s.Batch * hkv * split, Queries: s.M * group, Cached: s.K - s.M, Window: Window(&s), Causal: true, Group: group, Split: split}
	p.Scores = ProductClocks(FA4Tile * FA4Tile * s.N)
	p.Sums = p.Scores
	// A biased tile converts its bf16 biases, scales the scores and adds the two in the same instruction; one that no bias
	// reaches scales its scores alone, two an instruction (softmax_step, flash_fwd_sm100.py:4378-4425).
	p.Biased = Cdiv(s.Spread+BiasPad, FA4Tile)
	p.BiasClocks = float64(FA4Tile*FA4Tile) / trtform.FromBF16
	p.FarClocks = float64(FA4Tile*FA4Tile/2) / trtform.Adds
	p.TileBytes = float64(FA4Tile*s.N*bf16Bytes) + float64(FA4Tile*s.N*2*bf16Bytes)
	w := p.Work(s.N, env)
	keys := s.K
	if win := Window(&s); win > 0 {
		keys = min(keys, s.M+win-1)
	}
	out := s.Batch * s.M * hq * s.N
	bias := s.Batch * s.M * hq * min(s.Spread+BiasPad, Cdiv(keys, FA4Tile)*FA4Tile) * bf16Bytes
	w.HBM = float64(out*bf16Bytes + s.Batch*hkv*keys*2*s.N*bf16Bytes + bias + out*bf16Bytes)
	w.L2 = w.HBM
	w.Graph = Graph(&s)
	w.Linked = w.Graph != 0 // behind the shear (use_pdl=self.has_bias, flash_fwd_sm100.py:1649)
	dst = append(dst, w)
	if split > 1 {
		dst = append(dst, fa4Combine(s.Batch*s.M*hq, s.N, split, w.Graph))
	}
	return dst, nil
}

func init() { Register(KernelFA4Bias, FA4Bias) }
