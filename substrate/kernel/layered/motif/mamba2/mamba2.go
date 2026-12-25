// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// The Mamba2 mixer's kernels, as the two pinned engines ship them (their Triton bodies, tile sets and
// per-program work are the same; the engines differ in how a step's prefill tokens are cut into chunks,
// which Layer 5 states in the shapes, and in the launch parameters their Layer 4 rules choose). Cited at
// SGLang c4af57ff (sg, python/sglang/kernels/ops/mamba/triton_ops/) and vLLM 3b3ffc977c (vl,
// vllm/model_executor/layers/mamba/ops/):
//
//   - _causal_conv1d_fwd_kernel (prefill): 8 tokens x 256 channels per program, the conv state's look-back
//     read for a sequence with a prefix and written at its end (vl causal_conv1d.py:610,715-763; sg
//     causal_conv1d_triton.py:22,92-110,564-618);
//   - _causal_conv1d_update_kernel (decode): one program per (request, 256 channels) (vl
//     causal_conv1d.py:1247-1295; sg causal_conv1d_triton.py:1266-1381);
//   - mamba_chunk_scan_combined's five kernels in launch order: _chunk_cumsum_fwd (softplus of dt and the
//     per-chunk cumulative dA), _chunk_state_fwd (each chunk's state, x^T (B decay dt), P x N x C MMA),
//     _state_passing_fwd (the chunk states carried across chunks, one serial loop per program),
//     _bmm_chunk_fwd (C B^T per chunk and group, C x C x N MMA), _chunk_scan_fwd (the output: C times the
//     carried state plus the causal intra-chunk term) (vl ssd_combined.py, ssd_chunk_state.py:26-36,
//     126-347, ssd_state_passing.py:64-122, ssd_bmm.py:15-188, ssd_chunk_scan.py:572; sg ssd_combined.py:
//     127-210 and the same files);
//   - SGLang's final-state recompute, chunk_state_varlen, over each sequence's last partial chunk (sg
//     ssd_combined.py:198-206; ssd_chunk_state.py:455-631,783);
//   - selective_state_update (decode): one program per (BLOCK_SIZE_M head-dim rows, request, head) with the
//     whole state width, reading and writing the fp32 state (vl mamba_ssm.py:111-149,617-707; sg
//     mamba_ssm.py:463-478);
//   - the gated RMSNorm, _layer_norm_fwd_1pass_kernel with the group the rank's whole width (sg
//     layernorm_gated.py:258-338; mixer2_rms_norm_gated.py:130-133).
//
// The chunk kernels are autotuned at run time over the config sets the sources list (keyed on the head
// dims, never on the batch); which config wins is not readable from the source, so Layer 4 states the one
// it assumes (engines' kernels/BASIS.md). Counts only, no θ, no time. A problem names its kernel in
// Shape.Flags bits 16-23 (Tag): on the recurrent rows the gated-delta-net family tags bits 8-15 and the
// compressed sparse family bits 24-31, so the three never meet.
package mamba2

import (
	"fmt"
	"math/bits"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The family's kernels (KernelIDs 150-161).
const (
	KernelConvFwd     facts.KernelID = 150 // _causal_conv1d_fwd_kernel (prefill)
	KernelConvUpdate  facts.KernelID = 151 // _causal_conv1d_update_kernel (decode)
	KernelCumsum      facts.KernelID = 152 // _chunk_cumsum_fwd
	KernelChunkState  facts.KernelID = 153 // _chunk_state_fwd
	KernelStatePass   facts.KernelID = 154 // _state_passing_fwd
	KernelBmm         facts.KernelID = 155 // _bmm_chunk_fwd
	KernelChunkScan   facts.KernelID = 156 // _chunk_scan_fwd
	KernelStateVarlen facts.KernelID = 157 // _chunk_state_varlen_kernel (SGLang's final states)
	KernelSSU         facts.KernelID = 158 // selective_state_update
	KernelGatedNorm   facts.KernelID = 159 // _layer_norm_fwd_1pass_kernel, gated RMSNorm
	// The commit of a verify's accepted states, one launch over every Mamba layer
	// (kernels/ops/mamba/mamba_state_scatter_triton.py@c4af57ff).
	KernelStateScatter facts.KernelID = 160 // fused_mamba_state_scatter_with_mask
	KernelConvScatter  facts.KernelID = 161 // fused_conv_window_scatter_multi

	lastKernel = KernelConvScatter
)

// TagShift is where Tag puts the kernel in Shape.Flags (bits 16-23).
const TagShift = 16

// Tag is the flag bits that name kernel k.
func Tag(k facts.KernelID) uint32 { return uint32(k-KernelConvFwd+1) << TagShift }

// KernelOf is the kernel flags name, and whether they name one of the family's: bits 16-23 hold the tag
// and bits 8-15 and 24-31 are clear (another family's tag on a shared row).
func KernelOf(flags uint32) (facts.KernelID, bool) {
	if flags>>24 != 0 || (flags>>8)&0xff != 0 {
		return 0, false
	}
	t := (flags >> TagShift) & 0xff
	if t == 0 || t > uint32(lastKernel-KernelConvFwd+1) {
		return 0, false
	}
	return KernelConvFwd + facts.KernelID(t) - 1, true
}

// Launch geometry the kernels' sources fix (counts and integers).
const (
	convTokens   = 8   // BLOCK_M, tokens per prefill-conv program
	convChannels = 256 // BLOCK_N, channels per conv program
	// convOps and convSFU are the conv's work per element: W multiply-adds, the bias, and SiLU's
	// multiply and divide on the CUDA cores, its exponential and reciprocal on the SFU.
	convExtra = 4
	convSFU   = 2
	// The cumsum's work per element: softplus (exp, log1p), the dt bias and clamp, dt·A and the scan.
	cumsumOps, cumsumSFU = 6, 2
	// The chunk state's per-element prep of B (decay·dt) and the scan's decay per (row, key) pair.
	stateScaleOps = 3
	scanDecayOps  = 4
	// The state update's operations per state element: dA·state + dt·B·x, then C·state accumulated.
	ssuOps = 5
	// The gated norm's operations per element: SiLU of the gate (a multiply, a divide), the product, the
	// square and sum, the weight; one SFU exponential per element, one rsqrt per row.
	normOps, normSFU = 6, 1
	normRowsMax      = 4 // rows_per_block bound (layernorm_gated.py:258-338)
	normWarps        = 4
	smThreads        = 2048 // resident threads per SM, compute capability 9.0
	maxCTAs          = 32   // resident CTAs per SM
	warpThreads      = 32
	bf16, f32        = 2, 4
	scalarsPerToken  = 2    // dt_out and dA_cumsum, fp32, per (token, head)
	twoOps           = 2    // a multiply-add is two operations
	scatterBlock     = 1024 // BLOCK_SIZE of the commit kernels (mamba_state_scatter_triton.py:391,727)
	// PyTorch's index kernel: 128 threads a program, 4 elements a thread, one after the other
	// (launch_size_nd, launch_bound2; aten/src/ATen/native/cuda/IndexKernel.cu:20-59@v2.9.1).
	indexThreads, indexElements = 128, 4
	// Its dependent global reads per element: each index, then the element.
	gatherTrips, putTrips = 3, 2
)

// indexOps are the instructions a thread of PyTorch's index kernel issues for its four elements, over three coalesced
// dimensions (layers, requests, a state): the gather through two index tensors and the put through one. They are read
// off the sm_90 and sm_100 code of index_elementwise_kernel over 2-byte elements in the torch 2.9.1 wheel
// (torch-2.9.1-cp312-cp312-manylinux_2_28_x86_64.whl, libtorch_cuda.so), along the path of valid indices.
type indexOps struct{ gather, put int64 }

func indexCode(env *motif.Env) indexOps {
	if env != nil && env.Chip != nil {
		if major, ok := env.Chip.CapabilityMajor(); ok && major == 10 {
			return indexOps{gather: 568, put: 444}
		}
	}
	return indexOps{gather: 576, put: 459}
}

// f64 is x as a float: a count fixed by the launch geometry, converted at run time so no numeric constant
// meets the pricing path (P1).
func f64(x int64) float64 { return float64(x) }

// occ is the resident CTAs per SM of a launch of warps warps: the thread budget, at most maxCTAs.
func occ(warps int64) float64 { return f64(min(maxCTAs, smThreads/(max(warps, 1)*warpThreads))) }

// unit is a work vector of grid CTAs, each doing the per-unit amounts given, with HBM and L2 bytes moved
// in total.
func unit(grid, warps, tc, cc, sfu, hbm, l2 int64) motif.Work {
	w := motif.NewWork()
	g := max(grid, 1)
	w.Grid, w.Units, w.Occ = f64(g), f64(g), occ(warps)
	w.TCBF16, w.CC, w.SFU = f64(tc), f64(cc), f64(sfu)
	w.HBM, w.L2 = f64(hbm), f64(max(l2, hbm))
	return w
}

// The shape conventions, per kernel (Shape.Flags carries FlagGraph and the tag; P the head dim and S the
// state size are Wide[0] and Wide[1] where a kernel reads them):
//
//	ConvFwd     M prefill tokens, N channels C, K conv width W, Batch token blocks launched (programs
//	            along the tokens), Groups token blocks with work, Wide[0] sequences, Wide[1] sequences
//	            with a prefix
//	ConvUpdate  M requests, N channels C, K conv width W, Batch tokens a request (0: one), Groups 1 when
//	            each token's window goes to the intermediate buffer and the state is left (a verify)
//	Cumsum      M chunks, N heads H, K chunk size L, Batch tokens
//	ChunkState  M chunks, N heads H, K chunk size L, Batch groups G, Wide P, S
//	StatePass   M chunks, N heads H, K the longest serial run of chunks, Batch the programs' batch axis,
//	            Groups the sequences whose initial state is read, Wide P, S
//	Bmm         M chunks, N groups G, K chunk size L, Wide[1] S
//	ChunkScan   M chunks, N heads H, K chunk size L, Batch groups G, Wide P, S
//	StateVarlen M sequences, N heads H, K tail tokens summed over the sequences, Batch groups G, Wide P, S
//	SSU         M requests, N heads H, K groups G, Wide P, S, Batch tokens a request (0: one), Groups 1
//	            when each token's state goes to the intermediate buffer and the state is left (a verify)
//	StateScatter M requests, N state elements a layer (H·P·S, fp32), K layers
//	ConvScatter  M requests, N window elements a layer (C·(W-1), bf16), K layers
//	             either with Groups 1 when PyTorch's index kernel copies instead: cache[:, slots] = buffer[:, rows, steps]
//	GatedNorm   M tokens, N the group width, K groups
//
// Instances (Layer 4): ChunkState, Bmm and ChunkScan Tile (BLOCK_M, BLOCK_N, BLOCK_K) and Warps;
// StatePass Tile[0] BLOCK_SIZE and Warps; Cumsum Tile[0] BLOCK_SIZE_H; SSU Tile[0] BLOCK_SIZE_M and Warps.

func convFwd(s motif.Shape) (motif.Work, error) {
	t, c, w, launched, busy, seqs, pre := s.M, s.N, s.K, s.Batch, s.Groups, s.Wide[0], s.Wide[1]
	if t <= 0 || c <= 0 || w < 2 || busy <= 0 || launched < busy || seqs <= 0 || pre < 0 || pre > seqs {
		return motif.Work{}, fmt.Errorf("mamba2 conv: shape %+v", s)
	}
	cb := motifs.Cdiv(c, convChannels)
	grid := launched * cb
	work := t * c * (twoOps*w + convExtra)
	hbm := t*c*bf16*2 + seqs*c*(w-1)*bf16 + pre*c*(w-1)*bf16 + c*w*bf16
	l2 := hbm + busy*cb*(w-1)*convChannels*bf16
	u := unit(grid, normWarps, 0, 0, 0, hbm, l2)
	u.CC = f64(work) / u.Units
	u.SFU = f64(t*c*convSFU) / u.Units
	u.UGdep = f64(convTokens)
	return u, nil
}

func convUpdate(s motif.Shape) (motif.Work, error) {
	b, c, w, t := max(s.M, 1), s.N, s.K, max(s.Batch, 1)
	if c <= 0 || w < 2 || s.Groups < 0 || s.Groups > 1 {
		return motif.Work{}, fmt.Errorf("mamba2 conv update: shape %+v", s)
	}
	grid := b * motifs.Cdiv(c, convChannels)
	// each token's input read and output written; the window read once; written back once, or once
	// per token into the intermediate buffer (a verify)
	written := b * c * (w - 1) * bf16
	if s.Groups == 1 {
		written *= t
	}
	hbm := b*t*c*bf16*2 + b*c*(w-1)*bf16 + written + c*w*bf16
	u := unit(grid, normWarps, 0, t*convChannels*(twoOps*w+convExtra), t*convChannels*convSFU, hbm, hbm)
	u.UGdep = 2
	return u, nil
}

// scatter is a commit kernel: per (request, layer) entry of n elements of el bytes, read from the
// accepted step's slot and written to the cache, in programs of scatterBlock elements.
func scatter(s motif.Shape, el int64) (motif.Work, error) {
	b, n, layers := s.M, s.N, s.K
	if b <= 0 || n <= 0 || layers <= 0 {
		return motif.Work{}, fmt.Errorf("mamba2 state commit: shape %+v", s)
	}
	grid := b * layers * motifs.Cdiv(n, scatterBlock)
	hbm := 2 * b * layers * n * el
	return unit(grid, normWarps, 0, 0, 0, hbm, hbm), nil
}

// indexed is a commit written with PyTorch's advanced indexing: a gather of the accepted entries into a new tensor, then a
// put of that tensor into the cache, each computing every element's address on its own.
func indexed(s motif.Shape, el int64, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.M <= 0 || s.N <= 0 || s.K <= 0 {
		return dst, fmt.Errorf("mamba2 indexed commit: shape %+v", s)
	}
	n, code := s.M*s.N*s.K, indexCode(env)
	for _, k := range [2][2]int64{{code.gather, gatherTrips}, {code.put, putTrips}} {
		w := unit(motifs.Cdiv(n, indexThreads*indexElements), normWarps, 0, k[0]*indexThreads, 0, twoOps*n*el, 0)
		w.UGdep, w.Graph = f64(k[1]*indexElements), motifs.Graph(&s)
		dst = append(dst, w)
	}
	return dst, nil
}

func cumsum(inst facts.Instance, s motif.Shape) (motif.Work, error) {
	nc, h, l, t, bh := s.M, s.N, s.K, s.Batch, int64(inst.Tile[0])
	if nc <= 0 || h <= 0 || l <= 0 || t <= 0 || bh <= 0 {
		return motif.Work{}, fmt.Errorf("mamba2 cumsum: instance %+v, shape %+v", inst, s)
	}
	grid := nc * motifs.Cdiv(h, bh)
	hbm := t*h*bf16 + nc*l*h*f32*scalarsPerToken + h*f32*2
	u := unit(grid, normWarps, 0, bh*l*cumsumOps, bh*l*cumsumSFU, hbm, hbm)
	u.UChain = f64(int64(bits.Len64(uint64(l))))
	return u, nil
}

// tiles is a tiled kernel's CTAs over an m x n output at instance tile (BLOCK_M, BLOCK_N).
func tiles(inst facts.Instance, m, n int64) (bm, bn, bk, t int64, err error) {
	bm, bn, bk = int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Tile[2])
	if bm <= 0 || bn <= 0 || bk <= 0 || inst.Warps == 0 {
		return 0, 0, 0, 0, fmt.Errorf("mamba2: instance %+v states no tile", inst)
	}
	return bm, bn, bk, motifs.Cdiv(m, bm) * motifs.Cdiv(n, bn), nil
}

func pAndS(s motif.Shape) (int64, int64, error) {
	if s.Wide[0] <= 0 || s.Wide[1] <= 0 {
		return 0, 0, fmt.Errorf("mamba2: head dim %d, state %d", s.Wide[0], s.Wide[1])
	}
	return s.Wide[0], s.Wide[1], nil
}

func chunkState(inst facts.Instance, s motif.Shape) (motif.Work, error) {
	nc, h, l, g := s.M, s.N, s.K, s.Batch
	p, st, err := pAndS(s)
	if err != nil || nc <= 0 || h <= 0 || l <= 0 || g <= 0 || h%g != 0 {
		return motif.Work{}, fmt.Errorf("mamba2 chunk state: shape %+v: %v", s, err)
	}
	bm, bn, bk, tl, err := tiles(inst, p, st)
	if err != nil {
		return motif.Work{}, err
	}
	grid := tl * nc * h
	hbm := nc*l*h*p*bf16 + nc*l*g*st*bf16 + nc*l*h*f32*scalarsPerToken + nc*h*p*st*f32
	l2 := grid*(l*bm*bf16+l*bn*bf16+l*f32*scalarsPerToken) + nc*h*p*st*f32
	u := unit(grid, int64(inst.Warps), twoOps*bm*bn*l, l*bn*stateScaleOps, l, hbm, l2)
	u.UChain = f64(motifs.Cdiv(l, bk))
	return u, nil
}

func statePass(inst facts.Instance, s motif.Shape) (motif.Work, error) {
	nc, h, chain, batch, init := s.M, s.N, s.K, s.Batch, s.Groups
	p, st, err := pAndS(s)
	bs := int64(inst.Tile[0])
	if err != nil || nc <= 0 || h <= 0 || chain <= 0 || chain > nc || batch <= 0 || init < 0 || bs <= 0 {
		return motif.Work{}, fmt.Errorf("mamba2 state passing: instance %+v, shape %+v: %v", inst, s, err)
	}
	dim := p * st
	grid := motifs.Cdiv(dim, bs) * batch * h
	hbm := nc*h*dim*f32*2 + init*h*dim*f32 + batch*h*dim*f32
	u := unit(grid, int64(inst.Warps), 0, chain*bs*twoOps, chain, hbm, hbm)
	// each chunk's state is loaded after the previous one's update (one loop iteration per chunk)
	u.UMchain, u.UChain = f64(chain), f64(chain*twoOps)
	return u, nil
}

func bmm(inst facts.Instance, s motif.Shape) (motif.Work, error) {
	nc, g, l := s.M, s.N, s.K
	st := s.Wide[1]
	if nc <= 0 || g <= 0 || l <= 0 || st <= 0 {
		return motif.Work{}, fmt.Errorf("mamba2 bmm: shape %+v", s)
	}
	bm, bn, bk, tl, err := tiles(inst, l, l)
	if err != nil {
		return motif.Work{}, err
	}
	grid := tl * nc * g
	hbm := nc*g*l*st*bf16*2 + nc*g*l*l*f32
	l2 := grid*(bm+bn)*st*bf16 + nc*g*l*l*f32
	u := unit(grid, int64(inst.Warps), twoOps*bm*bn*st, 0, 0, hbm, l2)
	u.UChain = f64(motifs.Cdiv(st, bk))
	return u, nil
}

func chunkScan(inst facts.Instance, s motif.Shape) (motif.Work, error) {
	nc, h, l, g := s.M, s.N, s.K, s.Batch
	p, st, err := pAndS(s)
	if err != nil || nc <= 0 || h <= 0 || l <= 0 || g <= 0 || h%g != 0 {
		return motif.Work{}, fmt.Errorf("mamba2 chunk scan: shape %+v: %v", s, err)
	}
	bm, bn, bk, tl, err := tiles(inst, l, p)
	if err != nil {
		return motif.Work{}, err
	}
	grid := tl * nc * h
	// the causal intra-chunk term: row tile i of t reads (i+1)·BLOCK_M keys, (t+1)/2 tiles' worth on average
	t := motifs.Cdiv(l, bm)
	keys := bm * (t + 1) / 2
	tc := twoOps * bm * bn * (st + keys)
	cc := bm*keys*scanDecayOps + bm*bn*twoOps
	hbm := nc*g*l*l*f32 + nc*g*l*st*bf16 + nc*h*(l*p*bf16*2+st*p*f32+l*f32*scalarsPerToken)
	l2 := grid*(bm*keys*f32+keys*bn*bf16+bm*st*bf16+st*bn*f32+bm*bn*bf16) + hbm
	u := unit(grid, int64(inst.Warps), tc, cc, bm*keys, hbm, l2)
	u.UChain = f64(motifs.Cdiv(st+keys, bk))
	return u, nil
}

func stateVarlen(inst facts.Instance, s motif.Shape) (motif.Work, error) {
	b, h, tail, g := s.M, s.N, s.K, s.Batch
	p, st, err := pAndS(s)
	if err != nil || b <= 0 || h <= 0 || tail < b || g <= 0 {
		return motif.Work{}, fmt.Errorf("mamba2 state varlen: shape %+v: %v", s, err)
	}
	bm, bn, bk, tl, err := tiles(inst, p, st)
	if err != nil {
		return motif.Work{}, err
	}
	grid := tl * b * h
	hbm := b*h*p*st*f32*2 + tail*h*p*bf16 + tail*g*st*bf16 + tail*h*f32*scalarsPerToken
	l2 := hbm + grid*(bm+bn)*bf16*tail/b
	u := unit(grid, int64(inst.Warps), 0, 0, 0, hbm, l2)
	u.TCBF16 = f64(twoOps*h*p*st*tail) / u.Units
	u.CC = f64(tail*h*st*stateScaleOps) / u.Units
	u.UChain = f64(motifs.Cdiv(motifs.Cdiv(tail, b), bk))
	return u, nil
}

func ssu(inst facts.Instance, s motif.Shape) (motif.Work, error) {
	b, h, g := max(s.M, 1), s.N, s.K
	p, st, err := pAndS(s)
	bm := int64(inst.Tile[0])
	if err != nil || h <= 0 || g <= 0 || h%g != 0 || bm <= 0 || inst.Warps == 0 {
		return motif.Work{}, fmt.Errorf("mamba2 state update: instance %+v, shape %+v: %v", inst, s, err)
	}
	if s.Groups < 0 || s.Groups > 1 {
		return motif.Work{}, fmt.Errorf("mamba2 state update: shape %+v", s)
	}
	t := max(s.Batch, 1)
	grid := motifs.Cdiv(p, bm) * b * h
	state := b * h * p * st * f32
	// the state read once; written back once, or once per token into the intermediate buffer (a verify)
	written := state
	if s.Groups == 1 {
		written *= t
	}
	io := b * t * (h*p*bf16*2 + g*st*bf16*2 + h*f32*2)
	l2 := state + written + io + t*grid*st*bf16*2
	u := unit(grid, int64(inst.Warps), 0, t*bm*st*ssuOps, t*(bm+1), state+written+io, l2)
	u.Dep = 2
	return u, nil
}

func gatedNorm(s motif.Shape, sms int64) (motif.Work, error) {
	m, n, g := max(s.M, 1), s.N, s.K
	if n <= 0 || g <= 0 {
		return motif.Work{}, fmt.Errorf("mamba2 gated norm: shape %+v", s)
	}
	rows := min(int64(1)<<bits.Len64(uint64(motifs.Cdiv(m, 2*sms)-1)), normRowsMax)
	grid := motifs.Cdiv(m, rows) * g
	hbm := m*n*g*bf16*3 + m*g*f32
	u := unit(grid, normWarps, 0, rows*n*normOps, rows*n*normSFU+rows, hbm, hbm)
	u.UChain = f64(int64(bits.Len64(uint64(n))))
	return u, nil
}

// launches is the family's motif: the work of kernel k at s.
func launches(k facts.KernelID) motifs.Func {
	return func(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
		var w motif.Work
		var err error
		switch k {
		case KernelConvFwd:
			w, err = convFwd(s)
		case KernelConvUpdate:
			w, err = convUpdate(s)
		case KernelCumsum:
			w, err = cumsum(inst, s)
		case KernelChunkState:
			w, err = chunkState(inst, s)
		case KernelStatePass:
			w, err = statePass(inst, s)
		case KernelBmm:
			w, err = bmm(inst, s)
		case KernelChunkScan:
			w, err = chunkScan(inst, s)
		case KernelStateVarlen:
			w, err = stateVarlen(inst, s)
		case KernelSSU:
			w, err = ssu(inst, s)
		case KernelStateScatter, KernelConvScatter:
			el := int64(f32)
			if k == KernelConvScatter {
				el = bf16
			}
			if s.Groups == 1 {
				return indexed(s, el, env, dst)
			}
			w, err = scatter(s, el)
		case KernelGatedNorm:
			sms := int64(1)
			if env != nil && env.SMs > 0 {
				sms = int64(env.SMs)
			}
			w, err = gatedNorm(s, sms)
		default:
			return dst, fmt.Errorf("mamba2: no kernel %d", k)
		}
		if err != nil {
			return dst, err
		}
		w.Graph = motifs.Graph(&s)
		return append(dst, w), nil
	}
}

func init() {
	for k := KernelConvFwd; k <= lastKernel; k++ {
		motifs.Register(k, launches(k))
	}
}
