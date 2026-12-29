// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports round 3's Qwen3.5 gated-delta-net (GDN) core launches (step/recipes/_arch_qwen_next.py
// gdn_core_ops, _packed_decode, _sigmoid_gating_update, _state_copy, _fi_chunk and gdn_spec_decode;
// breadth/lower_linear.py _g_conv_update_triton, _g_conv_triton, _g_fi_io, _g_fi_fused,
// _g_cp_chunk_len and _g_fi18, at 88021c79a), in the closed form of the round-3 Go port
// (the vLLM engine's expstep package, gdn.go). The kernel facts behind each count are cited at
// vllm@3b3ffc977c (V) and flashinfer@f0f9df2b (FI, the pin's 0.7.6.post1):
//
//   - causal_conv1d_update (Triton, V vllm/model_executor/layers/mamba/ops/causal_conv1d.py): one
//     program per (request, 256 channels);
//   - fused_recurrent_gated_delta_rule_packed_decode (FLA Triton, V vllm/third_party/
//     flash_linear_attention/ops/fused_recurrent.py:455-495): BK 128, BV 4 on sm90 with an fp32
//     state, one warp, grid (V/BV, B*HV);
//   - fused_sigmoid_gating_delta_rule_update (FLA Triton, ops/fused_sigmoid_gating.py:184-280): BV
//     32, four warps, grid (V/32, N*HV): a mixed batch's decode rows;
//   - gdn_prefill_conv (CUDA, V vllm/model_executor/layers/mamba/ops/gdn_prefill_conv.py:3-49;
//     csrc/mamba/gdn_prefill_conv.cu): a pure-prefill batch's conv, q/k/v split and gate prep;
//   - causal_conv1d_fn (Triton) over a mixed batch's rows;
//   - FlashInfer chunk_gated_delta_rule on sm90 (FI flashinfer/gdn_prefill.py, gdn_kernels/
//     delta_rule_dsl): one fused CTA per (request, value head) below 8192 prefill tokens, the
//     context-parallel pipeline (T-precompute, M/N-precompute, fix-up, prefill) at and above it
//     (V qwen_gdn_linear_attn.py:255-257,2752-2756 use_cp);
//   - the same kernel and the one-token gated_delta_rule at compute capability 10, two CuTe DSL kernels whose clocks are
//     fitted (trtform.CuteChunk) or counted (trtform.StateWalk), with the choice of path read from FlashInfer 0.6.18
//     (gdn_kernels/delta_rule_dsl/varlen_helper.py);
//   - the fused MTP verify (CUDA fused_gdn_decode_post_conv_mtp, V csrc/gdn/fused_gdn_decode_kernel.cu)
//     for speculative rows.
//
// Package gdn is the GDN motif family (KernelIDs 140-149, and 191-194 in kda.go). Counts only, no θ, no time. Its problems
// name their kernel in Shape.Flags bits 8-15 (Tag), which the engine's Layer 4 reads on the family's
// rows only.
package gdn

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/exceptions"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The family's kernels.
const (
	KernelConvUpdate   facts.KernelID = 140 // causal_conv1d_update (decode rows)
	KernelPackedDecode facts.KernelID = 141 // fused_recurrent_gated_delta_rule_packed_decode
	KernelPrefillConv  facts.KernelID = 142 // gdn_prefill_conv (CUDA; pure prefill)
	KernelConvMixed    facts.KernelID = 143 // causal_conv1d_fn (Triton; mixed batch)
	KernelSigmoidDec   facts.KernelID = 144 // fused_sigmoid_gating_delta_rule_update (mixed decode rows)
	KernelStream       facts.KernelID = 145 // a streaming kernel whose SFU count is in tenths per element
	KernelChunk        facts.KernelID = 146 // FlashInfer chunk_gated_delta_rule (fused, or the CP pipeline)
	KernelSpecVerify   facts.KernelID = 147 // the MTP verify rows: conv update over q tokens + fused decode
	KernelTritonChunk  facts.KernelID = 148 // the Triton chunk_gated_delta_rule (flash-linear-attention's seven launches)
	KernelCuteDecode   facts.KernelID = 149 // FlashInfer's gated_delta_rule on a bf16 state pool (compute capability 10)
)

// TagShift is where Tag puts the kernel in Shape.Flags (bits 8-15, a motif family's own bits).
const TagShift = 8

// Tag is the flag bits that name kernel k.
func Tag(k facts.KernelID) uint32 { return uint32(k-KernelConvUpdate+1) << TagShift }

// KernelOf is the kernel flags name, and whether they name one of the family's. Bits 24-31 must be
// clear: a problem tagged there belongs to another family (motif/csa) on a shared row.
func KernelOf(flags uint32) (facts.KernelID, bool) {
	if flags>>24 != 0 {
		return 0, false
	}
	t := (flags >> TagShift) & 0xff
	k := KernelConvUpdate + facts.KernelID(t) - 1
	if t == 0 || k > KernelCuteDecode && (k < KernelKDAPrefill || k > KernelKDAConv) {
		return 0, false
	}
	return k, true
}

// Launch geometry, as the kernels' sources and round 3 state it (counts and integers).
const (
	headDim       = 128 // GDN head_k_dim == head_v_dim (config linear_key/value_head_dim)
	convChannels  = 256 // channels per conv program (causal_conv1d.py BLOCK_N)
	convTokens    = 8   // tokens per prefill-conv program (round 3's grid)
	decodeBV      = 4   // packed decode BV on sm90 with an fp32 state
	sigmoidBV     = 32  // sigmoid-gating update BV
	chunk         = 64  // FlashInfer's 64-token chunk (gdn_attn.py:46 checkpoint alignment)
	cpTokens      = 8192
	cutePieces    = 4 // the programs an SM must be short of for the context-parallel path at compute capability 10
	cpChunkStep   = 512
	streamThreads = 256
	streamVec     = 8
	smThreads     = 2048
	f32, bf16     = 4, 2
	tenths        = 10
)

// f64 is x as a float: a count the launch geometry fixes, converted at run time so no numeric
// constant meets the pricing path (P1).
func f64(x int64) float64 { return float64(x) }

// Integers a float meets are variables (P1: no numeric constant on the pricing path but 0 and 1).
var (
	three  int64 = 3
	tenthD int64 = tenths
	third  int64 = thirdN
)

// The shape conventions, per kernel (Shape.Flags carries FlagGraph and the tag):
//
//	ConvUpdate   M requests, N channels C, K conv width W, Batch bytes a request's other rows take (a fused split's)
//	PackedDecode M requests, N key heads Hk, K value heads Hv, In the state type (bf16, else fp32)
//	PrefillConv  M prefill requests, N mean query length, K prefill tokens, Batch C, Groups Hv, Wide[0] W
//	ConvMixed    M decode rows, N prefill requests, K mean query length, Batch prefill tokens, Groups C, Wide[0] W
//	SigmoidDec   M decode rows, N Hk, K Hv
//	Stream       M elements, N bytes read, K bytes written, Batch CUDA-core ops per element, Groups SFU tenths per element
//	Chunk        M prefill requests, N mean query length, K prefill tokens, Batch Hk, Groups Hv, Wide[0] 1 if it writes
//	             state checkpoints, In the state type (bf16, else fp32; compute capability 10)
//	CuteDecode   M requests, N Hk, K Hv, Batch tokens a request (a verify's), In the state type: bf16 is compute
//	             capability 10's kernel, fp32 compute capability 9's (hopperWalk)
//	TritonChunk  as Chunk
//	SpecVerify   M requests, N query width q, K channels C, Batch Hk, Groups Hv, Wide[0] W, Wide[1] what the walk leaves for
//	             the commit (KeepStates, RecordInputs, RecordUpdates), Wide[2] the committed rows a request's record
//	             holds beyond its state, In the state type (bf16, else fp32)
func convUpdate(s motif.Shape) motif.Work {
	b, c, w := max(s.M, 1), s.N, s.K
	l := motif.NewWork()
	l.Grid = float64(b * motifs.Cdiv(c, convChannels))
	l.Units, l.Occ = l.Grid, 8
	l.CC = float64(convChannels * (2*w + 4))
	l.SFU = f64(convChannels * 2)
	l.HBM = float64(b*c*bf16*2 + b*c*(w-1)*bf16*2 + c*w*bf16 + b*s.Batch)
	l.L2 = l.HBM
	l.UGdep = 4
	return l
}

// stateWidth is the bytes of one element of the recurrent state: bf16 where the shape states it, else fp32.
func stateWidth(s motif.Shape) int64 {
	if s.In == "bf16" {
		return bf16
	}
	return f32
}

// stateBytes is b requests' recurrent state traffic in and out ([Hv, D, D], width bytes an element) plus the q/k/v
// row, the output row and the gates.
func stateBytes(b, hk, hv, width int64) int64 {
	return b*hv*headDim*headDim*width*2 + b*(2*hk+hv)*headDim*bf16 + b*hv*headDim*bf16 + b*hv*2*bf16
}

func packedDecode(s motif.Shape) motif.Work {
	b, hk, hv := max(s.M, 1), s.N, s.K
	l := motif.NewWork()
	l.Grid = float64(headDim / decodeBV * b * hv)
	l.Units, l.Occ = l.Grid, 16
	l.CC = f64(decodeBV*headDim*8 + 2*headDim*f32)
	l.SFU = 6
	l.HBM = float64(stateBytes(b, hk, hv, stateWidth(s)))
	l.L2 = l.HBM + l.Grid*f64(2*headDim*bf16)
	l.Dep = 3
	return l
}

func sigmoidDecode(s motif.Shape) motif.Work {
	b, hk, hv := max(s.M, 1), s.N, s.K
	l := motif.NewWork()
	l.Grid = float64(headDim / sigmoidBV * b * hv)
	l.Units, l.Occ = l.Grid, 4
	l.CC = f64(sigmoidBV*headDim*8/4 + 2*headDim*f32)
	l.SFU = 6
	l.HBM = float64(stateBytes(b, hk, hv, f32))
	l.L2 = l.HBM + l.Grid*f64(2*headDim*bf16)
	l.Dep = 3
	return l
}

func prefillConv(s motif.Shape) motif.Work {
	bp, sq, pp, c, hv, w := max(s.M, 1), max(s.N, 1), s.K, s.Batch, s.Groups, s.Wide[0]
	grid := bp * motifs.Cdiv(sq, convTokens) * motifs.Cdiv(c, convChannels)
	t := bp * sq
	hbm := t*c*bf16*2 + bp*c*(w-1)*bf16 + c*w*bf16
	l := motif.NewWork()
	l.Grid, l.Units, l.Occ = float64(grid), float64(grid), 8
	l.CC = float64(convTokens * convChannels * (2*w + 4))
	l.SFU = f64(convTokens * convChannels * 2)
	l.L2 = float64(hbm + grid*(w-1)*convChannels*bf16)
	l.UGdep = float64(2 + min(sq, convTokens))
	l.HBM = float64(hbm + pp*(c*bf16+hv*8))
	return l
}

func convMixed(s motif.Shape) motif.Work {
	bdq, bp, sq, pp, c, w := s.M, s.N, s.K, s.Batch, s.Groups, s.Wide[0]
	t := bdq + pp
	grid := (bdq + bp*motifs.Cdiv(sq, convTokens)) * motifs.Cdiv(c, convChannels)
	l := motif.NewWork()
	l.Grid, l.Units, l.Occ = float64(max(grid, 1)), float64(max(grid, 1)), 8
	l.CC = float64(convTokens * convChannels * (2*w + 4))
	l.SFU = f64(convTokens * convChannels * 2)
	l.HBM = float64(t*c*f32 + (s.M+bp)*c*(w-1)*f32 + c*w*bf16)
	l.L2, l.Dep = l.HBM, 3
	return l
}

// stream is round 3's ew() (step/shared.py): 256 threads x 8 elements per CTA, 8 CTAs per SM, with
// the SFU operations stated in tenths per element (the gated norms' 0.1).
func stream(s motif.Shape) motif.Work {
	el := max(s.M, 1)
	grid := max(motifs.Cdiv(el, streamThreads*streamVec), 1)
	l := motif.NewWork()
	l.Grid, l.Units = float64(grid), float64(grid)
	l.Occ = f64(smThreads / streamThreads)
	l.CC = float64(s.Batch*el) / float64(grid)
	l.SFU = float64(s.Groups*el) / float64(grid*tenthD)
	l.HBM = float64(s.N + s.K)
	l.L2 = l.HBM
	return l
}

// The chunked delta rule's operations per 64-token chunk (lower_linear _G_FD2, _G_FC2, _G_FCHUNK,
// _G_SFUCHNK; _G_CCCHUNK = 2 (C^3/3 + D^2 + 2CD + C^2) and the C^3/3 term third).
const (
	fd2     = 2 * chunk * headDim * headDim
	fc2     = 2 * chunk * chunk * headDim
	fChunk  = 3*fd2 + 5*fc2
	sfuChnk = chunk*chunk + chunk
	ccNum   = 2 * (chunk*chunk*chunk + 3*(headDim*headDim+2*chunk*headDim+chunk*chunk)) // 3 x _G_CCCHUNK
	thirdN  = 2 * chunk * chunk * chunk                                                 // 3 x (2 C^3 / 3)
)

// fiIO is _g_fi_io: q, k, v, gates and output rows plus the fp32 state in and out; L2 adds the GQA
// re-reads of q and k.
func fiIO(b, l, hk, hv int64) (hbm, l2 float64) {
	t := b * l
	hbm = float64(t*(2*hk+2*hv)*headDim*bf16 + t*hv*f32*2 + b*hv*headDim*headDim*f32*2)
	l2 = hbm + float64(t*2*hk*headDim*bf16*max(hv/hk-1, 0))
	return hbm, l2
}

// cuteChunk is FlashInfer's chunk_gated_delta_rule at compute capability 10 (trtform.CuteChunk): one program per (request,
// value head) walking its chunks, or, where those leave three SMs in four idle and no state checkpoint is written, the
// context-parallel path, which cuts a prompt into pieces and joins their states.
func cuteChunk(s motif.Shape, sms int64) motif.Work {
	b, l, hk, hv := max(s.M, 1), max(s.N, 1), s.Batch, s.Groups
	f, n := &trtform.CuteChunk, motifs.Cdiv(l, chunk)
	heads, over := float64(b*hv), float64(sms)
	w := motif.NewWork()
	w.Outside = &exceptions.ChunkRule
	w.Grid, w.Units, w.Occ, w.Graph = over, over, 1, 0
	w.Clocks = (f.Start + float64(n)*f.Step) * max(1, heads/over)
	if b*hv*cutePieces < sms && s.Wide[0] == 0 {
		piece := cpChunkLen(l, hv, b*l, b, sms)
		w.Clocks = f.CPStart + float64(min(n, piece/chunk))*f.CPStep + float64(motifs.Cdiv(l, piece))*f.Fix + heads*float64(n)/over*f.Share
	}
	t := b * l
	w.HBM = float64(t*(2*hk+2*hv)*headDim*bf16 + t*hv*f32*2 + b*hv*headDim*headDim*stateWidth(s)*2)
	return w
}

// stateWalk is the block FlashInfer runs for units (requests times value heads) of q tokens (gdn_decode_bf16_state.py
// gated_delta_rule, gated_delta_rule_mtp): the wide kernel's from 1024, 512 and, for a verify, 128 units, else the baseline's, of
// the most rows that still fill the GPU four times.
func stateWalk(units, q, sms int64) *trtform.StateWalk {
	wide := trtform.StateWalkWide[:]
	switch {
	case units >= 1024:
		return &wide[0]
	case units >= 512:
		return &wide[1]
	case q > 1 && units >= 128:
		return &wide[2]
	case units <= 128:
		return &trtform.StateWalkSmall
	}
	for i := range trtform.StateWalkBase {
		if f := &trtform.StateWalkBase[i]; units*(headDim/f.Rows) >= 4*sms {
			return f
		}
	}
	return &trtform.StateWalkBase[len(trtform.StateWalkBase)-1]
}

// cuteDecode is FlashInfer's gated_delta_rule at compute capability 10 over a request's tokens. A block's four warps, one on each
// scheduler, take a clock an instruction, and an SM's blocks follow each other; a lone block takes its dependent chain. The
// state is read once and written after each token, in place or, for a verify, into the buffer of intermediate states.
func cuteDecode(s motif.Shape, sms int64) motif.Work {
	b, q, hk, hv := max(s.M, 1), max(s.Batch, 1), s.N, s.K
	f := stateWalk(b*hv, q, sms)
	issue, chain := f.One, f.Path
	if q > 1 {
		issue = f.First + float64(f.Passes-1)*f.Turn + float64(f.Passes*q)*f.Token
		chain = f.First + float64(f.Passes*q)*f.TokenPath
	}
	blocks := b * hv * (headDim / f.Rows)
	w := motif.NewWork()
	on := float64(min(blocks, sms))
	w.Grid, w.Units, w.Occ, w.Dep = on, on, 1, f.Trips
	w.Clocks = max(float64(motifs.Cdiv(blocks, sms))*issue, chain)
	w.HBM = float64(b*hv*headDim*headDim*stateWidth(s)*(1+q)) + float64(b*q*(2*hk+2*hv)*headDim*bf16)
	return w
}

// The compute capability 9 kernels of FlashInfer's one-token and multi-token gated delta rule (FI 0.6.18
// gdn_kernels/gdn_decode_pretranspose.py and gdn_decode_mtp.py), on an fp32 state.
const (
	walkThreads = 128 // NUM_THREADS, NUM_THREADS_MTP
	walkRows    = 16  // the one-token kernel's rows a program: 128 over NUM_BLOCKS_PER_STATE, at every batch
	walkOps     = 8   // operations a state element: decay, two inner products and the update
	walkSFU     = 6   // the gates' exponentials and logarithm and the two norms, a token
)

// walkTiles is get_mtp_config's rows a program by requests times value heads (gdn_decode_mtp.py:66-119): the last
// row holds past every bound.
var walkTiles = []struct{ upTo, short, rows int64 }{{64, 8, 8}, {128, 16, 16}, {448, 16, 32}, {1024, 32, 32}}

const (
	walkMost  = 64 // the rows a program past walkTiles
	walkShort = 2  // the tokens a request up to which walkTiles' short column holds
)

func walkTile(heads, q int64) int64 {
	if q == 1 {
		return walkRows
	}
	for _, t := range walkTiles {
		if heads <= t.upTo {
			if q <= walkShort {
				return t.short
			}
			return t.rows
		}
	}
	return walkMost
}

// hopperWalk is FlashInfer's gated_delta_rule (one token) or gated_delta_rule_mtp (a verify's tokens) at compute
// capability 9: a program walks its rows of one value head's state over the request's tokens, reading them once and
// writing them after each token, and reads the request's queries and keys again for itself.
func hopperWalk(s motif.Shape) motif.Work {
	b, q, hk, hv := max(s.M, 1), max(s.Batch, 1), s.N, s.K
	tile := walkTile(b*hv, q)
	w := motif.NewWork()
	w.Grid = float64(b * hv * motifs.Cdiv(headDim, tile))
	w.Units, w.Occ = w.Grid, f64(smThreads/walkThreads)
	w.CC = float64(q * (tile*headDim*walkOps + 2*headDim*f32))
	w.SFU = float64(q * walkSFU)
	w.HBM = float64(b*hv*headDim*headDim*f32*(1+q) + b*q*((2*hk+2*hv)*headDim*bf16+2*hv*bf16))
	w.L2 = w.HBM + w.Grid*float64(q*2*headDim*bf16)
	w.UChain, w.Dep = float64(q), 3
	return w
}

// chunkLaunches is _fi_chunk: the fused kernel, or the CP pipeline at >= 8192 prefill tokens when
// the fused grid would leave the SMs under-filled (B*Hv*2 < SMs).
func chunkLaunches(s motif.Shape, sms int64, dst []motif.Work) []motif.Work {
	b, l, pp, hk, hv := max(s.M, 1), max(s.N, 1), s.K, s.Batch, s.Groups
	nch := motifs.Cdiv(l, chunk)
	hbm, l2 := fiIO(b, l, hk, hv)
	if pp < cpTokens || b*hv*2 >= sms {
		w := motif.NewWork()
		w.Grid, w.Units, w.Occ = float64(b*hv), float64(b*hv), 1
		w.TCBF16 = float64(nch * fChunk)
		w.CC = float64(nch*ccNum) / float64(three)
		w.SFU = float64(nch * sfuChnk)
		w.HBM, w.L2 = hbm, l2
		w.Dep, w.UChain, w.ILP = 2, float64(5*nch), 2
		w.Graph = 0
		return append(dst, w)
	}
	t := b * l
	ccp := cpChunkLen(l, hv, t, b, sms)
	ncp := motifs.Cdiv(l, ccp)
	nblk := motifs.Cdiv(l, chunk)
	bpc := ccp / chunk
	st := hv * headDim * headDim * f32
	w := motif.NewWork()
	w.Grid = float64(hv * nblk * b)
	w.Units, w.Occ = w.Grid, 4
	w.TCBF16 = f64(fc2) + f64(third)/f64(three)
	w.CC = float64(third) / float64(three*4)
	w.SFU = chunk * chunk
	w.HBM = float64(t*hk*headDim*bf16 + t*hv*f32 + t*hv*chunk*f32)
	w.L2 = float64(t*hv*headDim*bf16 + t*hv*f32 + t*hv*chunk*f32)
	w.Graph = 0
	dst = append(dst, w)
	var fBlk int64 = 2*fc2 + 2*(2*headDim*headDim*chunk) + 2*(2*headDim*headDim*headDim)
	w = motif.NewWork()
	w.Grid = float64(hv * ncp * b)
	w.Units, w.Occ = w.Grid, 1
	w.TCBF16 = float64(bpc * fBlk)
	w.SFU = float64(bpc * chunk)
	w.HBM = float64(t*(hk+hv)*headDim*bf16 + t*hv*chunk*f32 + t*hv*f32 + b*ncp*st*2)
	w.L2 = w.HBM
	w.Graph = 0
	dst = append(dst, w)
	rows := int64(2)
	switch {
	case hv <= 8:
		rows = 32
	case hv <= 16:
		rows = 16
	}
	fix := float64(ncp*2*headDim*headDim*headDim) / float64(rows)
	w = motif.NewWork()
	w.Grid = float64(b * hv * rows)
	w.Units = w.Grid
	if hv <= 16 {
		w.Occ, w.CC = 8, fix
	} else {
		w.Occ, w.TCTF32 = 2, fix
	}
	w.HBM = float64(b*ncp*st*3 + b*st*2)
	w.L2 = w.HBM
	w.Dep = float64(ncp)
	w.Graph = 0
	dst = append(dst, w)
	w = motif.NewWork()
	w.Grid = float64(hv * ncp * b)
	w.Units, w.Occ = w.Grid, 1
	w.TCBF16 = float64(bpc * (fChunk - fc2))
	w.CC = float64(bpc*(ccNum-thirdN)) / float64(three)
	w.SFU = float64(bpc * sfuChnk)
	w.HBM = hbm + float64(t*hv*chunk*f32+b*ncp*st)
	w.L2 = l2 + float64(t*hv*chunk*f32+b*ncp*st)
	w.Dep = 2
	w.Graph = 0
	return append(dst, w)
}

// cpChunkLen is FlashInfer's choose_cp_chunk_len_host on sm90 (lower_linear _g_cp_chunk_len): the
// smallest multiple of 512 tokens whose chunk count fits the SMs per head; with few programs, the
// square-root rule rounded up to 64.
func cpChunkLen(ml, h, t, b, sms int64) int64 {
	if motifs.Cdiv(t, cpChunkStep)*h*2 < sms {
		sq := ml * chunk
		c := int64(math.Sqrt(float64(sq)))
		for c*c > sq {
			c--
		}
		for (c+1)*(c+1) <= sq {
			c++
		}
		if c*c < sq {
			c++
		}
		return max(chunk, motifs.Cdiv(c, chunk)*chunk)
	}
	target := max(1, sms/h)
	remLen, remSeqs := max(0, t-ml), max(0, b-1)
	bound := func(cl int64) int64 {
		m := min(remSeqs, remLen)
		return motifs.Cdiv(ml, cl) + m + (remLen-m)/cl
	}
	lo, hi := int64(1), max(1, motifs.Cdiv(ml, cpChunkStep))
	for lo < hi {
		mid := (lo + hi) / 2
		if bound(mid*cpChunkStep) <= target {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo * cpChunkStep
}

// What a verify leaves for its commit (a SpecVerify problem's Wide[1]).
const (
	KeepStates    = 0 // the state after every token
	RecordInputs  = 1 // SGLang's raw key, value and gate rows (Kimi delta attention): the walk writes no state
	RecordUpdates = 2 // SGLang's update vectors and normalized keys (Gated DeltaNet): the outputs come from the state as it stands
)

// replayTile is the value channels of one program of gdn_replayssm_spec_circular_kernel (block_v 64, one warp).
const replayTile = 64

// recordBytes is what a verify of t tokens writes for its commit to replay. Gated DeltaNet's keeps a high and a low half
// of each update and key and an fp32 gate a head; Kimi delta attention's one row of each input and an fp32 gate a
// channel (replayssm_ring_bytes_per_req, configs/mamba_utils.py@c4af57ff).
func recordBytes(kind, t, hk, hv int64) int64 {
	if kind == RecordInputs {
		return t * ((hk+hv)*headDim*bf16 + hv*headDim*f32 + hv*f32)
	}
	return t * (2*(hk+hv)*headDim*bf16 + hv*f32)
}

// replayVerify is gdn_replayssm_spec_circular_kernel (SGLang kernels/ops/attention/linear/gdn_replayssm_spec_decode.py
// @c4af57ff): the outputs of all q rows from products of the state, and of the recorded rows, with the queries and the
// keys, then the triangular solve among the q rows. It reads each state once and writes none.
func replayVerify(s motif.Shape) motif.Work {
	b, q, hk, hv, past := max(s.M, 1), max(s.N, 1), s.Batch, s.Groups, s.Wide[2]
	st := stateWidth(s)
	k := motif.NewWork()
	k.Grid = float64(headDim / replayTile * b * hv)
	k.Units, k.Occ = k.Grid, 8
	products := float64(4*q*headDim*(replayTile+past) + 4*q*past*replayTile + 4*q*q*headDim)
	if st == bf16 {
		k.TCBF16 = products
	} else {
		k.TCTF32 = products
	}
	k.CC = float64(4*q*q*replayTile + 4*q*headDim)
	k.SFU = float64(8 * q)
	k.UChain = float64(q)
	rows := b * q * ((2*hk+hv)*headDim*bf16 + hv*headDim*bf16 + hv*2*bf16)
	k.HBM = float64(b*hv*headDim*headDim*st + rows + recordBytes(RecordUpdates, b*(q+past), hk, hv))
	k.L2 = k.HBM
	k.Dep = float64(2 + q)
	return k
}

// specVerify is gdn_spec_decode: the conv update over the q verify tokens, then the fused MTP decode
// with one CTA per (request, value head) walking the q tokens serially and keeping each token's
// state for rollback.
func specVerify(s motif.Shape, dst []motif.Work) []motif.Work {
	bd, q, c, hk, hv, w := max(s.M, 1), max(s.N, 1), s.K, s.Batch, s.Groups, s.Wide[0]
	cu := convUpdate(motif.Shape{M: bd, N: c * q, K: w})
	if s.Wide[1] == RecordUpdates {
		return append(dst, cu, replayVerify(s))
	}
	st := stateWidth(s)
	left := bd * hv * headDim * headDim * st * q // the state after each token, the last one's in place
	if s.Wide[1] == RecordInputs {
		left = recordBytes(RecordInputs, bd*q, hk, hv)
	}
	k := motif.NewWork()
	k.Grid = float64(bd * hv)
	k.Units, k.Occ = k.Grid, 2
	k.CC = float64(q * headDim * headDim * 8)
	k.SFU = float64(q * 8)
	k.UChain = float64(q)
	k.HBM = float64(bd*hv*headDim*headDim*st + bd*q*((2*hk+hv)*headDim*bf16+hv*headDim*bf16+hv*f32) + left)
	k.L2 = k.HBM
	k.Dep = float64(2 + q)
	return append(dst, cu, k)
}

// tritonChunk is the Triton chunk_gated_delta_rule (trtform.ChunkProgram): its launches in turn, each a program per
// (request, value head, chunk) or a part of one, and the state scan, whose programs walk a request's chunks.
func tritonChunk(s motif.Shape, sms int64, dst []motif.Work) []motif.Work {
	b, l, hk, hv := max(s.M, 1), max(s.N, 1), s.Batch, s.Groups
	n, t := motifs.Cdiv(l, chunk), float64(b*l)
	heads, row := b*hv, float64(headDim*bf16)
	q, v, tri := t*float64(hk)*row, t*float64(hv)*row, t*float64(hv*chunk*bf16)
	states := t * float64(hv*headDim*headDim*bf16/chunk)
	normed := motifs.Cdiv(b*l*hk, trtform.ChunkNormTokens)
	times := func(n int64, bytes float64) float64 { return float64(n) * bytes }
	of := func(p *trtform.ChunkProgram, programs int64, walked, hbm float64) {
		dst = append(dst, chunkProgram(p, programs, sms, walked, hbm))
	}
	of(&trtform.ChunkSum, heads*n, 1, t*float64(hv*f32*2))
	of(&trtform.ChunkNorm, normed, 1, times(2, q))
	of(&trtform.ChunkNorm, normed, 1, times(2, q))
	of(&trtform.ChunkSolve, heads*n, 1, q+times(2, tri))
	of(&trtform.ChunkWU, heads*n, 1, tri+q+times(3, v))
	of(&trtform.ChunkScan, heads*(headDim/trtform.ChunkScanRows), float64(n), q+times(3, v)+states+float64(heads*headDim*headDim*2*f32))
	of(&trtform.ChunkOut, heads*n*(headDim/trtform.ChunkOutRows), 1, times(2, q)+times(3, v)+states)
	for range trtform.ChunkZeroed {
		z := motif.NewWork() // its bytes are written over by the program that fills it
		z.Grid, z.Units, z.Occ = float64(sms), float64(sms), 1
		dst = append(dst, z)
	}
	return dst
}

// chunkProgram is a launch of programs that each walk chunks in turn. An SM takes the longer of the dependent chain of the
// programs it holds, whose loads share L2's rate, once for each time it fills, and of the issue slots of all of its programs.
func chunkProgram(p *trtform.ChunkProgram, programs, sms int64, walked, hbm float64) motif.Work {
	w := motif.NewWork()
	each := float64(motifs.Cdiv(programs, sms))
	w.Occ, w.HBM = 1, hbm
	waves, share := math.Ceil(each/p.Held), min(each, p.Held)
	w.Grid = float64(min(programs, sms))
	w.Units = w.Grid * waves // a wave is what the SMs hold together
	fills := waves
	if walked > 1 {
		fills = max(each/p.Held, 1) // a walk's programs do not end together
	}
	wait := trtform.FarDie + p.Products*trtform.ProductLatency
	chain := fills * (p.Chain + wait + (walked-1)*(p.Step+wait))
	if issue := each * (p.Issue + (walked-1)*p.StepIssue); issue > chain {
		w.Clocks = issue / waves
		return w
	}
	w.Tail, w.TailLoad = chain/waves, fills/waves*walked*share*p.Load
	return w
}

func positive(name string, v ...int64) error {
	for _, x := range v {
		if x <= 0 {
			return fmt.Errorf("gdn %s: shape %v", name, v)
		}
	}
	return nil
}

// launches is the family's motif: the work of kernel k at s.
func launches(k facts.KernelID) motifs.Func {
	return func(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
		g := motifs.Graph(&s)
		n := len(dst)
		switch k {
		case KernelConvUpdate:
			if err := positive("conv update", s.N, s.K); err != nil {
				return dst, err
			}
			dst = append(dst, convUpdate(s))
		case KernelPackedDecode:
			if err := positive("packed decode", s.N, s.K); err != nil {
				return dst, err
			}
			dst = append(dst, packedDecode(s))
		case KernelSigmoidDec:
			if err := positive("sigmoid update", s.N, s.K); err != nil {
				return dst, err
			}
			dst = append(dst, sigmoidDecode(s))
		case KernelPrefillConv:
			if err := positive("prefill conv", s.Batch, s.Groups, s.Wide[0]); err != nil {
				return dst, err
			}
			dst = append(dst, prefillConv(s))
		case KernelConvMixed:
			if err := positive("mixed conv", s.Groups, s.Wide[0]); err != nil {
				return dst, err
			}
			dst = append(dst, convMixed(s))
		case KernelStream:
			if s.M < 0 || s.N < 0 || s.K < 0 || s.Batch < 0 || s.Groups < 0 {
				return dst, fmt.Errorf("gdn stream: shape %+v", s)
			}
			dst = append(dst, stream(s))
		case KernelChunk:
			if err := positive("chunk", s.Batch, s.Groups); err != nil {
				return dst, err
			}
			sms := int64(132)
			if env != nil && env.SMs > 0 {
				sms = int64(env.SMs)
			}
			if blackwell(env) {
				return append(dst, cuteChunk(s, sms)), nil
			}
			return chunkLaunches(s, sms, dst), nil // the chunk kernels never run in a graph
		case KernelCuteDecode:
			if err := positive("cute decode", s.N, s.K); err != nil {
				return dst, err
			}
			switch bw, half := blackwell(env), stateWidth(s) == bf16; {
			case bw && env.SMs > 0:
				dst = append(dst, cuteDecode(s, int64(env.SMs)))
			case !bw && !half:
				dst = append(dst, hopperWalk(s))
			default:
				return dst, fmt.Errorf("gdn cute decode: compute capability 9 runs the kernel of an fp32 state alone")
			}
		case KernelTritonChunk:
			if err := positive("triton chunk", s.Batch, s.Groups); err != nil {
				return dst, err
			}
			sms := int64(148)
			if env != nil && env.SMs > 0 {
				sms = int64(env.SMs)
			}
			return tritonChunk(s, sms, dst), nil // prefill only, and never in a graph
		case KernelSpecVerify:
			if err := positive("spec verify", s.K, s.Batch, s.Groups, s.Wide[0]); err != nil {
				return dst, err
			}
			dst = specVerify(s, dst)
		default:
			return dst, fmt.Errorf("gdn: no kernel %d", k)
		}
		for i := n; i < len(dst); i++ {
			dst[i].Graph = g
		}
		return dst, nil
	}
}

// blackwell is whether the chip is of compute capability 10.
func blackwell(env *motif.Env) bool {
	if env == nil || env.Chip == nil {
		return false
	}
	major, ok := env.Chip.CapabilityMajor()
	return ok && major == 10
}

func init() {
	for k := KernelConvUpdate; k <= KernelCuteDecode; k++ {
		motifs.Register(k, launches(k))
	}
}
