// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports round 3's DeepSeek-V4 launches (step/recipes/_arch_deepseek_v4.py and breadth/lower_sparse.py at
// 88021c79a; code analysis of vllm@v0.25.1, FlashMLA@a6ec2ba7, DeepGEMM@a6b593d2, tilelang 0.1.9): the
// hyper-connection (mHC) TileLang kernels and DeepGEMM's tf32 prenorm GEMM, the KV compressor's
// compress/store, the sparse indexer's DeepGEMM logits and top-k kernels, FlashMLA's SM90 sparse
// decode (with its combine) and prefill, the per-step metadata kernels and DeepGEMM's fp8 batched
// einsum. Each motif states the round-3 function it ports; the work counts are round 3's.

// Package csa is the compressed-sparse-attention and hyper-connection motif family (KernelIDs 70-89).
// Counts only, no θ, no time. A motif reads context-derived non-integer quantities (means over a
// request's query positions, fractional ratio-boundary counts) as float64 bits in an int64 Shape
// field (Bits/Float), so a Shape stays comparable and exact.
package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The family's kernels.
const (
	KernelHCPrenorm      facts.KernelID = 70 // DeepGEMM sm90 tf32_hc_prenorm_gemm (split-K)
	KernelMHCFused       facts.KernelID = 71 // mhc_fused_tilelang (post-mapping + prenorm FMA GEMM, T <= 16)
	KernelMHCPost        facts.KernelID = 72 // mhc_post_tilelang (grid T)
	KernelMHCBigFuse     facts.KernelID = 73 // mhc_pre_big_fuse[_with_norm] (sinkhorn, grid T)
	KernelMHCPostFinal   facts.KernelID = 74 // the final mhc_post of the step
	KernelHCHead         facts.KernelID = 75 // hc_head fuse (two-pass, grid T)
	KernelCompressStore  facts.KernelID = 76 // compressor compress -> norm -> RoPE -> quant -> store
	KernelIndexerQ       facts.KernelID = 77 // fused_indexer_q_rope_quant (grid T x heads)
	KernelMQARagged      facts.KernelID = 78 // DeepGEMM sm90_fp8_mqa_logits (prefill rows)
	KernelMQAPaged       facts.KernelID = 79 // DeepGEMM sm90_fp8_paged_mqa_logits (decode rows)
	KernelTopKPerRow     facts.KernelID = 80 // per-row histogram top-k (top_k_per_row_prefill, persistent_topk)
	KernelTopKCoop       facts.KernelID = 81 // cooperative_topk (cluster of CTAs per row)
	KernelConvertIndex   facts.KernelID = 82 // Triton request-local -> global index remap
	KernelFMLADecode     facts.KernelID = 83 // FlashMLA SM90 sparse fp8 decode + combine
	KernelFMLAPrefill    facts.KernelID = 84 // FlashMLA SM90 sparse prefill, once per request chunk
	KernelChunkStream    facts.KernelID = 85 // a per-chunk memory-bound launch (lower_sparse ew)
	KernelPagedMQASched  facts.KernelID = 86 // DeepGEMM paged-MQA schedule metadata (one CTA)
	KernelFMLAPlanner    facts.KernelID = 87 // FlashMLA get_mla_metadata tile planner (one CTA)
	KernelPrefillMeta    facts.KernelID = 88 // prefill attention metadata (one CTA)
	KernelFP8BatchedGEMM facts.KernelID = 89 // DeepGEMM sm90_fp8_bmm (fp8 einsum), lower_sparse gemm
)

// Bits stores x in an int64 Shape field; Float reads it back.
func Bits(x float64) int64 { return int64(math.Float64bits(x)) }

// Float is the float64 an int64 Shape field holds (Bits).
func Float(v int64) float64 { return math.Float64frombits(uint64(v)) }

// Flags of the family (bits 8-15; bits 24-31 are the engine's kernel tag, never read here).
const (
	// FlagNormFused: the big-fuse kernel applies the next sub-block's RMSNorm (V25 with_norm).
	FlagNormFused uint32 = 1 << (8 + iota)
	// FlagAfterFused: the big fuse follows mhc_fused_tilelang (its fixed split count), not the
	// DeepGEMM prenorm GEMM (whose split count it reads).
	FlagAfterFused
	_ // motifs.FlagWindowed, by which a rule tells an attention over a window from a kernel's name
	// FlagFP4Keys: the indexer's cached keys hold 4-bit values (MQARagged, MQAPaged).
	FlagFP4Keys
	// FlagTriton: the compressor and the prefill's cache gather are Triton kernels (vLLM up to v0.21), not CuTe DSL ones
	// (CompressStore, ChunkStream; csa/triton.go).
	FlagTriton
	// FlagSplitKeys: DeepGEMM's later Blackwell kernel scores the paged rows (MQAPaged, splitKeys).
	FlagSplitKeys
	// FlagPairedRows: the paged logits kernel scores a request's rows together, two at a time or, in the later kernel, as many
	// as fill a tile (MQAPaged).
	FlagPairedRows
)

// Launch geometry, as round 3 states it from the kernels' sources (counts and integers).
const (
	prenormBlockM, prenormBlockK, prenormAlignN = 64, 64, 16 // sm90_tf32_hc_prenorm_gemm.hpp:71-110
	fusedSplits                                 = 4          // hidden 7168 > 4096 (mhc_fused_tilelang)
	mqaBlockQH, mqaBlockKV                      = 128, 256   // smxx_fp8_mqa_logits.hpp:93-98; paged split_kv 256
	splitKV, splitTile                          = 384, 128   // sm100_mqa_logits.hpp kMQALogitsSplitKV; a tile's (row, head) pairs, and its keys
	splitStages, splitStagesFP4                 = 3, 8       // MQALogitsConfig num_kv_stages
	splitRowOps, splitOps                       = 6, 12      // a score's ops beside a cast and a product for each two heads (sum, scale, address, store); a split's waits, a thread
	topkBins, topkBits                          = 2048, 11   // per-row histogram top-k (sampler.cu:330-545)
	coopSmem                                    = 4096       // cooperative_topk per-CTA merge work
	fmlaBlock                                   = 64         // FlashMLA B_H / TOPK_BLOCK_SIZE
	fmlaDV                                      = 512        // FlashMLA value head dim (D_V)
	fmlaDecodeCC                                = 14         // per-score CUDA-core ops (splitkv_mla.cuh:32-85,380-396)
	fmlaPrefillCC                               = 13         // per-score CUDA-core ops (phase1.cuh:244-430)
	fmlaPrefillChain                            = 2          // named-barrier handoffs per pair of blocks
	fmlaDeqNum, fmlaDeqDen                      = 5, 2       // fp8 -> bf16 ops per KV element (dequant.h)
	fmlaRope                                    = 64         // rope dims carried in bf16 (dqk - 64 dequantised)
	combineHeads                                = 8          // FlashMLA combine: heads per CTA
	streamElems                                 = 2048       // 256 threads x 8 elements per CTA
	streamOps                                   = 4          // lower_sparse ew's default ops per element
	gemmTileN, gemmTileMSmall, gemmTileMLarge   = 128, 64, 128
	scaleBlock                                  = 128 // block-fp8 scale granularity
)

// indexKeys is an indexer's key record in bytes, its payload and an fp32 scale, and the fp8 tensor operations one of its
// multiplications counts, in halves: a 4-bit product runs at twice the fp8 rate.
func indexKeys(hd int64, flags uint32) (record, halves int64) {
	if flags&FlagFP4Keys != 0 {
		return hd/2 + 4, 1
	}
	return hd + 4, 2
}

func cdiv(a, b int64) int64 { return (a + b - 1) / b }

// ratio is x·num/den: a count times an integer ratio, with no float constant (P1).
func ratio(x float64, num, den int64) float64 { return x * float64(num) / float64(den) }

// PrenormSplits is the tf32 prenorm GEMM's split-K count: max(1, min(sms / ceil(T/64), K/64/4))
// (sm90_tf32_hc_prenorm_gemm.hpp:71-110; mhc/tilelang_kernels.py:28-40).
func PrenormSplits(t, k int64, sms int) int64 {
	mt := max(1, cdiv(t, prenormBlockM))
	return max(1, min(int64(sms)/mt, k/prenormBlockK/4))
}

// HCPrenorm (_hc_prenorm_gemm). Shape: M tokens, N the mix width ((2+hc)·hc), K hc·hidden; FlagGraph.
func HCPrenorm(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, n, k := s.M, s.N, s.K
	if t <= 0 || n <= 0 || k <= 0 {
		return dst, fmt.Errorf("hc prenorm gemm: tokens %d, width %d, depth %d", t, n, k)
	}
	mt := max(1, cdiv(t, prenormBlockM))
	ns := PrenormSplits(t, k, env.SMs)
	bn := cdiv(n, prenormAlignN) * prenormAlignN
	units := mt * ns
	w := motif.NewWork()
	w.Grid, w.Units = float64(units), float64(units)
	w.TCTF32 = float64(2*prenormBlockM*bn*k) / float64(ns)
	w.CC = float64(prenormBlockM*k*2) / float64(ns)
	out := ns * t * (n + 1) * 4
	w.HBM = float64(t*k*2 + n*k*4 + out)
	w.L2 = float64(units*(prenormBlockM*k*2+bn*k*4))/float64(ns) + float64(out)
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// hc is a mHC problem's geometry: tokens, hidden, hc multiplier; the mix width and the GEMM depth.
func hc(s *motif.Shape, what string) (t, h, m, n, k int64, err error) {
	t, h, m = s.M, s.N, s.K
	if t <= 0 || h <= 0 || m <= 0 {
		return 0, 0, 0, 0, 0, fmt.Errorf("%s: tokens %d, hidden %d, hc %d", what, t, h, m)
	}
	return t, h, m, (2 + m) * m, m * h, nil
}

// MHCFused (_mhc_post_pre, T <= 16: mhc_fused_tilelang). Shape: M tokens, N hidden, K hc; FlagGraph.
func MHCFused(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, h, m, n, k, err := hc(&s, "mhc fused")
	if err != nil {
		return dst, err
	}
	tile := int64(3)
	if t < 8 {
		tile = 2
	}
	grid := t * (n / tile) * fusedSplits
	w := motif.NewWork()
	w.Grid, w.Units = float64(grid), float64(grid)
	w.Occ = 4
	w.CC = ratio(float64(h*m*(m+1)*2+tile*m*h*2), 1, fusedSplits)
	w.HBM = float64(t*(2*m*h*2+h*2) + n*k*4 + fusedSplits*t*(n+1)*4)
	w.L2 = ratio(float64(grid*(tile*m*h*4+m*h*2+h*2)), 1, fusedSplits)
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// MHCPost (_mhc_post_pre, T > 16: mhc_post_tilelang, grid T, 128 threads). Shape as MHCFused.
func MHCPost(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, h, m, _, _, err := hc(&s, "mhc post")
	if err != nil {
		return dst, err
	}
	w := motif.NewWork()
	w.Grid, w.Units = float64(t), float64(t)
	w.Occ = 8
	w.CC = float64(m * h * (m + 1) * 2)
	w.HBM = float64(t * (2*m*h*2 + h*2 + m*(m+1)*4))
	w.L2 = w.HBM
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// SinkhornChain is what one sinkhorn round waits for, in barrier rounds (t_chain's unit). A round stays inside one warp and has
// no block-wide barrier: two reductions of four values, by warp shuffles, and two divisions (vLLM mhc/tilelang_kernels.py,
// mhc_pre_big_fuse_tilelang), some 200 cycles, about one barrier round. Round 3's hand count was 4; the check against its
// frozen prices restores it.
var SinkhornChain int64 = 1

// MHCBigFuse (_mhc_post_pre big_fuse: grid T, 96 threads, `Batch` sinkhorn rounds on the hc x hc
// mix). Shape: M tokens, N hidden, K hc, Batch the sinkhorn iterations; FlagNormFused,
// FlagAfterFused, FlagGraph. It reads the partial mixes of the splits before it.
func MHCBigFuse(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, h, m, n, k, err := hc(&s, "mhc big fuse")
	if err != nil {
		return dst, err
	}
	it := s.Batch
	ns := int64(fusedSplits)
	if s.Flags&FlagAfterFused == 0 {
		ns = PrenormSplits(t, k, env.SMs)
	}
	cc := m*h*2 + it*m*m*8
	if s.Flags&FlagNormFused != 0 {
		cc += h * 4
	}
	w := motif.NewWork()
	w.Grid, w.Units = float64(t), float64(t)
	w.Occ = 16
	w.CC = float64(cc)
	w.SFU = float64(it * m * m)
	w.UChain = float64(it * SinkhornChain)
	w.HBM = float64(t * (m*h*2 + h*2 + ns*(n+1)*4 + n*4))
	w.L2 = w.HBM
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// MHCPostFinal (step_hc_stream_and_head: the final mhc_post, grid T). Shape as MHCFused.
func MHCPostFinal(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, h, m, _, _, err := hc(&s, "mhc post final")
	if err != nil {
		return dst, err
	}
	w := motif.NewWork()
	w.Grid, w.Units = float64(t), float64(t)
	w.Occ = 8
	w.CC = float64(m * h * (m + 1) * 2)
	w.HBM = float64(t * (2*m*h*2 + h*2))
	w.L2 = w.HBM
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// HCHead (step_hc_stream_and_head: hc_head_fuse_tilelang, two-pass, grid T). Shape as MHCFused.
func HCHead(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, h, m, _, _, err := hc(&s, "hc head")
	if err != nil {
		return dst, err
	}
	w := motif.NewWork()
	w.Grid, w.Units = float64(t), float64(t)
	w.Occ = 8
	w.CC = float64(m*h*4 + m*m*h*2)
	w.HBM = float64(t*(m*h*2+h*2) + m*m*h*4)
	w.L2 = w.HBM
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// CompressStore (compressor's compress_norm_rope_store: grid T, only ratio-boundary tokens emit a
// record). Shape: M tokens, N head dim, K bytes per emitted record, Batch the records emitted times
// the ratio (exact: decode tokens emit 1/ratio each), Groups the ratio; FlagGraph. The per-record
// work is coff·ratio·head·8 (coff 2 at ratio 4, the overlapped window: compressor.py:271-390).
func CompressStore(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, hd, rec, r := max(s.M, 1), s.N, s.K, s.Groups
	if hd <= 0 || r <= 0 || s.Batch < 0 {
		return dst, fmt.Errorf("compress store: head %d, ratio %d, emitted %d", hd, r, s.Batch)
	}
	coff := int64(1)
	if r == 4 {
		coff = 2
	}
	emit := float64(s.Batch) / float64(r)
	if s.Flags&FlagTriton != 0 {
		return tritonCompress(&s, coff, emit, env, dst)
	}
	w := motif.NewWork()
	w.Grid, w.Units = float64(t), float64(t)
	w.Occ = 8
	w.CC = emit / float64(t) * float64(coff*r*hd*8)
	w.SFU = emit / float64(t) * float64(hd)
	w.HBM = emit*float64(rec) + float64(t*16)
	w.L2 = w.HBM
	w.Dep = 1
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// IndexerQ (fused_indexer_q_rope_quant: grid T x heads). Shape: M tokens, N heads, K head dim.
func IndexerQ(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, nh, hd := s.M, s.N, s.K
	if t <= 0 || nh <= 0 || hd <= 0 {
		return dst, fmt.Errorf("indexer q: tokens %d, heads %d, head dim %d", t, nh, hd)
	}
	w := motif.NewWork()
	w.Grid, w.Units = float64(t*nh), float64(t*nh)
	w.Occ = 8
	w.CC = float64(hd * 6)
	w.HBM = float64(t*nh*hd*3 + t*nh*8)
	w.L2 = w.HBM
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// MQARagged (lower_sparse.mqa_logits_ragged). Shape: M query rows, N heads, K head dim, Batch the
// mean key range a query scans (float bits), Groups the unique key tokens (float bits); FlagGraph.
func MQARagged(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	mq, nh, hd := max(s.M, 1), s.N, s.K
	if nh <= 0 || hd <= 0 || mqaBlockQH%nh != 0 {
		return dst, fmt.Errorf("mqa logits: heads %d, head dim %d", nh, hd)
	}
	rq, kvu := Float(s.Batch), Float(s.Groups) // pairs / Mq; out elements = pairs
	bq := mqaBlockQH / nh
	units := max(cdiv(mq, bq), 1)
	record, halves := indexKeys(hd, s.Flags)
	kvReads := float64(units) * rq * float64(record)
	uk := math.Min(kvReads, kvu*float64(record))
	hbm := float64(mq*nh*(hd+5)) + rq*float64(mq*4) + uk
	w := motif.NewWork()
	w.Grid, w.Units = float64(min(units, int64(env.SMs))), float64(units)
	w.TCFP8 = rq * float64(halves*nh*hd*bq)
	w.CC = rq * float64(4*nh*bq)
	w.HBM = hbm
	w.L2 = math.Max(kvReads+hbm-uk, hbm)
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// MQAPaged (lower_sparse.mqa_logits_paged). Shape: M decode rows, N heads, K head dim,
// Batch each row's context in compressed tokens, Groups the requests the rows belong to where a request
// verifies more than one (0: one row a request); FlagGraph, FlagPairedRows. A verify's rows walk the
// request's keys one row at a time (DeepGEMM on Hopper, which the engine hands flattened rows), or two at a
// time in one task, an odd last row padded to a pair (DeepGEMM's Blackwell kernel for next_n > 1,
// csrc/jit_kernels/impls/sm100_fp8_paged_mqa_logits.cuh). Either way the keys of one request are in GPU
// memory once. One launch unit per resident CTA walking
// balanced task ranges (persistent_per_cta), 4 math warpgroups.
func MQAPaged(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	b, nh, hd, ctx := s.M, s.N, s.K, s.Batch
	if b <= 0 || nh <= 0 || hd <= 0 || ctx < 0 {
		return dst, fmt.Errorf("paged mqa logits: rows %d, heads %d, head dim %d, context %d", b, nh, hd, ctx)
	}
	if s.Flags&FlagSplitKeys != 0 {
		return append(dst, splitKeys(s, int64(env.SMs))), nil
	}
	sms := int64(env.SMs)
	reqs, tasks, wide := b, b, int64(1) // tasks per block of keys, rows a task multiplies
	if s.Groups > 0 {
		reqs = s.Groups
		if s.Flags&FlagPairedRows != 0 {
			tasks, wide = reqs*cdiv(cdiv(b, reqs), 2), 2
		}
	}
	blocks := max(cdiv(ctx, mqaBlockKV), 1)
	nt := tasks * blocks
	units := min(nt, sms)
	per := float64(nt) / float64(units)
	skew := 1.0
	if nt > sms {
		skew = float64(cdiv(nt, sms)) / per
	}
	record, halves := indexKeys(hd, s.Flags)
	kvTask := mqaBlockKV * record
	scores := b * blocks * mqaBlockKV * 4 // the logits stored, one per row and key
	l2 := nt*kvTask + b*nh*(hd+4) + scores
	hbm := min(nt*kvTask, reqs*ctx*record) + scores + b*nh*(hd+4)
	w := motif.NewWork()
	w.Grid, w.Units = float64(units), float64(units)
	w.TCFP8 = per * float64(halves*wide*nh*hd*mqaBlockKV)
	w.CC = per * float64(mqaBlockKV*wide*nh*3+4*128*12)
	w.ILP = 4
	w.UChain = ratio(per, 3, 1)
	w.Skew = skew
	w.HBM = float64(hbm)
	w.L2 = float64(max(l2, hbm))
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// splitKeys is MQAPaged on DeepGEMM's later Blackwell kernel (csrc/jit_kernels/impls/sm100_mqa_logits.hpp and
// deep_gemm/include/deep_gemm/impls/sm100_mqa_logits.cuh, sgl-deep-gemm 0.1.4 and DeepGEMM e21c821f): one program an SM, which
// takes an even share of the splits of keys. A split is read once for a block of as many rows of its request as fill a tile
// (FlagPairedRows; without it the engine hands over each row as a request),
// and one warpgroup scores each of its tiles of keys. A dedicated warp loads the splits ahead, as many as there are stages,
// so the math never waits for a page's address.
func splitKeys(s motif.Shape, sms int64) motif.Work {
	rows, nh, hd := s.M, s.N, s.K
	reqs := rows // that hold keys of their own
	if s.Groups > 0 {
		reqs = s.Groups
	}
	tasks, blocks := rows, int64(1) // walks over a request's keys, and the blocks of rows one walk scores
	if s.Flags&FlagPairedRows != 0 {
		tasks, blocks = reqs, cdiv(cdiv(rows, reqs), max(splitTile/nh, 1))
	}
	each := max(cdiv(s.Batch, splitKV), 1)
	splits := tasks * each
	units := min(splits, sms)
	per := float64(splits) / float64(units)
	record, halves := indexKeys(hd, s.Flags)
	stages := int64(splitStages)
	if s.Flags&FlagFP4Keys != 0 {
		stages = splitStagesFP4
	}
	scores := rows * each * splitKV * 4
	queries := rows * nh * (hd + 4)
	w := motif.NewWork()
	w.Grid, w.Units = float64(units), float64(units)
	w.TCFP8 = per * float64(blocks*halves*splitTile*hd*splitKV)
	w.CC = per * splitKV * (float64(rows*(nh+splitRowOps))/float64(tasks) + float64(blocks*splitOps))
	w.ILP = 4
	w.UChain = ratio(per*float64(blocks), 1, stages)
	w.Skew = float64(cdiv(splits, units)) / per
	w.HBM = float64(reqs*each*splitKV*record + scores + queries)
	w.L2 = float64(splits*blocks*splitKV*record + scores + queries)
	w.Graph = motifs.Graph(&s)
	return w
}

// TopKPerRow (lower_sparse.topk_per_row, one histogram step). Shape: M rows, N top-k, Batch each
// row's length (float bits); FlagGraph. A row no longer than top-k only writes its indices.
func TopKPerRow(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	rows, k := max(s.M, 1), s.N
	l := math.Max(Float(s.Batch), 1)
	if k <= 0 {
		return dst, fmt.Errorf("top-k per row: top-k %d", k)
	}
	fr := float64(rows)
	w := motif.NewWork()
	w.Grid, w.Units = fr, fr
	w.Occ = 4
	if l <= float64(k) {
		w.CC = float64(k)
		w.HBM = float64(rows * k * 4)
		w.L2 = w.HBM
		w.Dep = 1
	} else {
		w.CC = ratio(l, 6, 1) + ratio(1, topkBins*topkBits*4, 1)
		w.HBM = ratio(fr*l, 4, 1) + float64(rows*k*4)
		w.L2 = w.HBM + ratio(fr*l, 4, 1)
		w.Dep = 3
	}
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// TopKCoop (lower_sparse.topk_cooperative). Shape: M rows, N top-k, K each row's length, Batch the
// CTAs per row's cluster; FlagGraph.
func TopKCoop(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	rows, k, l, cs := max(s.M, 1), s.N, max(s.K, 1), s.Batch
	if k <= 0 || cs <= 0 {
		return dst, fmt.Errorf("cooperative top-k: top-k %d, cluster %d", k, cs)
	}
	w := motif.NewWork()
	w.Grid, w.Units = float64(rows*cs), float64(rows*cs)
	w.CC = float64(l*6)/float64(cs) + ratio(1, coopSmem*4, 1)
	w.HBM = float64(rows*l*4 + rows*k*4)
	w.L2 = w.HBM
	w.Dep = 4
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// ConvertIndex (lower_sparse.convert_index: grid T x topk/128). Shape: M rows, N top-k; FlagGraph.
func ConvertIndex(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, k := s.M, s.N
	if t <= 0 || k <= 0 {
		return dst, fmt.Errorf("convert index: rows %d, top-k %d", t, k)
	}
	g := t * cdiv(k, 128)
	w := motif.NewWork()
	w.Grid, w.Units = float64(g), float64(g)
	w.Occ = 8
	w.CC = 128 * 8
	w.HBM = float64(t*k*4*3 + t*8)
	w.L2 = w.HBM
	w.Dep = 1
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// fmlaFixedBlocks is FlashMLA's fixed work of one split, in blocks of 64 top-k tokens: the SM90
// sparse decode's DecodeImplMeta.fixed_overhead_num_blocks (Decode_Sm90_Impl::get_meta,
// csrc/api/sparse_decode.cpp:167-173 at vllm-project/FlashMLA b18ed744, the pin's
// cmake/external_projects/flashmla.cmake). The tile scheduler charges it to every split it cuts
// (get_mla_metadata_kernel, smxx/decode/get_decoding_sched_meta/get_decoding_sched_meta.cu): a
// split's prologue, Q load, per-request index and length loads, and its output and LSE store.
const fmlaFixedBlocks = 5

// fmlaPartition is get_mla_metadata_kernel's greedy partition of b requests of nb blocks each over
// parts SM partitions, each request and split charged fixed blocks: the partitions that receive
// work, the largest load of one partition (its blocks plus fixed blocks per split it runs), the
// splits in all and the requests split across partitions, and the most splits of one request.
func fmlaPartition(b, nb, parts, fixed int64) (working, load, splits, splitReqs, maxSplits int64) {
	payload := cdiv(b*(nb+fixed), parts) + fixed
	req, blk, nsplit := int64(0), int64(0), int64(0)
	for i := int64(0); i < parts && req < b; i++ {
		rem, segs, blocks := payload, int64(0), int64(0)
		for req < b {
			left := nb - blk
			if rem >= left+fixed { // the rest of the request
				rem -= left + fixed
				segs++
				blocks += left
				if nsplit+1 > 1 {
					splitReqs++
				}
				maxSplits = max(maxSplits, nsplit+1)
				req, blk, nsplit = req+1, 0, 0
				continue
			}
			if rem-fixed > 0 { // part of it
				blk += rem - fixed
				blocks += rem - fixed
				segs++
				nsplit++
			}
			break
		}
		if blocks > 0 {
			working++
			splits += segs
			load = max(load, blocks+fixed*segs)
		}
	}
	return working, load, splits, splitReqs, maxSplits
}

// FMLADecode (lower_sparse.fmla_sparse_decode, s_q 1) and its combine. Shape: M decode rows, N the
// top-k tokens each row attends (window and compressed, each rounded up to 64), K the qk head dim,
// Groups the padded heads (64 or 128), Batch the cache bytes per token; Load.Context is not read:
// the unique KV tokens ride in Coll.Bytes (a count). FlagGraph.
//
// The kernel is persistent over num_sm_parts partitions (SMs / head blocks); the tile scheduler
// gives each partition a run of blocks, cutting requests into splits (fmlaPartition). A CTA runs
// its partition's blocks one after another, so the kernel lasts as its most loaded partition: its
// blocks and, per split, the fixed work the scheduler charges (fmlaFixedBlocks), each priced as a
// block's work. The combine reads the splits of the requests that were split; a request in one
// split is written by the decode kernel, and its combine CTAs return after reading the split count.
func FMLADecode(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	b, kt, dqk, hp, bpt, kvu := s.M, s.N, s.K, s.Groups, s.Batch, s.Coll.Bytes
	if b <= 0 || kt <= 0 || dqk <= fmlaRope || (hp != 64 && hp != 128) || bpt <= 0 {
		return dst, fmt.Errorf("flashmla sparse decode: rows %d, top-k %d, head dim %d, heads %d, bytes %d", b, kt, dqk, hp, bpt)
	}
	hb := hp / fmlaBlock
	nblk := max(cdiv(kt, fmlaBlock), 1)
	parts := max(int64(env.SMs)/hb, 1)
	working, load, splits, splitReqs, maxSplits := fmlaPartition(b, nblk, parts, fmlaFixedBlocks)
	gath := b * hb * nblk * fmlaBlock * bpt
	hbm := min(gath, kvu*bpt) + b*hp*(dqk*2+fmlaDV*2)
	w := motif.NewWork()
	w.Grid, w.Units = float64(hb*working), float64(hb*working)
	ld := float64(load) // block works on the critical CTA
	w.TCBF16 = ld * float64(2*fmlaBlock*fmlaBlock*(dqk+fmlaDV))
	w.CC = ld * float64(fmlaBlock*fmlaBlock*fmlaDecodeCC*fmlaDeqDen*hb+fmlaDeqNum*fmlaBlock*(dqk-fmlaRope)) / float64(fmlaDeqDen*hb)
	w.SFU = ratio(ld, fmlaBlock*fmlaBlock, 1)
	w.ILP = float64(dqk+fmlaDV) / float64(dqk+fmlaDV/2)
	w.UChain = ld
	w.HBM = float64(hbm + splits*hp*fmlaDV*4)
	w.L2 = float64(max(gath, hbm))
	w.Graph = motifs.Graph(&s)
	dst = append(dst, w)
	// combine: one CTA per request and 8 heads; the split requests' CTAs merge their splits.
	c := motif.NewWork()
	cg := b * cdiv(hp, combineHeads)
	c.Grid, c.Units = float64(cg), float64(cg)
	c.Occ = 8
	c.Dep = 1 // the split count
	if splitReqs > 0 {
		spr := math.Max(float64(maxSplits), 1)
		c.HBM = float64((splits-(b-splitReqs))*hp*fmlaDV*4 + splitReqs*hp*fmlaDV*2)
		c.CC = ratio(spr, combineHeads*fmlaDV*2, 1)
		c.SFU = ratio(spr, combineHeads, 1)
		c.UGdep = spr + 1
	}
	c.L2 = c.HBM
	c.Graph = motifs.Graph(&s)
	return append(dst, c), nil
}

// FMLAPrefill (lower_sparse.fmla_sparse_prefill with topk_length), once per request chunk. Shape:
// M chunks, N the step's prefill tokens, K the qk head dim, Groups the heads, Batch the padded top-k
// (float bits, a multiple of 64), Coll.Bytes the valid top-k (float bits); FlagGraph.
func FMLAPrefill(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	nch, tok, dqk, hq := s.M, s.N, s.K, s.Groups
	k, vk := Float(s.Batch), Float(s.Coll.Bytes)
	if nch <= 0 || tok <= 0 || dqk <= 0 || hq <= 0 {
		return dst, fmt.Errorf("flashmla sparse prefill: chunks %d, tokens %d, head dim %d, heads %d", nch, tok, dqk, hq)
	}
	t := float64(tok) / float64(nch)
	hb := max(cdiv(hq, fmlaBlock), 1)
	gath := t * float64(hb) * vk * float64(dqk*2)
	hbm := math.Min(gath, t*vk*float64(dqk*2)) + t*float64(hb*fmlaBlock*(dqk*2+fmlaDV*2+8))
	w := motif.NewWork()
	w.Grid, w.Units = t*float64(hb), t*float64(hb)
	w.TCBF16 = k * float64(2*fmlaBlock*(dqk+fmlaDV))
	w.SFU = ratio(k, fmlaBlock, 1)
	w.CC = ratio(k, fmlaBlock*fmlaPrefillCC, 1)
	w.UChain = ratio(k, fmlaPrefillChain, fmlaBlock)
	w.HBM = hbm
	w.L2 = math.Max(gath, hbm) + hbm
	w.Graph = motifs.Graph(&s)
	for range nch {
		dst = append(dst, w)
	}
	return dst, nil
}

// ChunkStream (lower_sparse.ew), once per request chunk. Shape: M chunks, N the bytes all chunks
// move (float bits), K the element bytes; FlagGraph. 256 threads x 8 elements per CTA, 4 ops per
// element, 8 CTAs per SM.
func ChunkStream(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	nch, eb := s.M, s.K
	if nch <= 0 || eb <= 0 {
		return dst, fmt.Errorf("chunk stream: chunks %d, element bytes %d", nch, eb)
	}
	nb := math.Max(Float(s.N)/float64(nch), 1)
	if s.Flags&FlagTriton != 0 {
		return tritonGather(&s, nb, env, dst)
	}
	w := motif.NewWork()
	g := math.Max(math.Ceil(ratio(nb, 1, eb*streamElems)), 1)
	w.Grid, w.Units = g, g
	w.Occ = 8
	w.CC = streamElems * streamOps
	w.HBM, w.L2 = nb, nb
	w.Graph = motifs.Graph(&s)
	for range nch {
		dst = append(dst, w)
	}
	return dst, nil
}

// one is a single-CTA metadata kernel: cc and bytes as stated, dep dependent round trips.
func one(s *motif.Shape, cc, bytes, dep int64, dst []motif.Work) []motif.Work {
	w := motif.NewWork()
	w.CC, w.HBM, w.L2, w.Dep = float64(cc), float64(bytes), float64(bytes), float64(dep)
	w.Graph = motifs.Graph(s)
	return append(dst, w)
}

// PagedMQASched (get_paged_mqa_logits_metadata; one CTA). Shape: M decode rows; FlagGraph.
func PagedMQASched(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	return one(&s, s.M*20+1000, s.M*8+int64(env.SMs)*8, 3, dst), nil
}

// FMLAPlanner (FlashMLA get_mla_metadata_kernel, smxx/decode/get_decoding_sched_meta/get_decoding_sched_meta.cu; one CTA). One thread cuts
// the rows into a partition an SM, one partition after another, so the launch takes the clocks of that loop and no unit shares them.
// Shape: M decode rows; FlagGraph.
func FMLAPlanner(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	p := plannerClocks[0]
	if major, ok := env.Chip.CapabilityMajor(); ok && major == 10 {
		p = plannerClocks[1]
	}
	w := motif.NewWork()
	w.Grid, w.Units = 1, 1
	w.Clocks = float64(int64(env.SMs)*p.partition + s.M*p.row)
	w.HBM = float64(s.M*16 + int64(env.SMs)*32)
	w.L2, w.Dep, w.Graph = w.HBM, 3, motifs.Graph(&s)
	return append(dst, w), nil
}

// plannerClocks is the loop's clocks for a partition and for a row that ends in it, on compute capability 9.0 and 10.0: the stall counts
// of the compiled loop (vLLM 0.25.0's _flashmla_C.abi3.so), a read of shared memory ready 19 clocks after its issue (Jia et al. 2018).
var plannerClocks = [2]struct{ partition, row int64 }{{419, 73}, {436, 78}}

// PrefillMeta (the prefill attention metadata; one CTA). Shape: M prefill requests; FlagGraph.
func PrefillMeta(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	return one(&s, s.M*50+500, s.M*64, 2, dst), nil
}

// FP8BatchedGEMM (lower_sparse.gemm, fp8: persistent, no split-K). Shape: M rows, N, K, Batch the
// batch (groups); FlagGraph. Tile 64x128 for M <= 64 else 128x128.
func FP8BatchedGEMM(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, b := s.M, s.N, s.K, max(s.Batch, 1)
	if m <= 0 || n <= 0 || k <= 0 {
		return dst, fmt.Errorf("fp8 batched gemm: %d x %d x %d", m, n, k)
	}
	bm := int64(gemmTileMLarge)
	if m <= 64 {
		bm = gemmTileMSmall
	}
	tiles := b * cdiv(m, bm) * cdiv(n, gemmTileN)
	w := motif.NewWork()
	w.Grid, w.Units = float64(min(tiles, int64(env.SMs))), float64(tiles)
	w.TCFP8 = float64(2 * bm * gemmTileN * k)
	w.CC = ratio(float64(2*bm*gemmTileN*k), 1, scaleBlock)
	hbm := float64(b*(m*k+n*k+m*n*2)) + ratio(float64(b*n*k*4), 1, scaleBlock*scaleBlock) + ratio(float64(m*k*4), 1, scaleBlock)
	w.HBM = hbm
	w.L2 = math.Max(float64(tiles*(bm+gemmTileN)*k+b*m*n*2), hbm)
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

func init() {
	for id, fn := range map[facts.KernelID]motifs.Func{
		KernelHCPrenorm: HCPrenorm, KernelMHCFused: MHCFused, KernelMHCPost: MHCPost, KernelMHCBigFuse: MHCBigFuse,
		KernelMHCPostFinal: MHCPostFinal, KernelHCHead: HCHead, KernelCompressStore: CompressStore,
		KernelIndexerQ: IndexerQ, KernelMQARagged: MQARagged, KernelMQAPaged: MQAPaged, KernelTopKPerRow: TopKPerRow,
		KernelTopKCoop: TopKCoop, KernelConvertIndex: ConvertIndex, KernelFMLADecode: FMLADecode,
		KernelFMLAPrefill: FMLAPrefill, KernelChunkStream: ChunkStream, KernelPagedMQASched: PagedMQASched,
		KernelFMLAPlanner: FMLAPlanner, KernelPrefillMeta: PrefillMeta, KernelFP8BatchedGEMM: FP8BatchedGEMM,
	} {
		motifs.Register(id, fn)
	}
}

// TagShift is where a problem names its kernel among the family's (bits 24-31 of Shape.Flags): a
// row running several of these kernels (the TileLang mHC row, DeepGEMM's, FlashMLA's) has its
// problems say which operation each is, and the engine's Layer 4 rule reads the tag.
const TagShift = 24

// tagStream marks a streaming elementwise problem (motifs.KernelStream) on a row of the family.
const tagStream = 0xff

// The tags of the kernels outside the family's first range of ids (dsa.go).
const (
	tagFastTopK = 0xfd
	tagTileLang = 0xfc
	// The block-sparse kernels (msa.go) take the six tags from here, and Triton's (msatriton.go) the eight from tagBlockTriton.
	tagBlockSparse = 0xe0
	tagBlockTriton = 0xe8
	tagTileLoop    = 0xd0
	tagTopKSampled = 0xd1
	tagPlannedMLA  = 0xd2
)

// Tag is the Shape.Flags bits naming kernel k (one of the family's, or motifs.KernelStream).
func Tag(k facts.KernelID) uint32 {
	switch k {
	case motifs.KernelStream:
		return tagStream << TagShift
	case KernelFastTopK:
		return tagFastTopK << TagShift
	case KernelTileLangSparse:
		return tagTileLang << TagShift
	case KernelTileLoop:
		return tagTileLoop << TagShift
	case KernelTopKSampled:
		return tagTopKSampled << TagShift
	case KernelPlannedMLA:
		return tagPlannedMLA << TagShift
	}
	if k >= KernelBlockScoreDecode && k <= KernelBlockAttend {
		return uint32(tagBlockSparse+k-KernelBlockScoreDecode) << TagShift
	}
	if k >= KernelTritonAttend && k <= KernelTritonTopKMerge {
		return uint32(tagBlockTriton+k-KernelTritonAttend) << TagShift
	}
	if k < KernelHCPrenorm || k > KernelFP8BatchedGEMM {
		panic(fmt.Sprintf("csa: kernel %d has no tag", k)) // else KernelOf reads back another kernel, or none
	}
	return uint32(k-KernelHCPrenorm+1) << TagShift
}

// KernelOf is the kernel a tagged problem's flags name, and whether they name one.
func KernelOf(flags uint32) (facts.KernelID, bool) {
	t := flags >> TagShift
	switch {
	case t == 0:
		return 0, false
	case t == tagStream:
		return motifs.KernelStream, true
	case t == tagFastTopK:
		return KernelFastTopK, true
	case t == tagTileLang:
		return KernelTileLangSparse, true
	case t == tagTileLoop:
		return KernelTileLoop, true
	case t == tagTopKSampled:
		return KernelTopKSampled, true
	case t == tagPlannedMLA:
		return KernelPlannedMLA, true
	case t >= tagBlockSparse && t <= uint32(tagBlockSparse+KernelBlockAttend-KernelBlockScoreDecode):
		return KernelBlockScoreDecode + facts.KernelID(t-tagBlockSparse), true
	case t >= tagBlockTriton && t <= uint32(tagBlockTriton+KernelTritonTopKMerge-KernelTritonAttend):
		return KernelTritonAttend + facts.KernelID(t-tagBlockTriton), true
	case t <= uint32(KernelFP8BatchedGEMM-KernelHCPrenorm+1):
		return KernelHCPrenorm + facts.KernelID(t) - 1, true
	}
	return 0, false
}
