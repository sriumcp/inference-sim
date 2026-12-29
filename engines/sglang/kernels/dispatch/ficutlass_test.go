// Original to blis-sglang.

package dispatch

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm2 "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mamba2"
	mmoe "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

func fiQuery(kind dispatch.ProblemKind, tokens, n, k int64, flags uint32) *dispatch.Query {
	var q dispatch.Query
	q.Desc.Kind = kind
	q.Desc.Shape.M, q.Desc.Shape.N, q.Desc.Shape.K = tokens, n, k
	q.Desc.Shape.Batch, q.Desc.Shape.Groups, q.Desc.Shape.In = 22, 512, plan.DtypeBF16
	q.Desc.Shape.Flags = flags
	return &q
}

// GIVEN the bf16 grouped GEMM of 512 experts, top 22, at growing token counts
// WHEN the rule picks its tile
// (372 tokens put exactly 16 rows on an expert, 2978 exactly 128, 2979 one more)
// THEN while an active expert holds at most 128 rows it swaps A and B with the smallest candidate token tile
// holding them, above it runs 128×128 unswapped; the token tile never shrinks as tokens grow, and the feature
// tile is always 128 with a 64-element K tile.
func TestFICutlassBF16TileHoldsAnExpertsRows(t *testing.T) {
	prev := int64(0)
	for _, T := range []int64{1, 8, 64, 372, 512, 2048, 2978, 2979, 8192, 65536} {
		in := choose(t, ficutlass, fiQuery(dispatch.ProblemGroupedGEMM, T, 336, 1024, 0))
		pairs := T * 22
		r := (pairs + min(512, pairs) - 1) / min(512, pairs)
		tok, feat := int64(in.Tile[0]), int64(in.Tile[1])
		if in.Algo == mmoe.AlgoSwapAB {
			tok, feat = feat, tok
		}
		if in.Kernel != mmoe.KernelFIGroupedBF16 || feat != 128 || in.Tile[2] != 64 {
			t.Fatalf("T %d: %+v", T, in)
		}
		if swapped := in.Algo == mmoe.AlgoSwapAB; swapped != (r <= 128) {
			t.Fatalf("T %d (%d rows per expert): swapped %t", T, r, swapped)
		}
		if r <= 128 && (tok < r || tok/2 >= r && tok > 16) {
			t.Fatalf("T %d: token tile %d for %d rows", T, tok, r)
		}
		if tok < prev {
			t.Fatalf("T %d: token tile %d after %d", T, tok, prev)
		}
		prev = tok
	}
}

// GIVEN the same problems over MXFP4 weights
// WHEN the rule picks their tile
// THEN every one swaps A and B, over twice the K tile in elements, with the tile the bf16 weights get where those swap too.
func TestFICutlassMXFP4AlwaysSwaps(t *testing.T) {
	for _, T := range []int64{1, 64, 2978, 2979, 65536} {
		whole := choose(t, ficutlass, fiQuery(dispatch.ProblemGroupedGEMM, T, 336, 1024, 0))
		q := fiQuery(dispatch.ProblemGroupedGEMM, T, 336, 1024, 0)
		q.Desc.Shape.In = plan.DtypeMXFP4
		in := choose(t, ficutlass, q)
		if in.Algo != mmoe.AlgoSwapAB || in.Tile != [3]uint16{whole.Tile[0], whole.Tile[1], 2 * whole.Tile[2]} {
			t.Errorf("%d tokens: %+v over MXFP4 weights, %+v over bf16", T, in, whole)
		}
	}
}

// GIVEN the row's problem kinds
// WHEN the activation is marked non-gated or not, and a grouped GEMM asks for fp8 input
// THEN the activation picks the non-gated kernel only when marked, and the fp8 GEMM is refused (this row's rule
// prices bf16 weights only).
func TestFICutlassRowNamesItsKernelByKind(t *testing.T) {
	for _, c := range []struct {
		kind  dispatch.ProblemKind
		flags uint32
		want  facts.KernelID
	}{
		{dispatch.ProblemScan, 0, mmoe.KernelFIPrologue},
		{dispatch.ProblemCopy, 0, mmoe.KernelFIExpand},
		{dispatch.ProblemElementwise, mmoe.FlagNonGated, mmoe.KernelFIActNonGated},
		{dispatch.ProblemElementwise, 0, mmoe.KernelFIActivation},
		{dispatch.ProblemReduction, 0, mmoe.KernelFIFinalize},
	} {
		if got := choose(t, ficutlass, fiQuery(c.kind, 64, 336, 1024, c.flags)).Kernel; got != c.want {
			t.Errorf("kind %d flags %#x: kernel %d, want %d", c.kind, c.flags, got, c.want)
		}
	}
	q := fiQuery(dispatch.ProblemGroupedGEMM, 64, 336, 1024, 0)
	q.Desc.Shape.In = plan.DtypeFP8
	if _, err := ficutlass(q, nil); err == nil {
		t.Error("an fp8 grouped GEMM was given a bf16 tile")
	}
}

// GIVEN a problem on the Triton recurrent row tagged with each Mamba2 kernel, and one tagged with none
// WHEN the rule answers
// THEN each tagged problem runs the kernel its tag names, and the untagged one is refused.
func TestMamba2RuleRunsTheTaggedKernel(t *testing.T) {
	for k := mm2.KernelConvFwd; k <= mm2.KernelConvScatter; k++ {
		var q dispatch.Query
		q.Desc.Shape.Flags = mm2.Tag(k)
		if got := choose(t, mamba2, &q).Kernel; got != k {
			t.Errorf("tag of kernel %d runs %d", k, got)
		}
	}
	var q dispatch.Query
	if _, err := mamba2(&q, nil); err == nil {
		t.Error("an untagged problem was answered")
	}
}

// GIVEN NVFP4 experts WHEN the rule picks their kernel THEN it is the block-scaled product on compute capability 10 at a tile
// FlashInfer's candidates hold, and none on compute capability 9 or across expert-parallel ranks.
func TestFICutlassNVFP4RunsOnBlackwellAlone(t *testing.T) {
	q := func(arch string, tokens int64, flags uint32) *dispatch.Query {
		q := fiQuery(dispatch.ProblemGroupedGEMM, tokens, 2048, 3072, flags)
		q.Desc.Shape.In, q.Row.Arch, q.Ctx.SMs = plan.DtypeNVFP4, arch, 148
		return q
	}
	for _, T := range []int64{1, 64, 2048, 16384} {
		if in := choose(t, ficutlass, q("sm_100a", T, 0)); in.Kernel != mmoe.KernelFIGroupedNVFP4 || in.Tile[0] != 128 && in.Tile[0] != 256 || in.Tile[2] != 256 {
			t.Errorf("%d tokens: %+v", T, in)
		}
	}
	for _, bad := range []*dispatch.Query{q("sm_90a", 64, 0), q("sm_100a", 64, mmoe.EPFlags(4))} {
		if _, err := ficutlass(bad, nil); err == nil {
			t.Errorf("%s, flags %x: lowered", bad.Row.Arch, bad.Desc.Shape.Flags)
		}
	}
}
