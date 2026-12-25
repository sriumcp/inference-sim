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
// fp32 GEMM, which the setting does not forbid; the least at θ runs.
var tf32Kernels = [...]facts.Instance{
	{Kernel: gate.KernelLinearTF32, Split: 1},
	{Kernel: gate.KernelLinearTF32, Split: 2, Config: 1},
	{Kernel: gate.KernelLinearTF32, Split: 4, Config: 2},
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
	if s := &q.Desc.Shape; NvjetSmallM && s.M <= SmallM && !strings.HasPrefix(q.Row.Arch, "sm_10") {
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
	if b, ok := env.(dispatch.BoundEnv); ok {
		k := q.Desc.Shape.K
		in, ok, err := b.Contenders(dispatch.RangeOf(q.Desc.Shape.M), func() []facts.Instance { return Candidates(k, nil) }, gemm.CublasRange)
		if err != nil {
			return dispatch.KernelChoice{}, err
		}
		if ok {
			return dispatch.Argmin(in, env)
		}
	}
	return dispatch.Argmin(Candidates(q.Desc.Shape.K, nil), env)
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
