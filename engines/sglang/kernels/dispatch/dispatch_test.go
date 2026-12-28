// Original to blis-sglang.

package dispatch

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	mmoe "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

const h200SMs = 132

func choose(t *testing.T, r func(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error), q *dispatch.Query) facts.Instance {
	t.Helper()
	c, err := r(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.Instance()
}

var ncclMarker = func(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error) {
	return dispatch.NewKernelChoice(facts.Instance{Kernel: coll.KernelNCCL}), nil
}

func arQuery(tokens, hidden int64, n int32, norm, graph bool) *dispatch.Query {
	var q dispatch.Query
	q.Desc.Kind, q.Row.Arch = dispatch.ProblemCollective, "sm_90a"
	s := &q.Desc.Shape
	s.M, s.N, s.In = tokens, hidden, plan.DtypeBF16
	s.Coll = motif.Collective{Group: n, Bytes: tokens * hidden * 2}
	if norm {
		s.Flags |= coll.FlagNorm
	}
	if graph {
		s.Flags |= motifs.FlagGraph
	}
	q.Ctx.SMs = h200SMs
	return &q
}

// GIVEN SGLang's all-reduce order (add_norm.py:141-161; parallel_state.py:710-806; the v2 tables)
// WHEN the step's tokens and the message size sweep across the fusion ceiling, the 1shot bound and
// the workspace cap
// THEN the fusion runs exactly for a norm-carrying all-reduce on the fusion row at <= 2048 tokens; else
// the custom all-reduce runs to 16 MiB in 16-byte multiples, pushed in one shot to 128 KiB at 8 ranks and pulled above, and
// NCCL past that; one rank runs the norm alone.
func TestAllReduceFollowsSGLangsOrder(t *testing.T) {
	const H = 7168
	fused, plain := AllReduce(true, ncclMarker), AllReduce(false, ncclMarker)
	for _, tok := range []int64{1, 8, 9, 512, 1024, 1170, 1171, 2048, 2049, 8192} {
		for _, graph := range []bool{false, true} {
			S := tok * H * 2
			want := coll.KernelNCCL
			algo := uint8(0)
			if S <= 16<<20 {
				want, algo = coll.KernelCustomAR, coll.AlgoPullTwoShot
				if S <= 128<<10 {
					algo = coll.AlgoPushOneShot
				}
			}
			got := choose(t, plain, arQuery(tok, H, 8, true, graph))
			if got.Kernel != want || got.Algo != algo {
				t.Errorf("unfused row, %d tokens: kernel %d algo %d, want %d/%d", tok, got.Kernel, got.Algo, want, algo)
			}
			f := choose(t, fused, arQuery(tok, H, 8, true, graph))
			if (f.Kernel == coll.KernelFusedARNorm) != (tok <= 2048) {
				t.Errorf("fusion row, %d tokens: kernel %d", tok, f.Kernel)
			}
			if tok > 2048 && f != got {
				t.Errorf("fusion row over the ceiling, %d tokens: %+v, the unfused order gives %+v", tok, f, got)
			}
			if nf := choose(t, fused, arQuery(tok, H, 8, false, graph)); nf.Kernel == coll.KernelFusedARNorm {
				t.Errorf("an all-reduce without its norm ran the fusion at %d tokens", tok)
			}
		}
	}
	if k := choose(t, fused, arQuery(16, H, 1, true, true)); k.Kernel != coll.KernelAddRMSNorm {
		t.Errorf("one rank: kernel %d, want the add+RMSNorm alone", k.Kernel)
	}
	if k := choose(t, plain, arQuery(3, H+1, 8, false, false)); k.Kernel != coll.KernelNCCL {
		t.Errorf("a message off the 16-byte grain ran kernel %d, want NCCL", k.Kernel)
	}
	// The attention-DP MAX_LEN gather and combine run on pynccl at every size, captured or not.
	for _, tok := range []int64{8, 1024, 8192} {
		for _, flag := range []uint32{coll.FlagAllGather, coll.FlagReduceScatter} {
			for _, r := range []func(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error){fused, plain} {
				q := arQuery(tok, H, 8, false, true)
				q.Desc.Shape.Flags |= flag
				if k := choose(t, r, q); k.Kernel != coll.KernelNCCL {
					t.Errorf("collective flags %x, %d tokens: kernel %d, want NCCL", flag, tok, k.Kernel)
				}
			}
		}
	}
}

// GIVEN every build of SGLang's custom all-reduce, on Hopper and on Blackwell
// WHEN a message grows from 16 bytes past the cap
// THEN a build that pushes small messages never returns to a push after it pulls, and NCCL runs from the cap on: 8 MiB for the
// wheel's kernel, above 16 MiB for the later ones; the wheel's never pushes, and a later build states its own bounds.
func TestEachReleaseRunsItsOwnCustomAllReduce(t *testing.T) {
	plain := AllReduce(false, ncclMarker)
	order := map[uint8]int{coll.AlgoPushOneShot: 0, coll.AlgoPushTwoShot: 1, coll.AlgoPullTwoShot: 2, coll.AlgoOneStage: 0, coll.AlgoTwoStage: 1}
	for _, arch := range []string{"sm_90a", "sm_100a"} {
		choices := map[string]string{}
		for _, version := range []string{"", ARWheel, ARTuned12, ARTuned16} {
			for _, n := range []int32{2, 4, 8} {
				last := -1
				for S := int64(16); S <= 32<<20; S *= 2 {
					q := arQuery(S/16, 8, n, false, true)
					q.Row.Arch, q.Row.Version = arch, version
					got := choose(t, plain, q)
					over := S > 16<<20 || version == ARWheel && S >= 8<<20
					if (got.Kernel == coll.KernelNCCL) != over {
						t.Errorf("%s %q, %d ranks, %d bytes: kernel %d", arch, version, n, S, got.Kernel)
					}
					if over {
						continue
					}
					if wheel := got.Algo == coll.AlgoOneStage || got.Algo == coll.AlgoTwoStage; wheel != (version == ARWheel) {
						t.Errorf("%s %q, %d ranks, %d bytes: algorithm %d", arch, version, n, S, got.Algo)
					}
					if order[got.Algo] < last {
						t.Errorf("%s %q, %d ranks, %d bytes: algorithm %d after a later one", arch, version, n, S, got.Algo)
					}
					last = order[got.Algo]
					choices[version] += string(rune('0' + got.Algo))
				}
			}
		}
		if choices[""] == choices[ARTuned12] || choices[ARWheel] == choices[ARTuned12] || arch == "sm_100a" && choices[ARTuned16] == choices[""] {
			t.Errorf("%s: two builds choose alike: %v", arch, choices)
		}
	}
}

// GIVEN the 4-bit linear's row as the pin states it and as a release up to v0.5.11 does
// WHEN the same linear is dispatched
// THEN both builds run one pipeline, for NVFP4 and MXFP8 weights alike, and the pin's alone is launched as a dependent of the
// quantizer before it, as the CuTe DSL build is and the CUTLASS one is not.
func TestTheFP4LinearRunsOnePipelineInEitherBuild(t *testing.T) {
	r := Set(ncclMarker).ByRow[RowFP4Linear]
	for _, in := range []plan.Dtype{plan.DtypeNVFP4, plan.DtypeFP8} {
		q := &dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: motif.Shape{M: 1, N: 1536, K: 6144, In: in, Out: plan.DtypeBF16}}, Ctx: dispatch.Ctx{SMs: 148}}
		q.Row.Version = "0.7.4"
		pin := choose(t, r, q)
		q.Row.Version = "cutlass"
		old := choose(t, r, q)
		if old.Kernel != gemm.KernelFP4Linear || pin.Kernel != gemm.KernelFP4Linear {
			t.Errorf("%s: %+v, the pin %+v", in, old, pin)
		}
		if old.Algo&gemm.AlgoLinked != 0 || pin.Algo&gemm.AlgoLinked == 0 {
			t.Errorf("%s: dependent launches: old %+v, pin %+v", in, old, pin)
		}
	}
}

// GIVEN FlashInfer v0.7.4's own one-shot choice for the fusion SGLang calls with use_oneshot None
// (trtllm_ar.py:717-730, 854-872)
// WHEN the fused step's tokens sweep each named world size's threshold
// THEN the fusion runs one-shot exactly while 2nS is within the threshold's MiB, two-shot above it;
// a world size the table does not name is refused, as the dict lookup raises.
func TestFusedAllReduceTakesFlashInfersOneShotHeuristic(t *testing.T) {
	const H = 7168
	fused := AllReduce(true, ncclMarker)
	for n, mb := range map[int32]int64{2: 512, 4: 64, 8: 42} {
		edge := mb << 20 / (2 * int64(n) * H * 2) // the most tokens whose 2nS fits
		for _, tok := range []int64{1, edge - 1, edge, edge + 1, 2048} {
			if tok < 1 || tok > 2048 {
				continue
			}
			f := choose(t, fused, arQuery(tok, H, n, true, true))
			want := uint8(0)
			if 2*int64(n)*tok*H*2 > mb<<20 {
				want = coll.AlgoTwoShot
			}
			if f.Kernel != coll.KernelFusedARNorm || f.Algo != want {
				t.Errorf("%d ranks, %d tokens: kernel %d algo %d, want the fusion, algo %d", n, tok, f.Kernel, f.Algo, want)
			}
		}
	}
	if _, err := fused(arQuery(64, H, 6, true, true), nil); err == nil {
		t.Error("6 ranks: FlashInfer's table names no threshold, want a refusal")
	}
}

func absorbedQuery(b, lq, lk int64) *dispatch.Query {
	var q dispatch.Query
	q.Desc.Kind = dispatch.ProblemAttention
	q.Ctx.SMs = h200SMs
	s := &q.Desc.Shape
	s.Batch, s.M, s.K, s.Groups = b, lq, lk, 8<<16|1
	s.Flags = mm.FlagMLA | mm.FlagAbsorbed
	return &q
}

// GIVEN SGLang's fa3 latent attention with num_splits 0 (flashattention_backend.py:374-378)
// WHEN an absorbed decode runs over a long context at batch 1, in or out of a graph
// THEN it splits the KV (unlike vLLM's eager bound of 1), never past FA3's bound of 128, and the splits
// never grow with the batch; a batch over the varlen prepare's bound runs one split.
func TestAbsorbedSplitsFollowFA3sOwnBound(t *testing.T) {
	r := mlaGuard(mlaAttention, nil)
	if s := choose(t, r, absorbedQuery(1, 1, 32768)).Split; s <= 1 || s > maxSplits {
		t.Fatalf("batch 1 over 32768 tokens: %d splits, want 2..%d", s, maxSplits)
	}
	for _, lk := range []int64{1024, 8192, 65536} {
		prev := uint16(1 << 15)
		for b := int64(1); b <= 2048; b *= 2 {
			s := choose(t, r, absorbedQuery(b, 1, lk)).Split
			if s < 1 || s > maxSplits || s > prev {
				t.Fatalf("lk %d b %d: %d splits (previous %d)", lk, b, s, prev)
			}
			prev = s
		}
	}
	if s := choose(t, r, absorbedQuery(993, 1, 65536)).Split; s != 1 {
		t.Fatalf("993 requests: %d splits, want 1", s)
	}
}

func marlinQuery(tokens, n, k int64) *dispatch.Query {
	var q dispatch.Query
	q.Desc.Kind = dispatch.ProblemGroupedGEMM
	q.Ctx.SMs = h200SMs
	q.Row = facts.Row{Arch: "sm_90a"}
	s := &q.Desc.Shape
	s.M, s.N, s.K, s.Batch, s.Groups, s.In = tokens, n, k, 8, 384, plan.DtypeINT4
	s.Flags = mmoe.FlagScaleG32
	return &q
}

// GIVEN SGLang's Marlin host code (moe_wna16_marlin.cuh:140-151, 654-659)
// WHEN Kimi-K2.5's w13 (n 512, k 7168) runs at decode sizes and at prefill sizes
// THEN the tile is always one of SGLang's two configurations for its thread_m_blocks, the resident
// CTAs are never cut to the work while thread_m_blocks is 1 (vLLM cuts them), and the block size is
// fused_marlin_moe's (non-decreasing in the tokens, 8..64); every launch states SGLang's classic
// stripe partition (jit marlin_template.h:482-505@c4af57ff), not vLLM's DP + two-tile SK.
func TestMarlinFollowsSGLangsHostCode(t *testing.T) {
	prevB := int64(0)
	for _, tok := range []int64{1, 2, 4, 16, 64, 345, 346, 1024, 8192} {
		in := choose(t, marlin, marlinQuery(tok, 512, 7168))
		if in.Config&mmoe.MarlinClassicStripes == 0 {
			t.Fatalf("%d tokens: config %#x does not state the classic stripes", tok, in.Config)
		}
		b := int64(in.Tile[0])
		if b < prevB || b < 8 || b > 64 {
			t.Fatalf("%d tokens: block %d after %d", tok, b, prevB)
		}
		prevB = b
		c := ThreadConfig{K: int64(in.Tile[2]), N: int64(in.Tile[1]), Threads: int64(in.Warps) * 32}
		table := smallBatch
		if (b+15)/16 > 1 {
			table = largeBatch
		}
		found := false
		for _, x := range table {
			found = found || x == c
		}
		if !found {
			t.Fatalf("%d tokens: thread config %+v is not in SGLang's table %v", tok, c, table)
		}
	}
	// At one token w13's work (512/128 · 8 · 4 = 128 CTAs) is under one wave, which vLLM cuts to; SGLang keeps
	// the register- and shared-memory-limited count.
	e, err := MarlinExec(8, 512, 7168, 8, 4, 32, h200SMs, smemOptinSM90, func(ThreadConfig) int64 { return marlinRegsEstimated })
	if err != nil {
		t.Fatal(err)
	}
	if e.BlocksPerSM <= 1 {
		t.Fatalf("thread_m_blocks 1 was cut to %d CTAs per SM", e.BlocksPerSM)
	}
	// SGLang's tables have no 64-wide N tile: a GEMM whose N only a 64-wide tile divides has no configuration.
	if _, err := MarlinExec(8, 576, 7168, 8, 4, 32, h200SMs, smemOptinSM90, func(ThreadConfig) int64 { return marlinRegsEstimated }); err == nil {
		t.Fatal("n 576 found a configuration; SGLang has no 64-wide N tile")
	}
	if b := BlockSizeM(345, 8, 384); b != 8 {
		t.Fatalf("BlockSizeM(345) = %d, want 8 (10·345·8 < 9·384·8)", b)
	}
	if b := BlockSizeM(346, 8, 384); b != 16 {
		t.Fatalf("BlockSizeM(346) = %d, want 16", b)
	}
}

// GIVEN SGLang's MXFP4 method on Marlin (mxfp4.py:359, 610-635, 1488-1508@c4af57ff): the same JIT kernel
// over float4_e2m1f weights with e8m0 scales in groups of 32
// WHEN an MXFP4 grouped GEMM reaches the JIT row, at a prefill and at SG's sm90 special shape
// THEN it gets the int4 path's configuration (4 bits, group 32, the same tables, the classic stripes),
// except DeepSeek-V4.1's TP8 gate-up at one token, which runs 2 CTAs of {128, 64, 128} (SG :578-582);
// a weight that is neither int4 group 32 nor MXFP4 is refused.
func TestMarlinRunsSGLangsMXFP4Experts(t *testing.T) {
	for _, tok := range []int64{1, 64, 8192} {
		q := marlinQuery(tok, 2*256, 3072)
		qi := choose(t, marlin, q)
		q.Desc.Shape.In, q.Desc.Shape.Flags = plan.DtypeMXFP4, 0
		qm := choose(t, marlin, q)
		if qm != qi || qm.Config&mmoe.MarlinClassicStripes == 0 {
			t.Errorf("%d tokens: MXFP4 %+v, int4 %+v", tok, qm, qi)
		}
	}
	q := marlinQuery(1, 640, 5120)
	q.Desc.Shape.In, q.Desc.Shape.Flags, q.Desc.Shape.Batch = plan.DtypeMXFP4, 0, 6
	if in := choose(t, marlin, q); in.Tile[1] != 64 || in.Tile[2] != 128 || in.Warps != 4 || in.Algo != 2 {
		t.Errorf("SG's sm90 one-token shape: %+v, want 2 CTAs of {128, 64, 128}", in)
	}
	q.Desc.Shape.M = 2
	if in := choose(t, marlin, q); in.Tile[1] == 64 && in.Algo == 2 && in.Tile[2] == 128 {
		t.Errorf("two tokens took the one-token special case: %+v", in)
	}
	q.Desc.Shape.In = plan.DtypeFP8
	if _, err := marlin(q, nil); err == nil {
		t.Error("an fp8 weight was lowered on Marlin")
	}
}

// GIVEN SGLang's three block-FP8 linears on compute capability 10 (fp8_utils.py dispatch_w8a8_block_fp8_linear)
// WHEN their rows choose a kernel for a decode batch and a prompt
// THEN DeepGEMM's scales arrive packed, SGLang's CUTLASS build tiles 64 rows up to 128 tokens and 128 above on one SM, and
// FlashInfer's tile follows the ratio of N to K; a bf16 problem is refused by all.
func TestBlockFP8LinearRows(t *testing.T) {
	set := Set(ncclMarker).ByRow
	q := func(m, n, k int64) *dispatch.Query {
		var q dispatch.Query
		q.Desc.Kind = dispatch.ProblemGEMM
		q.Desc.Shape = motif.Shape{M: m, N: n, K: k, In: plan.DtypeFP8, Out: plan.DtypeBF16}
		q.Ctx.SMs = 148
		return &q
	}
	for _, c := range []struct {
		m    int64
		rows uint16
	}{{1, 64}, {128, 64}, {129, 128}, {8192, 128}} {
		if got := choose(t, set[RowBlockwise], q(c.m, 2048, 6144)); got.Kernel != gemm.KernelFP8Blockwise || got.Tile != [3]uint16{c.rows, 128, 128} {
			t.Errorf("cutlass at %d tokens: %+v", c.m, got)
		}
	}
	for _, c := range []struct {
		n, k   int64
		tokens uint16
	}{{8192, 256, 8}, {6144, 2048, 16}, {2048, 6144, 32}, {24576, 1024, 32}} {
		if got := choose(t, set[RowTRTLinear], q(4, c.n, c.k)); got.Kernel != gemm.KernelTRTLinear || got.Tile[1] != c.tokens {
			t.Errorf("trtllm N %d K %d: %+v", c.n, c.k, got)
		}
	}
	if got := choose(t, set[RowTritonMM], q(4, 576, 6144)); got.Kernel != gemm.KernelTritonFP8 {
		t.Errorf("triton: %+v", got)
	}
	for _, row := range []rules.RowKey{RowBlockwise, RowTRTLinear, RowTritonMM, RowFP4Linear} {
		p := q(4, 2048, 6144)
		p.Desc.Shape.In = plan.DtypeBF16
		if _, err := set[row](p, nil); err == nil {
			t.Errorf("%v priced bf16", row)
		}
	}
}

// GIVEN every kernel of compressed sparse attention, and the rows and problems its launches are stated on
// WHEN a launch names its kernel
// THEN that kernel runs, on every row, whatever else the problem's shape says.
func TestALaunchThatNamesItsKernelRunsIt(t *testing.T) {
	set := Set(ncclMarker).ByRow
	for k := csa.KernelHCPrenorm; k <= csa.KernelFP8BatchedGEMM; k++ {
		for row, kinds := range map[rules.RowKey][]dispatch.ProblemKind{
			RowJIT:      {dispatch.ProblemReduction, dispatch.ProblemElementwise},
			RowTritonEW: {dispatch.ProblemReduction, dispatch.ProblemElementwise},
			RowDeepGEMM: {dispatch.ProblemGEMM, dispatch.ProblemReduction},
			RowTileLang: {dispatch.ProblemElementwise},
			RowFlashMLA: {dispatch.ProblemElementwise},
		} {
			for _, kind := range kinds {
				for _, out := range []plan.Dtype{plan.DtypeBF16, plan.DtypeFP8} {
					var q dispatch.Query
					q.Desc.Kind = kind
					q.Desc.Shape = motif.Shape{M: 64, N: 128, K: 2, In: plan.DtypeBF16, Out: out, Flags: csa.Tag(k)}
					if got, err := set[row](&q, nil); err != nil || got.Instance().Kernel != k {
						t.Errorf("%v kind %d: a launch of kernel %d ran %d (%v)", row, kind, k, got.Instance().Kernel, err)
					}
				}
			}
		}
	}
}

// GIVEN TRT-LLM attention over the whole cache and over sliding windows, whose widths fill the bits another problem names
// its kernel in
// WHEN the kernel is chosen
// THEN the window changes what the kernel reads, never which kernel runs.
func TestWindowedAttentionRunsTheAttentionKernel(t *testing.T) {
	rule := Set(ncclMarker).ByRow[RowTRTAttention]
	q := dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemAttention, Shape: motif.Shape{Batch: 1, M: 4096, K: 4096, N: 64, Groups: 16<<16 | 2}}}
	whole := choose(t, rule, &q).Kernel
	for w := uint32(128); w <= 1<<15; w *= 2 {
		q.Desc.Shape.Flags = motifs.FlagWindowed | w<<motifs.WindowShift
		if k := choose(t, rule, &q).Kernel; k != whole {
			t.Errorf("a window of %d tokens runs kernel %d, the whole cache %d", w, k, whole)
		}
	}
}
