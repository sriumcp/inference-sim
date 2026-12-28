// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports round 3's fp32-weight MoE gate launches (step/recipes/vllm-0.35.0.py _router_fp32w :541-556,
// which prices the bf16x3 kernel through breadth/lower_sparse.py gemm :208-239, 88021c79a). Kernel
// sources at vLLM 3b3ffc97: csrc/fp32_router_gemm.cu:78-229 (one CTA per kEPB experts) and
// vllm/model_executor/layers/fused_moe/router/bf16x3_router_gemm_sm90.py (CuTe DSL wgmma, three
// bf16 MMAs per fp32 product, split-K over a cluster).

// Package gate is the fp32-weight gate GEMM motif family (KernelIDs 63-65 and 162). Counts only, no θ.
package gate

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/exceptions"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The family's kernels.
const (
	// KernelFP32Router is fp32_router_gemm: fp32 weights, bf16 tokens, fp32 logits. Over bf16 weights (Shape.In) it is
	// dsv3_router_gemm (csrc/moe/dsv3_router_gemm_float_out.cu), the same launch, whose threads convert both operands.
	KernelFP32Router facts.KernelID = 63
	// KernelBF16x3 is the sm90 bf16x3 router GEMM, and its split-K reduction when it splits.
	KernelBF16x3 facts.KernelID = 64
	// KernelLinear is torch.nn.functional.linear over fp32 weights: the input's cast to fp32, then cuBLAS's SGEMM.
	KernelLinear facts.KernelID = 65
	// KernelLinearTF32 is the same operation where the server lets torch round fp32 products to TF32.
	KernelLinearTF32 facts.KernelID = 162
	// KernelFewRows is dsv3_fused_a_gemm (SGLang csrc/gemm/dsv3_fused_a_gemm.cuh, after TensorRT-LLM's dsv3FusedAGemm.cu): a bf16
	// product of at most 16 rows on mma.sync.
	KernelFewRows facts.KernelID = 178
)

// FlagTF32 marks an fp32 GEMM whose products may run on the tensor cores in TF32
// (torch.set_float32_matmul_precision "high" or "medium").
const FlagTF32 uint32 = 1 << 8

const (
	fp32, bf16 int64 = 4, 2
	routerOcc        = 8
	// The bf16x3 kernel's tile and split as round 3 states them (lower_sparse.gemm, guessed): 64 or
	// 128 token rows by 128 experts, split-K to fill the SMs at no less than 512 of K per split.
	tileSmallM, tileM, tileN int64 = 64, 128, 128
	minKPerSplit             int64 = 512
	mmasPerProduct           int64 = 3 // hi*hi, hi*lo, lo*hi
	reduceElems              int64 = 4096
	reduceOcc                      = 8
	tileTF32                 int64 = 16 // the least of cuBLAS's token tiles
)

// FP32Router (KernelFP32Router). Shape: M tokens, N experts, K hidden; FlagGraph. One CTA per
// expert column; every CTA reads the tokens, so L2 serves them N times.
func FP32Router(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, e, h := max(s.M, 1), s.N, s.K
	if e <= 0 || h <= 0 {
		return dst, fmt.Errorf("fp32 router gemm: experts %d, hidden %d", e, h)
	}
	w := motif.NewWork()
	w.Grid, w.Units = float64(e), float64(e)
	w.Occ = routerOcc
	w.CC = float64(2 * m * h)
	weight := int64(fp32)
	if s.In == plan.DtypeBF16 {
		weight = bf16
		w.CC += float64(2 * (m + 1) * h)
	}
	w.HBM = float64(e*h*weight + m*h*bf16 + m*e*fp32)
	w.L2 = float64(e*h*weight + e*m*h*bf16 + m*e*fp32)
	w.Graph = motifs.Graph(&s)
	if motif.SerialPath {
		// Each expert's dot products wait on their loads and end in a CTA-wide sum.
		w.Dep, w.UChain = 1, motifs.ReduceRounds
	}
	return append(dst, w), nil
}

// The kernel's work tile: output columns (32 for the shapes fewRowsWide names, pick_tile_m) by 8 or 16 token rows, 256 deep a stage.
const (
	fewRowsColumns, fewRowsWide int64 = 16, 32
	fewRowsLeast                int64 = 8
)

// FewRows (KernelFewRows). Shape: M tokens, at most 16, N, K; FlagGraph. A block covers a tile over the whole depth, one to an SM
// (its stages fill the shared memory), and reads its columns' weights and every token.
func FewRows(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k := max(s.M, 1), s.N, s.K
	if n <= 0 || k <= 0 || m > 2*fewRowsLeast {
		return dst, fmt.Errorf("layer 3 (cost): few-row gemm of %d rows, N %d, K %d", m, n, k)
	}
	cols, rows := fewRowsColumns, fewRowsLeast
	if n == 2624 && k == 6144 || n == 4096 && k == 2048 {
		cols = fewRowsWide
	}
	if m > rows {
		rows *= 2
	}
	w := motif.NewWork()
	w.Grid = float64(motifs.Cdiv(n, cols))
	w.Units, w.Occ, w.Graph = w.Grid, 1, motifs.Graph(&s)
	w.TCBF16 = float64(2 * cols * rows * k)
	w.HBM = float64((m*k + n*k + m*n) * bf16)
	w.L2 = w.Grid*float64((cols+m)*k*bf16) + float64(m*n*bf16)
	w.Dep = 1
	return append(dst, w), nil
}

// Split is the bf16x3 kernel's split-K factor for M x N x K on sms SMs (lower_sparse.gemm).
func Split(m, n, k int64, sms int) (tiles, split, bm int64) {
	bm = tileM
	if m <= tileSmallM {
		bm = tileSmallM
	}
	tiles = motifs.Cdiv(m, bm) * motifs.Cdiv(n, tileN)
	split = min(max(int64(sms)/tiles, 1), max(k/minKPerSplit, 1))
	return tiles, split, bm
}

// BF16x3 (KernelBF16x3). Shape: M tokens, N experts, K hidden; FlagGraph. The GEMM reads the
// tokens, the fp32 weight's bf16 hi and lo halves and writes the logits; a split K adds the
// reduction of the fp32 partials, which reads no weight.
func BF16x3(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k := max(s.M, 1), s.N, s.K
	if n <= 0 || k <= 0 {
		return dst, fmt.Errorf("bf16x3 router gemm: experts %d, hidden %d", n, k)
	}
	tiles, split, bm := Split(m, n, k, env.SMs)
	units := tiles * split
	g := motifs.Graph(&s)
	w := motif.NewWork()
	w.Grid, w.Units = float64(units), float64(units)
	w.TCBF16 = float64(2*bm*tileN*k*mmasPerProduct) / float64(split)
	hbm := m*k*bf16 + n*k*bf16 + m*n*bf16
	w.L2 = max(float64(units*(bm+tileN)*k*bf16)/float64(split)+float64(m*n*bf16), float64(hbm))
	w.HBM = float64(hbm + n*k*bf16)
	w.Graph = g
	motifs.Pipelined(&w, 0, 0) // the first MMA waits on its tile's load; the stages are not stated
	dst = append(dst, w)
	if split > 1 {
		dst = append(dst, reduction(&s, m, n, split, bf16))
	}
	return dst, nil
}

// Linear (KernelLinear). Shape: M tokens, N experts, K hidden; FlagGraph. No tensor core multiplies fp32 at torch's
// default precision, so the products run on the CUDA cores, two operations each. cuBLAS's kernel is closed; the units are FP32Router's
// (one expert column each), over 64 token rows, after a fixed cost per call that public timings show (exceptions.SGEMM).
func Linear(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, dst, err := linearCast(&s, dst)
	if err != nil {
		return dst, err
	}
	call := motif.NewWork()
	call.Grid, call.Units, call.Clocks, call.Graph = 1, 1, exceptions.SGEMM.Clocks, motifs.Graph(&s)
	call.Outside = exceptions.SGEMM.Beyond(m, n, k)
	dst = append(dst, call)
	w := motif.NewWork()
	units := motifs.Cdiv(m, tileSmallM) * n
	w.Grid, w.Units, w.Occ = float64(units), float64(units), routerOcc
	w.CC = float64(2*m*n*k) / float64(units)
	if p := &exceptions.SGEMMPieces; p.Covers(m, n, k) && capability10(env) {
		units = motifs.Cdiv(m, tileSmallM) * motifs.Cdiv(n, tileSmallM) * p.Pieces
		w.Grid, w.Units = float64(units), float64(units)
		w.CC = float64(2*tileSmallM*tileSmallM*k) / float64(p.Pieces)
	}
	w.HBM = float64((m*k + n*k + m*n) * fp32)
	// Each tile of 64 token rows by 128 experts reads its tokens and weights once.
	w.L2 = float64((m*motifs.Cdiv(n, tileN)*k + n*motifs.Cdiv(m, tileSmallM)*k + m*n) * fp32)
	w.Graph = motifs.Graph(&s)
	if motif.SerialPath {
		w.Dep, w.UChain = 1, motifs.ReduceRounds
	}
	return append(dst, w), nil
}

// LinearTF32 (KernelLinearTF32). Shape: Linear's; Instance: Split. The products run on the tensor cores in TF32, one
// per element, on the smallest of cuBLAS's token tiles that holds the rows (dispatch/cublas tiles) by 128 experts; the
// operands stay fp32 in memory. No public timing of this GEMM is known, so no call cost is charged.
func LinearTF32(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, dst, err := linearCast(&s, dst)
	if err != nil {
		return dst, err
	}
	bm := tileTF32
	for bm < min(m, tileM) {
		bm *= 2
	}
	tiles, split := motifs.Cdiv(m, bm)*motifs.Cdiv(n, tileN), max(int64(inst.Split), 1)
	units := tiles * split
	w := motif.NewWork()
	w.Grid, w.Units = float64(units), float64(units)
	w.TCTF32 = float64(2*bm*tileN*k) / float64(split)
	w.HBM = float64((m*k + n*k + m*n) * fp32)
	w.L2 = max(float64(tiles*(bm+tileN)*k*fp32)+float64(m*n*fp32), w.HBM)
	w.Graph = motifs.Graph(&s)
	motifs.Pipelined(&w, 0, 0)
	dst = append(dst, w)
	if split > 1 {
		dst = append(dst, reduction(&s, m, n, split, fp32))
	}
	return dst, nil
}

// linearCast checks an fp32 linear's shape and appends the cast of its bf16 input.
func linearCast(s *motif.Shape, dst []motif.Work) (m, n, k int64, out []motif.Work, err error) {
	m, n, k = max(s.M, 1), s.N, s.K
	if n <= 0 || k <= 0 {
		return m, n, k, dst, fmt.Errorf("fp32 linear: experts %d, hidden %d", n, k)
	}
	out, err = motifs.Stream(facts.Instance{}, motif.Shape{M: m * k, N: m * k * bf16, K: m * k * fp32, Flags: s.Flags & motifs.FlagGraph}, motif.Load{}, facts.KernelFacts{}, nil, dst)
	return m, n, k, out, err
}

// reduction sums the split fp32 partials of m x n logits and writes them at out bytes each.
func reduction(s *motif.Shape, m, n, split, out int64) motif.Work {
	r := motif.NewWork()
	grid := motifs.Cdiv(m*n, reduceElems)
	r.Grid, r.Units = float64(grid), float64(grid)
	r.Occ = reduceOcc
	r.CC = float64(reduceElems * split)
	r.HBM = float64(m * n * (fp32*split + out))
	r.L2 = r.HBM
	r.Graph = motifs.Graph(s)
	if motif.SerialPath {
		r.Dep = 1 // the sum waits on the partials' loads
	}
	return r
}

func init() {
	motifs.Register(KernelLinearTF32, LinearTF32)
	motifs.Register(KernelFewRows, FewRows)
	motifs.Register(KernelLinear, Linear)
	motifs.Register(KernelFP32Router, FP32Router)
	motifs.Register(KernelBF16x3, BF16x3)
}

func capability10(env *motif.Env) bool {
	if env == nil || env.Chip == nil {
		return false
	}
	major, ok := env.Chip.CapabilityMajor()
	return ok && major == 10
}
