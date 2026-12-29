// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Kimi delta attention's kernels as vLLM 3b3ffc97 runs them for GLM-5.3-Flash (vllm/models/glm5next/common/kda.py). A state is
// 128 by 128 a head, and a token brings each head a query, a key, a value and a decay of 128 channels.
//
//   - FlashKDA's prefill (csrc/smxx at MoonshotAI/FlashKDA a32181e2): a program for every 16 tokens and head prepares the
//     decayed keys and queries, the restored keys and two 16 by 16 matrices (fwd_kernel1.cuh); then a program a request and
//     head, or two that share its value channels while they all fit at once, walks the request's tiles (fwd_kernel2.cuh,
//     fwd_launch.cu).
//   - fused_recurrent_kda (Triton, vllm/third_party/flash_linear_attention/ops): a warp walks 32 value channels of a head's
//     state over a request's tokens, reads the state once and writes it after every token.
//   - FlashInfer's packed decode (flashinfer/kda_kernels/fused_kda_decode_multitoken.py at v0.7.6.post1, compute capability
//     10): the short convolution, the walk and the gated norm of a request's tokens in one program a head.
//   - The planar convolution (vllm/models/glm5next/nvidia/ops/kda_prefill_conv.py): a stencil over tiles of 16 tokens, the
//     first tokens of each request again with its history, and the history's update.

package gdn

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The family's kernels.
//
//	KDAPrefill  M requests, N mean query length, K prefill tokens, Groups heads, Wide[0] 1 if it writes state checkpoints
//	KDAWalk     M requests, N tokens a request, K heads
//	KDAPacked   M requests, N tokens a request, K heads, Batch the convolution's width
//	KDAConv     M requests, N prefill tokens, K channels (query, key and value), Batch the convolution's width
const (
	KernelKDAPrefill facts.KernelID = 191
	KernelKDAWalk    facts.KernelID = 192
	KernelKDAPacked  facts.KernelID = 193
	KernelKDAConv    facts.KernelID = 194
)

// FlashKDA's tiles and what its programs do with one.
const (
	kdaTile    = 16                          // CHUNK, tokens
	kdaRow     = kdaTile * headDim           // the elements of a tile's queries, keys, values or decays
	kdaPrepOcc = 8                           // the fewest programs of 128 threads an SM holds (__launch_bounds__)
	kdaWalkOcc = 2                           // k2_min_blocks_per_sm; its shared memory fits no third
	kdaPrepOps = 8                           // an element's conversion, square and scaling, or its running decay
	kdaPrepSFU = 3                           // an element's decay: two exponentials and a reciprocal
	kdaMatrix  = kdaTile * kdaTile           // the elements of the tile's two square matrices
	kdaSpace   = 3*kdaRow*bf16 + headDim*f32 // the workspace of a tile: two decayed rows, the restored keys, the total decay,
	kdaLeft    = kdaSpace + 2*kdaMatrix*bf16 // and the two matrices
	kdaPhases  = 4                           // a tile's products, each on the one before: scores, inverse, their sum, the state
	kdaStateOp = 2                           // a state element's sum with the update and its conversion
	kdaScores  = 3 * 2 * kdaRow * headDim    // both rows against the state, and the update's
	kdaSolve   = 2 * 2 * kdaMatrix * headDim // the two square matrices against the update
	kdaState   = headDim * headDim           // elements
	kdaGates   = 3                           // SFU operations of a decay computed in the kernel
	kdaWalkBV  = 32                          // fused_recurrent_kda's value channels a program
	kdaWarpOcc = 8                           // programs of a warp whose registers an SM holds
	convTaps   = 4                           // operations beside two a tap (convUpdate)
	convSFU    = 2                           // SiLU
	planeTile  = 512                         // _DEFAULT_BLOCK_N, channels
	planeRun   = 8 * kdaTile                 // _DEFAULT_TILES tiles, tokens
	planeOcc   = 4                           // four warps over three stages of a 16 KB tile
	planeOnce  = 1024                        // _SEQ_BLOCK_N, channels
)

// kdaPrefill is FlashKDA's two launches.
func kdaPrefill(s motif.Shape, sms int64, dst []motif.Work) []motif.Work {
	b, h := max(s.M, 1), s.Groups
	each := motifs.Cdiv(max(s.N, 1), kdaTile)
	tiles := b * each * h
	p := motif.NewWork()
	p.Grid, p.Units, p.Occ = float64(tiles), float64(tiles), kdaPrepOcc
	p.TCBF16 = f64(2 * 2 * kdaMatrix * headDim)
	p.CC = f64(3 * kdaRow * kdaPrepOps)
	p.SFU = f64(kdaRow * kdaPrepSFU)
	p.UChain, p.Dep = 2, 1
	p.HBM = float64(tiles * (3*kdaRow*bf16 + kdaTile*bf16 + kdaLeft))
	p.L2 = p.HBM
	split := int64(1)
	if 2*b*h <= kdaWalkOcc*sms { // the split walk, while all of it is resident (fwd_launch.cu vsplit_blocks)
		split = 2
	}
	w := motif.NewWork()
	w.Grid = float64(b * h * split)
	w.Units, w.Occ = w.Grid, kdaWalkOcc
	w.TCBF16 = float64(each*(kdaScores+kdaSolve)) / float64(split)
	w.CC = float64(each*(kdaState*kdaStateOp+kdaRow*kdaPrepOps)) / float64(split)
	w.UChain, w.Dep = float64(each*kdaPhases), 2
	states := 2 + s.Wide[0]
	w.HBM = float64(tiles*(2*kdaRow*bf16+kdaTile*bf16+kdaLeft) + b*h*kdaState*f32*states)
	w.L2 = w.HBM + float64((split-1)*tiles*kdaLeft)
	return append(dst, p, w)
}

// kdaWalk is fused_recurrent_kda with the decay computed inside.
func kdaWalk(s motif.Shape) motif.Work {
	b, q, h := max(s.M, 1), max(s.N, 1), s.K
	w := motif.NewWork()
	w.Grid = float64(b * h * (headDim / kdaWalkBV))
	w.Units, w.Occ = w.Grid, kdaWarpOcc
	w.CC = float64(q * (kdaWalkBV*headDim*walkOps + 3*headDim*f32))
	w.SFU = float64(q * (headDim*kdaGates + walkSFU))
	w.UChain, w.Dep = float64(q), float64(2+q)
	w.HBM = float64(b*h*kdaState*f32*(1+q) + b*h*q*(5*headDim*bf16+bf16))
	w.L2 = w.HBM + w.Grid*float64(q*3*headDim*bf16)
	return w
}

// packedTile is _pick_tile and _pick_split: how many programs of a cluster share a head's rows, how many programs an SM holds,
// and in how many parts one walks its rows.
func packedTile(units, q, sms int64) (split, held, parts int64) {
	switch {
	case q == 1:
		return 1, 4, 4
	case units*8 <= sms:
		return 8, 1, 1
	case units*4 <= sms:
		return 4, 1, 1
	case (q == 5 || q == 8) && units > sms && units < 2*sms:
		return 1, 2, 2
	case units < 2*sms:
		return 1, 1, 1
	case q <= 3:
		return 1, 4, 4
	}
	return 1, 3, 2
}

// kdaPacked is FlashInfer's packed decode. Every program of a cluster runs the convolution and the decays of its head whole.
func kdaPacked(s motif.Shape, sms int64) motif.Work {
	b, q, h, taps := max(s.M, 1), max(s.N, 1), s.K, s.Batch
	split, held, parts := packedTile(b*h, q, sms)
	w := motif.NewWork()
	w.Grid = float64(b * h * split)
	w.Units, w.Occ = w.Grid, float64(held)
	front := 3*headDim*(2*taps+convTaps) + headDim*f32 + 2*headDim*f32 // the convolution, the decays and the two norms
	w.CC = float64(q*front) + float64(q*(kdaState*walkOps+headDim*kdaPrepOps))/float64(split)
	w.SFU = float64(q*(3*headDim*convSFU+headDim*kdaGates+walkSFU)) + float64(q*headDim*convSFU)/float64(split)
	w.UChain, w.Dep = float64(q*parts), 3
	history := taps - 1
	w.HBM = float64(b * h * (kdaState*f32*(1+q) + // the state, and after each token
		3*headDim*bf16*(history+q+history-1+q) + // the history and the tokens read, the window written
		3*q*headDim*bf16)) // the decay's and the output's gates, the output
	w.L2 = w.HBM + float64(b*h*(split-1)*3*headDim*bf16*(history+q))
	return w
}

// kdaConv is causal_conv1d_planar's three launches.
func kdaConv(s motif.Shape, dst []motif.Work) []motif.Work {
	b, t, c, taps := max(s.M, 1), max(s.N, 1), s.K, s.Batch
	history := taps - 1
	ops := 2*taps + convTaps
	add := func(grid, elems, occ, bytes int64) {
		w := motif.NewWork()
		w.Grid, w.Units, w.Occ = float64(grid), float64(grid), float64(occ)
		w.CC, w.SFU = float64(elems*ops)/float64(grid), float64(elems*convSFU)/float64(grid)
		w.HBM, w.L2, w.Dep = float64(bytes), float64(bytes), 1
		dst = append(dst, w)
	}
	runs := motifs.Cdiv(t, planeRun)
	add(runs*motifs.Cdiv(c, planeTile), t*c, planeOcc, (2*t+(runs-1)*history)*c*bf16)
	part := motifs.Cdiv(c, planeOnce)
	add(b*part, b*history*c, planeOcc, 3*b*history*c*bf16)
	add(b*part, 0, planeOcc, 2*b*history*c*bf16)
	return dst
}

// kdaLaunches is the motif of kernel k.
func kdaLaunches(k facts.KernelID) motifs.Func {
	return func(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
		if env == nil || env.SMs <= 0 {
			return dst, fmt.Errorf("kda: kernel %d on an unknown chip", k)
		}
		n, sms := len(dst), int64(env.SMs)
		var err error
		switch k {
		case KernelKDAPrefill:
			if err = positive("kda prefill", s.K, s.Groups); err == nil {
				dst = kdaPrefill(s, sms, dst)
			}
		case KernelKDAWalk:
			if err = positive("kda walk", s.K); err == nil {
				dst = append(dst, kdaWalk(s))
			}
		case KernelKDAPacked:
			if err = positive("kda packed decode", s.K, s.Batch); err == nil {
				if !blackwell(env) {
					return dst, fmt.Errorf("kda packed decode: the kernel needs compute capability 10")
				}
				dst = append(dst, kdaPacked(s, sms))
			}
		default:
			if err = positive("kda convolution", s.K, s.Batch); err == nil {
				dst = kdaConv(s, dst)
			}
		}
		for i := n; i < len(dst); i++ {
			dst[i].Graph = motifs.Graph(&s)
		}
		return dst, err
	}
}

func init() {
	for k := KernelKDAPrefill; k <= KernelKDAConv; k++ {
		motifs.Register(k, kdaLaunches(k))
	}
}
