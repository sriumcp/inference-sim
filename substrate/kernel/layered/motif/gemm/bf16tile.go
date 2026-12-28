// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package gemm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// SGLang's own bf16 products of few tokens on compute capability 10, written in CuTe DSL
// (python/sglang/kernels/ops/gemm/@v0.5.19).
const (
	// KernelBF16Tile is a product on the tensor core (cutedsl_bf16_gemm.py). Its operands are exchanged: a block computes
	// Tile[0] outputs by Tile[1] tokens over the whole depth. With AlgoPaired two blocks compute an instruction and each reads
	// half of its tokens. With Split the blocks of a cluster share the depth, and one adds their sums
	// (flashinfer_pr4266_dense_bf16_gemm_sm100_splitk.py).
	KernelBF16Tile facts.KernelID = 179
	// KernelBF16Direct is a product on the CUDA cores: a block's threads read Tile[0] outputs' weights and Tile[1] tokens into
	// registers, multiply and add them up (flashinfer_pr4266_dense_bf16_gemm_sm100_direct.py).
	KernelBF16Direct facts.KernelID = 180
)

// AlgoPaired is the Instance.Algo of a KernelBF16Tile whose tensor instructions span two blocks.
const AlgoPaired uint8 = 1

// BF16Tile (KernelBF16Tile). Shape: M tokens, N, K, bf16 throughout; FlagGraph.
func BF16Tile(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, rows, cols, err := bf16Few(inst, &s)
	if err != nil {
		return dst, err
	}
	if env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): a tiled bf16 product needs the chip's SMs")
	}
	t := tiled{tiles: BF16Blocks(m, n, rows, cols, inst.Algo&AlgoPaired != 0), rows: rows, cols: cols, flops: trtform.ProductFlops, num: bf16Bytes, den: 1,
		in: [2]int64{n, m}, static: true, paired: inst.Algo&AlgoPaired != 0, slices: int64(inst.Split)}
	return append(dst, t.work(m, n, k, env, &s)), nil
}

// BF16Blocks is the grid of a KernelBF16Tile that does not split the depth: whole clusters.
func BF16Blocks(m, n, rows, cols int64, paired bool) int64 {
	share := int64(1)
	if paired {
		share = 2
	}
	return share * motifs.Cdiv(n, rows*share) * motifs.Cdiv(m, cols)
}

// directOcc is the blocks of KernelBF16Direct an SM holds: 256 threads of at most 64 registers each (the kernel's
// -maxrregcount), of an SM's 65,536.
const directOcc = 65536 / (256 * 64)

// BF16Direct (KernelBF16Direct). Shape: as KernelBF16Tile's. The work of a product on the CUDA cores is KernelFP32Router's: a
// multiply and an add an element pair, and the conversion of both operands.
func BF16Direct(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, outs, rows, err := bf16Few(inst, &s)
	if err != nil {
		return dst, err
	}
	w := motif.NewWork()
	w.Grid = float64(motifs.Cdiv(n, outs) * motifs.Cdiv(m, rows))
	w.Units, w.Occ, w.Graph = w.Grid, directOcc, motifs.Graph(&s)
	w.CC = float64(2 * (rows*outs + rows + outs) * k)
	w.HBM = float64((m*k + n*k + m*n) * bf16Bytes)
	w.L2 = w.Grid*float64((rows+outs)*k*bf16Bytes) + float64(m*n*bf16Bytes)
	w.UGdep, w.UChain = 1, motifs.ReduceRounds // a block's sums wait on its reads
	return append(dst, w), nil
}

func bf16Few(inst facts.Instance, s *motif.Shape) (m, n, k, outs, tokens int64, err error) {
	m, n, k, outs, tokens = max(s.M, 1), s.N, s.K, int64(inst.Tile[0]), int64(inst.Tile[1])
	if s.In != plan.DtypeBF16 || s.Out != plan.DtypeBF16 || n <= 0 || k <= 0 || outs <= 0 || tokens <= 0 {
		err = fmt.Errorf("layer 3 (cost): bf16 product tile %v, shape %+v", inst.Tile, *s)
	}
	return
}

func init() {
	motifs.Register(KernelBF16Tile, BF16Tile)
	motifs.Register(KernelBF16Direct, BF16Direct)
}
