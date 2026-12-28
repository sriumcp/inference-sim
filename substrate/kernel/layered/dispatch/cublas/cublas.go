// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).
// Ports round 3's cuBLAS bf16 alternatives (gemm_hw.py GEN_TILES, GEN_SPLITS, GEN_STAGES and the
// candidate order of phi; lowering/cublas_bf16.md) and its resolution, step/stepmodel.py
// price_alts (the least G+H), at 88021c79a.

// Package cublas is Layer 4 for cuBLAS(Lt)'s dense bf16 GEMM (F.linear): its heuristic is closed.
// At M <= SmallM the rule is the pinned cuBLAS's nvjet heuristic as its recorded launches show it
// (nvjet.go: the argmin at θ cannot recover it there); above, the argmin at θ over the generic
// candidate space, what an autotuner picks. The launches were recorded on Hopper, and Blackwell does
// not split K where they did: over 10,186 bf16 shapes at M <= SmallM (AISimulate gemm_perf, vllm 0.25.0,
// commit 8ae6b658) the rule's median error is 13.4% on B200 and 14.0% on B300, the argmin's 10.4% on
// both, and at the shapes the rule splits 15.8% and 15.3% against 10.3% and 9.6%. Compute capability 10
// therefore takes the argmin at every M.
//
// Shape convention (dispatch.ProblemGEMM): M the rows (tokens), N the output features and K the
// input features on this rank; In and Out plan.DtypeBF16; Flags bit 0 motifs.FlagGraph (the launch
// is replayed in a CUDA graph). Batch, Groups and Coll are zero.
// In fp32 (an fp32-weight gate) is cuBLAS's SGEMM, one kernel (motif/gate KernelLinear), or with gate.FlagTF32 its TF32 GEMM (KernelLinearTF32).
package cublas

import (
	"fmt"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// The rows of the vLLM engine's kernel_impls_layered.json that run an unquantized linear (F.linear ->
// cuBLASLt): the precompiled kernel and the runtime-generated nvjet kernel, one candidate set.
const (
	Library     = "cublas"
	Precompiled = "cublasLtMatmul[precompiled]"
	NVJet       = "nvjet[runtime-generated]"
)

// The generic candidate space, in round 3's order: for each tile, each split, each schedule
// (data-parallel, then persistent).
var (
	tiles  = [...][2]uint16{{64, 64}, {64, 128}, {128, 64}, {128, 128}, {128, 256}, {256, 128}, {64, 256}, {16, 128}, {32, 128}, {16, 256}, {32, 256}, {64, 32}, {128, 32}}
	splits = [...]uint16{1, 2, 4}
)

// tf32Kernels are the candidates where TF32 is allowed: the TF32 GEMM by its split (its tile is the motif's), and the
// fp32 GEMM, which the setting does not forbid; the least at θ runs. The splits past 4 are those FlashInfer PR 9694's
// timings of cuBLAS's TF32 GEMM need (GB300, 1 to 512 rows; no public source states cuBLAS's own).
var tf32Kernels = [...]facts.Instance{
	{Kernel: gate.KernelLinearTF32, Split: 1},
	{Kernel: gate.KernelLinearTF32, Split: 2, Config: 1},
	{Kernel: gate.KernelLinearTF32, Split: 4, Config: 2},
	{Kernel: gate.KernelLinearTF32, Split: 8, Config: 3},
	{Kernel: gate.KernelLinearTF32, Split: 16, Config: 4},
	{Kernel: gate.KernelLinear},
}

const stages = 4

// Candidates appends to dst the candidates that can run depth k, in order; each one's Config is
// its index in the full space (round 3's alt).
func Candidates(k int64, dst []facts.Instance) []facts.Instance {
	i := 0
	for _, t := range tiles {
		for _, s := range splits {
			for ps := uint8(0); ps < 2; ps++ {
				c := facts.Instance{Kernel: gemm.KernelCublas, Config: facts.ConfigID(i),
					Tile: [3]uint16{t[0], t[1], gemm.BK}, Stages: stages, Split: s, Algo: ps}
				i++
				if gemm.Valid(c, k) {
					dst = append(dst, c)
				}
			}
		}
	}
	return dst
}

// pairTiles are the configurations of the bf16 pair kernels (sm_100 tst, _2cta, TNT) that the pinned cuBLAS's recorded names
// state: the weight tile, the token tile and the pipeline stages.
var pairTiles = [...]nvjetTile{
	{64, 16, 16}, {64, 32, 16}, {64, 48, 16}, {64, 64, 16}, {64, 80, 16}, {64, 96, 15}, {64, 112, 14}, {64, 128, 13}, {64, 144, 12}, {64, 160, 11}, {64, 176, 11}, {64, 192, 10}, {64, 208, 10}, {64, 224, 9}, {64, 240, 9}, {64, 256, 8}, {64, 512, 5},
	{128, 16, 12}, {128, 32, 11}, {128, 48, 11}, {128, 64, 10}, {128, 80, 10}, {128, 96, 9}, {128, 112, 9}, {128, 128, 8}, {128, 144, 8}, {128, 160, 8}, {128, 176, 7}, {128, 192, 7}, {128, 208, 7}, {128, 224, 7}, {128, 240, 6}, {128, 256, 6}, {128, 288, 6}, {128, 352, 5},
	{192, 16, 8}, {192, 32, 8}, {192, 48, 7}, {192, 64, 7}, {192, 80, 7}, {192, 96, 7}, {192, 112, 6}, {192, 128, 6}, {192, 144, 6}, {192, 160, 6}, {192, 176, 6}, {192, 192, 5}, {192, 208, 5}, {192, 224, 5}, {192, 240, 5}, {192, 256, 5}, {192, 288, 5},
	{256, 16, 6}, {256, 32, 6}, {256, 48, 6}, {256, 64, 5}, {256, 80, 5}, {256, 96, 5}, {256, 112, 5}, {256, 128, 5}, {256, 144, 5}, {256, 160, 5}, {256, 176, 4}, {256, 192, 4}, {256, 208, 4}, {256, 224, 4}, {256, 240, 4}, {256, 256, 4},
	{320, 64, 4}, {320, 128, 4}, {320, 192, 4},
	{384, 16, 4}, {384, 32, 4}, {384, 48, 4}, {384, 64, 4}, {384, 80, 3}, {384, 96, 3}, {384, 160, 3},
	{448, 64, 3},
	{512, 16, 3}, {512, 32, 3}, {512, 48, 3}, {512, 64, 3}, {512, 128, 2},
}

// Tiled appends to dst the candidates on compute capability 10 that can run depth s.K and win at some M from s.M to hi: each
// pair kernel, by split and schedule, less those whose tile of tokens another of the same weight tile covers hi with. The two
// make the same grid at every such M and read the same rows, and the larger computes and writes more.
func Tiled(s *motif.Shape, hi int64, dst []facts.Instance) []facts.Instance {
	i, k := 0, s.K
	for n, t := range pairTiles {
		if n > 0 && pairTiles[n-1].W == t.W && int64(pairTiles[n-1].T) >= hi {
			i += 2 * len(splits)
			continue
		}
		for _, sp := range splits {
			for ps := uint8(0); ps < 2; ps++ {
				c := facts.Instance{Kernel: gemm.KernelCublas, Config: facts.ConfigID(i), Tile: [3]uint16{t.T, t.W, gemm.BK},
					Stages: uint8(t.Stages), Split: sp, Algo: ps | gemm.AlgoTiled}
				i++
				if gemm.Valid(c, k) {
					dst = append(dst, c)
				}
			}
		}
	}
	return dst
}

// Choose is the rule: at M <= SmallM off compute capability 10, nvjet's small-M heuristic on the step's SMs; above, the
// argmin at θ over Candidates(K) (Round3).
func Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s %s runs GEMMs, not problem kind %d", q.Row.Library, q.Row.Variant, q.Desc.Kind)
	}
	if q.Desc.Shape.In == plan.DtypeFP32 {
		if q.Desc.Shape.Flags&gate.FlagTF32 != 0 {
			return dispatch.Argmin(tf32Kernels[:], env)
		}
		return dispatch.NewKernelChoice(facts.Instance{Kernel: gate.KernelLinear}), nil
	}
	if strings.HasPrefix(q.Row.Arch, "sm_10") {
		return least(q, env, Tiled)
	}
	if s := &q.Desc.Shape; NvjetSmallM && s.M <= SmallM {
		if q.Ctx.SMs <= 0 {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s %s at M %d needs the step's SMs, got %d", q.Row.Library, q.Row.Variant, s.M, q.Ctx.SMs)
		}
		return dispatch.NewKernelChoice(nvjetSmallM(s.M, s.N, s.K, int64(q.Ctx.SMs))), nil
	}
	return Round3(q, env)
}

// NvjetSmallM is the small-M rule (DECODE_GAP §16, the default): at M <= SmallM, cuBLAS's recorded
// nvjet heuristic instead of round 3's argmin, which the θ of record (r11a) was fitted with. Round-3
// parity tests turn it off.
var NvjetSmallM = nvjetBuild != "0"

// nvjetBuild turns NvjetSmallM off in an experiment build (-ldflags
// "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas.nvjetBuild=0").
var nvjetBuild string

// Round3 is round 3's rule at every M: the argmin at θ over Candidates(K).
func Round3(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s %s runs GEMMs, not problem kind %d", q.Row.Library, q.Row.Variant, q.Desc.Kind)
	}
	return least(q, env, generic)
}

// generic is Candidates, whatever M.
func generic(s *motif.Shape, _ int64, dst []facts.Instance) []facts.Instance {
	return Candidates(s.K, dst)
}

// least is the argmin at θ over cands.
func least(q *dispatch.Query, env dispatch.Env, cands dispatch.Candidates) (dispatch.KernelChoice, error) {
	if b, ok := env.(dispatch.BoundEnv); ok {
		in, ok, err := b.Contenders(dispatch.RangeOf(q.Desc.Shape.M), cands, gemm.CublasFloor, gemm.CublasRange)
		if err != nil {
			return dispatch.KernelChoice{}, err
		}
		if ok {
			return dispatch.Argmin(in, env)
		}
	}
	return dispatch.Argmin(cands(&q.Desc.Shape, max(q.Desc.Shape.M, 1), nil), env)
}

// Set is the rule keyed by both rows.
func Set() rules.Set { return set(Choose) }

// Round3Set is round 3's rule keyed by both rows: the parity tests' reference.
func Round3Set() rules.Set { return set(Round3) }

func set(r rules.Rule) rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		{Library: Library, Variant: Precompiled}: r,
		{Library: Library, Variant: NVJet}:       r,
	}}
}
