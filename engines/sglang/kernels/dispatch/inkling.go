// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// The kernels SGLang c4af57ff writes for Inkling: IC is models/inkling_common/utils/comm.py, IAR
// kernels/ops/communication/inkling_all_reduce.py, IMOE models/inkling_common/kernels/inkling_moe.py and FA4
// kernels/ops/attention/flash_attn/cute/interface.py.

package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// RowSymm is the all-reduce in PyTorch's symmetric memory (--enable-torch-symm-mem), and RowFA4 FlashAttention 4 as SGLang's
// tree carries it (attention_backend fa4).
var (
	RowSymm = rules.RowKey{Library: "pytorch", Variant: "symmetric_memory"}
	RowFA4  = rules.RowKey{Library: "sglang", Variant: "flash_attn.cute[jit]"}
)

// InklingMoE is the version a Triton MoE row states where Inkling's own functions launch it (IMOE).
const InklingMoE = "inkling_moe"

// inklingRoutedRows is the routed rows above which its blocks take 128 of them: GROUPED_GEMM_SMALL_M_MAX (IMOE:544-552).
const inklingRoutedRows = 6144

// inklingTile is grouped_gemm_triton's configuration (IMOE:965-990) for tokens rows that each pick topK experts.
func inklingTile(tokens, topK int64) fusedTile {
	if tokens*topK <= inklingRoutedRows {
		return fusedTile{bm: 16, bn: 128, bk: 128, warps: 4, stages: 4}
	}
	return fusedTile{bm: 128, bn: 256, bk: 64, warps: 8, stages: 3}
}

// multimem's blocks in PyTorch (torch/csrc/distributed/c10d/symm_mem/CudaSymmetricMemoryOps.cu): at most 8 of 1024 threads,
// each taking 8 bf16 elements at a time of the rank's share.
const torchBlocks, torchBlockElems = 8, 1024 * 8

// The rows from which SGLang's own in-place kernel runs instead of PyTorch's over eight ranks, and to which its full one-shot
// does (_AR_TUNED_TP8, IAR:128-158). The table's entries are looked up at the next listed row count.
const inPlaceFrom, oneShotTo = 769, 2

// inPlaceBlocks are that table's blocks from there on.
var inPlaceBlocks = [...]struct{ rows, blocks int64 }{{1024, 32}, {1536, 16}, {2048, 32}, {3072, 48}, {4096, 48}, {6144, 64}, {8192, 96}, {1 << 62, 64}}

// The fused all-reduce and convolution: one block a token to fusedDecodeRows (IC:239-288 with _INKLING_AR_V5 staging), and
// above fullWidthRows a walk of streamWalk tokens a thread, or of the shorter ones the bands name (IC:1066-1150).
const (
	fusedDecodeRows = 96
	fullWidthRows   = 3072
	streamThreads   = 512
	streamVec       = 8
)

// symmetric is the rule of an all-reduce in symmetric memory over the eight ranks of a node.
func symmetric(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	n := int64(s.Coll.Group)
	if q.Desc.Kind != dispatch.ProblemCollective || n != 8 || s.In != plan.DtypeBF16 || s.Flags&(coll.FlagAllGather|coll.FlagReduceScatter|coll.FlagNorm) != 0 || s.Coll.CrossesNodes {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang symmetric memory): only a bf16 all-reduce over 8 ranks of a node is lowered (kind %d, %d ranks)", q.Desc.Kind, n)
	}
	torch := max(1, min(torchBlocks, motifs.Cdiv(s.Coll.Bytes/2, n*torchBlockElems)))
	if s.Flags&coll.FlagInPlace == 0 {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: coll.KernelSymmAR, Algo: coll.AlgoMultimem, Split: uint16(torch)}), nil
	}
	blocks := torch
	switch {
	case s.M <= oneShotTo:
		blocks = 1
	case s.M >= inPlaceFrom:
		for _, t := range inPlaceBlocks {
			if blocks = t.blocks; s.M <= t.rows {
				break
			}
		}
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: coll.KernelMulticastAR, Algo: coll.AlgoInPlace, Split: uint16(blocks)}), nil
}

// convolved is the all-reduce with a short convolution on its sum in the same kernel.
func convolved(q *dispatch.Query) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	n := int64(s.Coll.Group)
	i := facts.Instance{Kernel: coll.KernelMulticastAR}
	switch {
	case n != 8:
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang all-reduce): its fusion with a convolution is lowered over 8 ranks, not %d", n)
	case s.M <= fusedDecodeRows:
		i.Algo, i.Split = coll.AlgoMulticastPush, uint16(max(s.M, 1))
	case s.M >= fullWidthRows:
		i.Algo, i.Split = coll.AlgoInPlace, uint16(streamBlocks(s.M, s.N/n, int64(q.Ctx.SMs)))
	default:
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang all-reduce): no kernel fuses a convolution with the sum of %d tokens", s.M)
	}
	return dispatch.NewKernelChoice(i), nil
}

// streamBlocks is the blocks of the streaming kernel over tokens rows of width columns a rank (IC:1130-1150,
// inkling_ar_scattered_sconv.cuh:906-924): threads walk some tokens down eight columns.
func streamBlocks(tokens, width, sms int64) int64 {
	blocks, threads, walk := sms, int64(streamThreads), int64(0)
	switch {
	case tokens < 4096:
		walk = 16
	case tokens < 6144:
		blocks, walk = 96, 24
	case tokens < 8192:
		blocks, walk = 64, 32
	case tokens < 10240:
	case tokens < 16384:
		blocks, threads = 148, 128
	default:
		blocks, threads = 96, 192
	}
	columns := motifs.Cdiv(width, streamVec)
	if walk == 0 {
		walk = max(48, motifs.Cdiv(tokens*columns, blocks*threads))
	}
	return min(blocks, motifs.Cdiv(motifs.Cdiv(tokens, walk)*columns, threads))
}

// The split of FlashAttention 4's keys: num_splits_heuristic with the cap its caller passes (FA4:945-953).
const (
	fa4MaxSplits  = 128
	fa4LeastTiles = 4 // no split at or below them
)

// fa4 is FlashAttention 4 with a relative bias on compute capability 10. The key tiles of a call are counted over all that
// a request could hold: for a full layer the whole pool, taken to be the cap's tiles or more (16384 tokens, the length of
// two prompts of 8192); for a window, its reach and one query tile.
func fa4(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	hq, hkv := motifs.Heads(s)
	if q.Desc.Kind != dispatch.ProblemAttention || s.Spread <= 0 || s.In != plan.DtypeBF16 || !blackwell(q.Row.Arch) || hkv <= 0 || hq%hkv != 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang flash_attn.cute): only attention with a relative bias over a bf16 cache on compute capability 10 is lowered (kind %d, input %q, bias %d)", q.Desc.Kind, s.In, s.Spread)
	}
	longest := max(s.M, s.Wide[0])
	rows := longest * hq / hkv
	stage := int64(1)
	if rows > motifs.FA4Tile {
		stage = 2
	}
	blocks := max(s.Batch, s.Wide[2]) * hkv * motifs.Cdiv(rows, stage*motifs.FA4Tile)
	tiles := int64(fa4MaxSplits)
	if w := motifs.Window(s); w > 0 {
		tiles = min(motifs.Cdiv(w+motifs.FA4Tile, motifs.FA4Tile), fa4MaxSplits)
	}
	split := int64(1)
	if tiles > fa4LeastTiles {
		split = max(1, min(int64(q.Ctx.SMs)/blocks, fa4MaxSplits, tiles))
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelFA4Bias, Split: uint16(split)}), nil
}
