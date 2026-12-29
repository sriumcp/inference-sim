// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// m3HopperDoc is a MiniMax-M3 checkpoint on eight H200s at the pin.
func m3HopperDoc(checkpoint string, tp int, engine string) string {
	return fmt.Sprintf(`kind: Scenario
name: m3
model: %s
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: m3
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: 1}
    engine: {max_model_len: 65536, block_size: 128, max_num_batched_tokens: 8192%s}
`, checkpoint, tp, engine)
}

// GIVEN MiniMax-M3 on eight H200s at the pin, bf16 or MXFP8, three layers of dense attention and MLP before 57 sparse ones
// WHEN vLLM's forward is lowered
// THEN every layer runs its two attention products and both fused all-reduces; the first three attend on FlashAttention and
// the others on the tiled Triton kernels, with 8 query heads over one key head; the linears and the experts run on cuBLAS and
// FlashInfer's CuTe DSL MoE over bf16 weights and on Marlin's kernels over MXFP8 ones, sharded over the eight ranks.
func TestLayeredM3OnHopperLaunchesEachLayer(t *testing.T) {
	for checkpoint, want := range map[string]struct {
		linear, experts string
		bits            int
	}{"minimax-m3": {"cublasLtMatmul[precompiled]", "cute_dsl_fused_moe_bf16[cute-dsl]", 16}, "minimax-m3-mxfp8": {"_C.gptq_marlin_gemm", "_moe_C.moe_wna16_marlin_gemm[ptx-jit]", 8}} {
		p := openEP(t, m3HopperDoc(checkpoint, 8, "")).Lowered().Plan
		type tally struct{ linear, reduce, fa3, sparse, mlp, experts, gate int }
		per := map[int]*tally{}
		for _, l := range p.Forward {
			k := per[l.Layer]
			if k == nil {
				k = &tally{}
				per[l.Layer] = k
			}
			switch l.Role {
			case plan.RoleLinear, plan.RoleGatedMLP:
				if l.KernelImpl.Variant != want.linear || int(l.Shape.Format.PayloadBits) != want.bits {
					t.Errorf("%s layer %d: a linear on %s of %v bits", checkpoint, l.Layer, l.KernelImpl.Variant, l.Shape.Format.PayloadBits)
				}
				if l.Role == plan.RoleLinear {
					k.linear++
				} else {
					k.mlp++
				}
			case plan.RoleAllReduceNorm:
				k.reduce++
			case plan.RoleAttention:
				k.fa3++
			case plan.RoleGateFP32:
				k.gate++
			case plan.RoleBlockSparseAttention:
				k.sparse++
				if s := l.Shape; s.Heads != 8 || s.KVHeads != 1 || s.K != 256 || s.M != shapeflag.TritonBlocks|shapeflag.TritonTiled {
					t.Errorf("%s layer %d: block-sparse attention %+v", checkpoint, l.Layer, s)
				}
			case plan.RoleExperts:
				k.experts++
				if l.KernelImpl.Variant != want.experts || l.Shape.N != 384 || l.Shape.Experts != 128 || l.Shape.M != 4 {
					t.Errorf("%s layer %d: experts on %s, %+v", checkpoint, l.Layer, l.KernelImpl.Variant, l.Shape)
				}
			}
		}
		for i := range 60 {
			w := tally{linear: 2, reduce: 2, sparse: 1, mlp: 1, experts: 1, gate: 1}
			if i < 3 {
				w = tally{linear: 2, reduce: 2, fa3: 1, mlp: 1}
			}
			if *per[i] != w {
				t.Errorf("%s layer %d: %+v, want %+v", checkpoint, i, *per[i], w)
			}
		}
	}
}

// GIVEN MiniMax-M3 on eight H200s
// WHEN steps of prompts and of decodes grow
// THEN no step costs less than a smaller one, a prompt's cost stays under that of its halves in two steps, and more contexts of
// one length cost at least the bytes they read at the published bandwidth.
func TestLayeredM3OnHopperStepsGrowWithTheirRows(t *testing.T) {
	m := openEP(t, m3HopperDoc("minimax-m3", 8, ""))
	step := func(reqs ...kernel.ReqShape) float64 {
		return m.Kernel().StepTime(kernel.Batch{Reqs: reqs, DecodeThreshold: 1}).Overlap.Seconds()
	}
	last := 0.0
	for _, n := range []int{64, 512, 2048, 4096, 8192} {
		one, half := step(kernel.ReqShape{Scheduled: n, PromptLen: n}), step(kernel.ReqShape{Scheduled: n / 2, PromptLen: n})
		if one < last || one > 2*half {
			t.Errorf("a prompt of %d tokens takes %g s, the shorter one %g, its half %g", n, one, last, half)
		}
		last = one
	}
	decodes := func(n, ctx int) []kernel.ReqShape {
		var rs []kernel.ReqShape
		for range n {
			rs = append(rs, kernel.ReqShape{Scheduled: 1, Computed: ctx, PromptLen: ctx})
		}
		return rs
	}
	last = 0
	for _, n := range []int{1, 16, 64, 256} {
		at := step(decodes(n, 60000)...)
		// Each request reads 16 blocks of 128 keys and values of 128 bf16, and its index keys, in 57 layers.
		read := float64(n) * 57 * (16*128*2*128*2 + 60000*128*2)
		if at < last || at < read/4.8e12 {
			t.Errorf("%d decodes take %g s, fewer %g, and read %g bytes", n, at, last, read)
		}
		last = at
	}
}

// GIVEN settings of the deployment whose launches on compute capability 9.0 were not read
// WHEN the forward is lowered
// THEN it is refused, naming the setting.
func TestLayeredM3OnHopperRefusesWhatWasNotRead(t *testing.T) {
	for engine, named := range map[string]string{
		", kv_cache_dtype: fp8, attention_config: {indexer_kv_dtype: fp8}": "MSA",
		", cpu_offload_gb: 26":             "cpu_offload_gb",
		", attention_backend: TRITON_ATTN": "TRITON_ATTN",
		", moe_backend: triton":            "moe_backend",
	} {
		err := openErr(t, m3HopperDoc("minimax-m3", 8, engine))
		if err == nil || !strings.Contains(err.Error(), named) {
			t.Errorf("%s: %v, want a refusal that names %s", engine, err, named)
		}
	}
}
