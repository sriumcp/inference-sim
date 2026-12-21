package cmd

// Start-up-only facts (DESIGN_R4 8.5.2, class irrelevant): a run fact whose only effect is on
// what the engine does before it serves, decided per cell by code analysis at the pin. A fact
// is irrelevant only where the analysis shows the timed requests run the same kernels either
// way; elsewhere its entry keeps the translator's class.

import (
	"strconv"
	"strings"

	"github.com/inference-sim/inference-sim/sim/score"
	specmodel "github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// deepGEMMWarmupMegaArchs are the architectures whose MoE or attention the DeepGEMM warm-up
// targets without a 128x128 block-FP8 weight: the mega-MoE modules and DeepSeek-V4's fp8_einsum
// o_proj (vllm/model_executor/warmup/deep_gemm_warmup.py:172-195, 255-288@3b3ffc97).
var deepGEMMWarmupMegaArchs = []string{"DeepseekV4", "DeepseekV41", "Qwen4Exp", "KimiK3", "MiniMaxM3", "Glm5Next"}

// deepGEMMBlock is DeepGEMM's contiguous-layout alignment, the only weight block the warm-up's
// linear and grouped-MoE targets accept (deep_gemm_warmup.py:141, 159-162@3b3ffc97): 128 x 128.
const deepGEMMBlock = 128 * 128

// hasBlockFP8 reports whether any weight node of the graph is FP8 with a 128x128 scale block,
// each node's dtype and scale falling back to the global ones.
func hasBlockFP8(g *specmodel.Graph) bool {
	block := func(d specmodel.DType, s *specmodel.WeightScale) bool {
		if d == "" {
			d = g.Global.WeightDType
		}
		if s == nil {
			s = g.Global.WeightScale
		}
		return strings.HasPrefix(string(d), "fp8") && s != nil && s.Elements == deepGEMMBlock
	}
	var nodes []specmodel.Node
	nodes = append(nodes, g.Embedding...)
	for _, k := range g.LayerKinds {
		nodes = append(nodes, k.Nodes...)
	}
	nodes = append(nodes, g.Head...)
	for _, n := range nodes {
		if block(n.WeightDType, n.WeightScale) {
			return true
		}
	}
	return len(nodes) == 0 && block("", nil)
}

// deepGEMMWarmupIdle says why the DeepGEMM warm-up compiles nothing for the cell, or "" when it
// may. The warm-up runs at start-up, in compile_or_warm_up_model before CUDA-graph capture
// (vllm/v1/worker/gpu_worker.py:1097-1101, model_executor/warmup/kernel_warmup.py:373-382); it
// only pre-compiles (JIT) DeepGEMM kernels, so VLLM_DEEP_GEMM_WARMUP changes the timed steps
// only through a kernel left to compile at first use. Where the warm-up has no target, every
// value of the variable runs the same steps.
func (c *scoreCell) deepGEMMWarmupIdle() string {
	if v, ok := c.Env["VLLM_USE_DEEP_GEMM"]; ok {
		if s := strings.ToLower(score.Text(v)); s == "0" || s == "false" {
			return "the run sets VLLM_USE_DEEP_GEMM=0, so the warm-up never runs (kernel_warmup.py:374-376, utils/deep_gemm.py:170-172@3b3ffc97)"
		}
	}
	d, err := runData()
	if err != nil {
		return ""
	}
	g, err := d.Model(c.Model)
	if err != nil || g == nil {
		return ""
	}
	if hasBlockFP8(g) {
		return ""
	}
	for _, a := range deepGEMMWarmupMegaArchs {
		if strings.HasPrefix(g.Global.Architecture, a) {
			return ""
		}
	}
	return "the model (" + g.Global.Architecture + ") has no 128x128 block-FP8 weight and no mega-MoE or fp8_einsum layer, " +
		"so the warm-up has no target: its linear and grouped-MoE targets need FP8 weights in 128x128 blocks " +
		"(deep_gemm_warmup.py:132-168@3b3ffc97), its other targets are the mega-MoE and DeepSeek-V4 einsum layers (:172-195, :255-288)"
}

// benchWarmupCoversJIT says why a first-use DeepGEMM JIT compile cannot reach the reported
// value of a vLLM CI perf-eval cell, or "" when the cell's own workload does not show it. The
// run sets VLLM_DEEP_GEMM_WARMUP=skip for the whole H200 profile (vllm-project/perf-eval
// a685abb lib/gpu_profiles.yaml:8-11), and its workload YAML states num_warmups and
// repetitions, which the cell records. A compile is once per kernel key per server process
// (the key holds the M-dependent tile config, so a new M bucket can compile after start-up):
//   - `vllm bench serve --num-warmups W` sends W unique-salt requests of the run's shape at
//     max_concurrency before every repetition (vllm/benchmarks/serve.py:982-1018@3b3ffc97), so
//     with W >= concurrency every slot fills: the saturated mixed steps, the decode ramp and
//     the tail run inside the warm-up (decode steps are CUDA-graph captured at start-up);
//   - what the warm-up cannot show is a partial-chunk M seen first in rep 1's closed-loop
//     steady state; that compile lands in rep 1, and the reported value is the per-metric
//     MEDIAN of >= 3 repetitions on one server (lib/run_vllm_bench.sh:202-231,
//     lib/aggregate_perf.py:47), which one contaminated repetition cannot move outside the
//     other two. Residual, stated: a key first met in rep 2 as well (a prefix-hit step shape
//     rep 1 never ran) would contaminate two repetitions; the analysis assumes none does.
//
// A cell that does not state W >= concurrency and >= 3 repetitions keeps the fact blocking.
func (c *scoreCell) benchWarmupCoversJIT() string {
	if score.BaseSource(c.Measured.Source) != score.SourceVLLMCI || c.protocol() != protoRepetitions {
		return ""
	}
	if c.NumWarmups <= 0 || c.NumWarmups < c.Concurrency || c.Repetitions < 3 {
		return ""
	}
	return "its own workload states num_warmups=" + strconv.Itoa(c.NumWarmups) + " >= concurrency " + strconv.Itoa(c.Concurrency) +
		" and repetitions=" + strconv.Itoa(c.Repetitions) + " (perf-eval a685abb workloads/*_h200.yaml vllm_bench.configs; `--num-warmups` runs before each " +
		"repetition: serve.py:982-1018@3b3ffc97), so every warm-up shape compiles before the timed phase and a compile left to rep 1 cannot move " +
		"the per-metric median of the repetitions (lib/aggregate_perf.py:47)"
}

// classifyStartupFacts reclassifies the cell's start-up-only facts as irrelevant where the
// analysis holds. Only an entry the translator left unexpressible is changed.
func (c *scoreCell) classifyStartupFacts(d *score.Diff) {
	for i := range d.Entries {
		e := &d.Entries[i]
		if e.Key == "env.TRITON_PTXAS_PATH" && e.Blocks() && c.Engine == "vllm" {
			e.Reason = "kept unscorable: it names the ptxas Triton compiles PTX to SASS with (triton third_party/nvidia/backend/compiler.py get_ptxas -> knobs.nvidia.ptxas, " +
				"python/triton/knobs.py:491), which can change the SASS (register allocation). The run's /usr/local/cuda/bin/ptxas is its image's CUDA toolkit " +
				"(vLLM docker/Dockerfile CUDA_VERSION=13.2.1 at 3b3ffc97) and no log of the run states its version, while BLIS's compiled Triton facts are Triton 3.7.1's " +
				"bundled ptxas 12.8.93 (cmake/nvidia-toolchain-version.json): equality with the pinned ptxas cannot be shown"
			continue
		}
		if e.Key != "env.VLLM_DEEP_GEMM_WARMUP" || e.Class != score.ClassUnexpressible || c.Engine != "vllm" {
			continue
		}
		why := c.deepGEMMWarmupIdle()
		if why == "" {
			if w := c.benchWarmupCoversJIT(); w != "" {
				e.Class, e.Gap = score.ClassIrrelevant, ""
				e.Reason = "'skip' leaves a DeepGEMM kernel to JIT-compile at first use (kernel_warmup.py:373-382, deep_gemm_warmup.py:206-214@3b3ffc97), " +
					"and " + w
				continue
			}
			e.Reason += "; the warm-up has targets in this model, so 'skip' can leave a DeepGEMM kernel to JIT-compile inside a timed phase, " +
				"and no server log of a CI perf-eval run exists to show whether it did (perf-eval lib/ingest_perf.py ingests benchmark metrics only)"
			e.Gap = "a first-use JIT compile in the timed phase (BLIS prices compiled kernels only)"
			continue
		}
		e.Class, e.Gap = score.ClassIrrelevant, ""
		e.Reason = "start-up only: the DeepGEMM warm-up JIT-compiles kernels before the server serves (gpu_worker.py:1097-1101, kernel_warmup.py:373-382@3b3ffc97), and " + why
	}
}
