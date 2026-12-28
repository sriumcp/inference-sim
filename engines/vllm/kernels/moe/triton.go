// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports the launch configuration of vLLM's TritonExperts (moe_backend triton, block-FP8 weights) as open
// selectors, cited at vLLM@3b3ffc97 (round 3: breadth/lower_moe.py lower_triton, triton_cfg, _default_cfg and
// the fp8 refinement block, at 88021c79a).

package moe

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// RowTriton is the Triton MoE kernels of the vLLM tree (engines/vllm/kernel_impls_layered.json).
var RowTriton = rules.RowKey{Library: "vllm-csrc", Variant: "triton.moe[jit]"}

// TunedTile is one entry of a tuned fused_moe config file: the batch size it was tuned at and the launch.
type TunedTile struct{ M, BM, BN, BK, Warps, Stages int64 }

// TritonConfig is the fused_moe_kernel launch a GEMM runs: the tile, warps and stages, and whether it is the
// down (w2) GEMM. It keys the kernel's compiled facts (constexprs, not the shape, fix them).
type TritonConfig struct {
	BM, BN, BK, Warps, Stages int64
	Down                      bool
}

// ConfigFileName is get_config_file_name (fused_moe.py:1275-1287@3b3ffc97) on an H200: E, N (w2's input
// width: the per-rank intermediate), the dtype selector and the block shape without spaces.
func ConfigFileName(e, n int64, dtype string, block [2]int64) string {
	s := fmt.Sprintf("E=%d,N=%d,device_name=NVIDIA_H200", e, n)
	if dtype != "" {
		s += ",dtype=" + dtype
	}
	if block[0] > 0 && block[1] > 0 {
		s += fmt.Sprintf(",block_shape=[%d,%d]", block[0], block[1])
	}
	return s + ".json"
}

// DefaultConfigFP8Block is get_default_config for fp8_w8a8 with a block shape on CUDA (fused_moe.py:1485-1530
// @3b3ffc97): BLOCK_SIZE_M 16 up to 64 tokens else 64; BLOCK_SIZE_N 64 with 4 stages (M <= 4) or 3 (M <= 8)
// when M <= 8 and the block's N edge is a multiple of 64, else the block's N edge with 3 stages; BLOCK_SIZE_K
// the block's K edge; 4 warps.
func DefaultConfigFP8Block(m int64, block [2]int64) TunedTile {
	c := TunedTile{M: m, BN: block[0], BK: block[1], Warps: 4, Stages: 3, BM: 64}
	if m <= 64 {
		c.BM = 16
	}
	if m <= 8 && block[0]%64 == 0 {
		c.BN = 64
		if m <= 4 {
			c.Stages = 4
		}
	}
	return c
}

// Nearest is the entry of a tuned file for m: the key closest to m, the smaller on a tie (Python's min over
// the keys in file order, fused_moe.py:1625-1627@3b3ffc97; the files list their keys ascending).
func Nearest(tiles []TunedTile, m int64) TunedTile {
	best := tiles[0]
	for _, t := range tiles[1:] {
		if absInt(t.M-m) < absInt(best.M-m) {
			best = t
		}
	}
	return best
}

func absInt(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// RefinedBlock is refine_fp8_moe_block_shape (oracle/fp8.py:317-344@3b3ffc97) for a 128 x 128 checkpoint
// block: when the per-rank intermediate is not a multiple of the block the
// scales are refined to gcd(128, 128, intermediate, hidden) if that is at least 32; else 128 (no refinement)
// and ok is false when no refinement fits.
func RefinedBlock(intermediate, hidden int64) (edge int64, ok bool) {
	const b = 128 // block_n == block_k: the TP > 1 condition on block_k is the same test
	if intermediate%b == 0 {
		return b, true
	}
	g := gcd(gcd(b, intermediate), hidden)
	if g < 32 {
		return b, false
	}
	return g, true
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// SelectTritonConfig is try_get_optimal_moe_config (fused_moe.py:1594-1659@3b3ffc97) for fp8_w8a8 with a square
// block edge on an H200: the tuned file E=<experts>,N=<intermediate>,...,dtype=fp8_w8a8,block_shape=[edge,edge]
// and its entry nearest the token count, else get_default_config; the source names the file or "default". The
// same config runs both GEMMs, but where the second reads sorted rows (sortedDown).
// BLOCK_SIZE_K is capped at the block edge for block-FP8 (round 3: min(BK, 128)).
func SelectTritonConfig(tokens, experts, intermediate, edge int64) (TunedTile, string) {
	t := tunedFor(experts, intermediate, edge)
	if t.tiles != nil {
		c := Nearest(t.tiles, tokens)
		c.BK = min(c.BK, edge)
		return c, t.name
	}
	return DefaultConfigFP8Block(tokens, [2]int64{edge, edge}), "default"
}

// sortedDown is where TritonExperts runs its second GEMM over the first one's rows as the experts sort them, loaded with TMA
// (triton_moe.py:458-498@3b3ffc97 use_sorted_a), and that GEMM's configuration: a _down.json exists for the (E, N), its
// entry nearest the tokens says USE_TMA, and the hidden size is at least 4096. The blocks of rows stay the first GEMM's. The
// kernel is fused_moe_kernel, whose tiles do the same work: only the loads differ (a stage fewer in flight, no gather).
func sortedDown(tokens, experts, intermediate, hidden, edge int64) (TunedTile, bool) {
	t := tunedFor(experts, intermediate, edge)
	if t.down == nil || edge != 128 || hidden < 4096 {
		return TunedTile{}, false
	}
	c := Nearest(t.down, tokens)
	return c, c.BM > 0
}

// SortedDownTokens is the range of token counts sortedDown holds in for experts experts of that intermediate and hidden size
// a rank, (0, 0) if none. There the activation between the two GEMMs and its fp8 conversion are one launch over the sorted
// rows (triton_moe.py:641-659 _silu_mul_quant_sorted_kernel).
func SortedDownTokens(experts, intermediate, hidden, edge int64) (from, to int64) {
	t := tunedFor(experts, intermediate, edge)
	if len(t.down) == 0 {
		return 0, 0
	}
	for m := int64(1); m <= t.down[len(t.down)-1].M; m++ {
		if _, ok := sortedDown(m, experts, intermediate, hidden, edge); ok {
			if from == 0 {
				from = m
			}
			to = m
		}
	}
	return from, to
}

// downUnsorted is the token counts at which a _down.json says USE_TMA false, which the generated table leaves out, in the
// files' order (vllm/model_executor/layers/fused_moe/configs@3b3ffc97).
var downUnsorted = map[string][]int64{
	"E=256,N=256,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128]_down.json": {512, 4096},
	"E=256,N=512,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128]_down.json": {512, 1023, 4096},
}

// tuned is what the config directory holds for one (E, N, block): the file's name, its tiles (nil: no
// file) and its _down.json's, those without USE_TMA with no block (nil: no file).
type tuned struct {
	name        string
	tiles, down []TunedTile
}

// tunedFiles remembers tunedFor ([3]int64 to tuned): a model asks a few keys.
var tunedFiles sync.Map

func tunedFor(experts, intermediate, edge int64) tuned {
	k := [3]int64{experts, intermediate, edge}
	if t, ok := tunedFiles.Load(k); ok {
		return t.(tuned)
	}
	t := tuned{name: ConfigFileName(experts, intermediate, "fp8_w8a8", [2]int64{edge, edge})}
	t.tiles = tunedH200[t.name]
	down := strings.TrimSuffix(t.name, ".json") + "_down.json"
	if tiles, ok := tunedH200[down]; ok {
		t.down = append(t.down, tiles...)
		for _, m := range downUnsorted[down] {
			t.down = append(t.down, TunedTile{M: m})
		}
		sort.Slice(t.down, func(i, j int) bool { return t.down[i].M < t.down[j].M })
	}
	tunedFiles.Store(k, t)
	return t
}

// TritonConfigID is the Layer 2 key of a fused_moe_kernel configuration.
func TritonConfigID(c TritonConfig) facts.ConfigID {
	d := uint32(0)
	if c.Down {
		d = 1
	}
	lg := func(x int64) uint32 { return uint32(math.Log2(float64(x))) }
	return facts.ConfigID(d<<28 | lg(c.BM)<<20 | lg(c.BN)<<14 | lg(c.BK)<<8 | lg(c.Warps)<<4 | uint32(c.Stages))
}

func triton(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGroupedGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
	}
	edge := mm.BlockOf(s.Flags)
	if s.In != plan.DtypeFP8 || edge <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: weight %q with block %d not lowered (block-FP8 only)", q.Row, s.In, edge)
	}
	inter := s.K
	hidden := s.N
	if s.Flags&mm.FlagDown == 0 {
		inter, hidden = s.N/2, s.K
	}
	c, _ := SelectTritonConfig(max(s.M, 1), s.Groups, inter, edge)
	if d, sorted := sortedDown(max(s.M, 1), s.Groups, inter, hidden, edge); sorted && s.Flags&mm.FlagDown != 0 {
		d.BM = c.BM
		c = d
	}
	tc := TritonConfig{BM: c.BM, BN: c.BN, BK: c.BK, Warps: c.Warps, Stages: c.Stages, Down: s.Flags&mm.FlagDown != 0}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFusedMoE, Config: TritonConfigID(tc),
		Tile: [3]uint16{uint16(c.BM), uint16(c.BN), uint16(c.BK)}, Warps: uint8(c.Warps), Stages: uint8(c.Stages), Split: 1}), nil
}

// tritonRouting is the routing row's rule with the Triton path's kernels: a reduction flagged FlagBias is
// topk_sigmoid; a scan flagged FlagTriton is moe_align_block_size at the Triton config's BLOCK_SIZE_M (shape N
// the per-rank intermediate, BlockFlags the weights' block); an elementwise problem is moe_sum, a streaming
// reduction (ops.moe_sum, csrc/moe/moe_align_sum_kernels.cu:830-930@3b3ffc97) priced by the shared elementwise
// convention. Every other problem goes to the Marlin path's routing rule unchanged.
func tritonRouting(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	switch {
	case q.Desc.Kind == dispatch.ProblemReduction && s.Flags&mm.FlagBias != 0:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelTopkSigmoid}), nil
	case q.Desc.Kind == dispatch.ProblemScan && s.Flags&mm.FlagTriton != 0:
		edge := mm.BlockOf(s.Flags)
		if edge <= 0 || s.N <= 0 {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: Triton alignment states no block or intermediate", q.Row)
		}
		c, _ := SelectTritonConfig(max(s.M, 1), s.Groups, s.N, edge)
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelMoeAlign, Tile: [3]uint16{uint16(c.BM), 0, 0}}), nil
	case q.Desc.Kind == dispatch.ProblemElementwise:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelStream}), nil
	}
	return routing(q, env)
}

// compiledKernel is one configuration's compiled facts (triton_tables.go): registers, shared memory, the MMA
// kind and the k-loop's SASS instructions by issue pipe.
type compiledKernel struct {
	regs, smem                            uint32
	mmaSync                               bool
	mma, fp32, lds, sts, ldg, sync, other uint32
}

// tritonFacts is the Layer 2 answer for a fused_moe_kernel key: the compiled facts of its configuration
// (vLLM 0.30's fused_moe_kernel built by Triton 3.7.1 for sm_90a, round 3's _jit_moe_facts for the pin: a
// proxy of the pin's build, whose source and compiler differ), else round 3's estimates (zero facts: the
// motif's rule-of-thumb registers and shared memory).
func tritonFacts(k facts.Key) facts.KernelFacts {
	for c, f := range compiledFusedMoE {
		if TritonConfigID(c) != k.Config {
			continue
		}
		var out facts.KernelFacts
		out.Regs, out.Smem, out.Threads, out.Stages = f.regs, f.smem, uint32(c.Warps*32), uint32(c.Stages)
		out.MMA = facts.MMAWGMMA
		if f.mmaSync {
			out.MMA = facts.MMAMMASync
		}
		out.Insts[facts.InstMMA], out.Insts[facts.InstFMA] = f.mma, f.fp32
		out.Insts[facts.InstLDS], out.Insts[facts.InstSTS], out.Insts[facts.InstLDG] = f.lds, f.sts, f.ldg
		out.Insts[facts.InstBarrier], out.Insts[facts.InstOther] = f.sync, f.other
		return out
	}
	return facts.KernelFacts{}
}

// TritonRules is the Triton path's rules: the fused_moe_kernel row and the routing row extended with the Triton
// path's kernels (the Marlin path's routing problems answered as before). Rules includes both.
func TritonRules() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{RowTriton: triton, RowRouting: tritonRouting}}
}

// TunedFiles is the names of the tuned H200 config files the selection reads, sorted.
func TunedFiles() []string {
	out := make([]string, 0, len(tunedH200))
	for n := range tunedH200 {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
