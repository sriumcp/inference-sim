package kernelmodel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// minimaxWithEnv is the TP 4 MiniMax-M2.5 deployment with env stated on its pool, under core.
func minimaxWithEnv(env, core string) string {
	doc := minimaxScenarioDoc
	if env != "" {
		doc = strings.Replace(doc, "block_size: 64,", "block_size: 64, env: {"+env+"},", 1)
	}
	if core != "layered" {
		doc = strings.Replace(doc, "pricing: {core: layered}\n", "", 1)
	}
	return doc
}

func tryOpen(t *testing.T, doc string) (*Model, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	return Open("s.yaml", r)
}

// linearRows is the rows every block-FP8 linear entry of the plan names, and whether ForwardRows lists row.
func linearRows(p *plan.PoolPlan) map[string]bool {
	out := map[string]bool{}
	for _, l := range p.Forward {
		if l.Role == plan.RoleLinear && l.Shape.Format.BlockElements == 128*128 {
			out[l.KernelImpl.Variant] = true
		}
	}
	return out
}

func listsRow(p *plan.PoolPlan, variant string) bool {
	for _, r := range p.ForwardRows {
		if r.Variant == variant {
			return true
		}
	}
	return false
}

// GIVEN MiniMax-M2.5 at TP 4 on H200 (block-FP8 qkv and o projections, N 4096 and 3072, K 3072 and 1536:
// every kernel can implement them)
// WHEN the pool states VLLM_USE_DEEP_GEMM and VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER as the InferenceX
// recipes do, in each combination
// THEN the linears name the first kernel vLLM's list supports (kernels/linear/__init__.py:528-540@3b3ffc97):
// FlashInfer's dynamic kernel with both on (the default), DeepGEMM with FlashInfer's off, CUTLASS
// blockwise with DeepGEMM off (whatever FlashInfer's says: the dynamic kernel needs DeepGEMM as its
// fallback); the CUTLASS plan lists the scaled_mm and group-quant rows; the layered prices differ
// between the three kernels; today's core prices every step the same whatever the two variables say
// (R10: they are read by the layered lowering only); and a value vLLM's int() refuses is refused.
// fp8BlockLinearRow also refuses a CUTLASS block linear of depth 16384, whose format has the per-channel
// format's size (TestTheBlockFP8CUTLASSLinearOfThePerChannelSizeIsRefused).
func TestTheBlockFP8LinearKernelFollowsTheEnv(t *testing.T) {
	steps := [][]ReqShape{uniformDecodes(5, 2000), uniformDecodes(64, 2000), prefills(1, 8192)} // 8192: an eager step whose device work, not its custom ops' Python, is critical
	price := func(m *Model) []int64 {
		var out []int64
		for _, s := range steps {
			out = append(out, m.StepTimeOfShapes(s))
		}
		return out
	}
	var today []int64
	seen := map[string][]int64{}
	for _, c := range []struct {
		env, row string
	}{
		{"", "fp8_blockscale_gemm_sm90[jit]"},
		{`VLLM_USE_DEEP_GEMM: "1", VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER: "1"`, "fp8_blockscale_gemm_sm90[jit]"},
		{`VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER: "0"`, "fp8_gemm_nt[jit]"},
		{`VLLM_USE_DEEP_GEMM: "0"`, "_C.cutlass_scaled_mm"},
		{`VLLM_USE_DEEP_GEMM: "0", VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER: "0"`, "_C.cutlass_scaled_mm"},
	} {
		m := openEP(t, minimaxWithEnv(c.env, "layered"))
		low := m.Lowered()
		rows := linearRows(&low.Plan)
		if len(rows) != 1 || !rows[c.row] {
			t.Errorf("env {%s}: linears name %v, want %s", c.env, rows, c.row)
		}
		if c.row == "_C.cutlass_scaled_mm" && (!listsRow(&low.Plan, "_C.cutlass_scaled_mm") || !listsRow(&low.Plan, "_C.per_token_group_fp8_quant")) {
			t.Errorf("env {%s}: ForwardRows %v lack the CUTLASS path's rows", c.env, low.Plan.ForwardRows)
		}
		p := price(m)
		if prev, ok := seen[c.row]; ok {
			for i := range p {
				if p[i] != prev[i] {
					t.Errorf("env {%s}: step %d priced %d, the same kernel elsewhere %d", c.env, i, p[i], prev[i])
				}
			}
		}
		seen[c.row] = p
		st := price(openEP(t, minimaxWithEnv(c.env, "standard")))
		if today == nil {
			today = st
		}
		for i := range st {
			if st[i] != today[i] {
				t.Errorf("env {%s}: today's core prices step %d at %d, without the env %d", c.env, i, st[i], today[i])
			}
		}
	}
	fi, dg, cu := seen["fp8_blockscale_gemm_sm90[jit]"], seen["fp8_gemm_nt[jit]"], seen["_C.cutlass_scaled_mm"]
	for i := range steps {
		if cu[i] == fi[i] || cu[i] == dg[i] {
			t.Errorf("step %d: CUTLASS %d, FlashInfer %d, DeepGEMM %d: the kernel does not reach the price", i, cu[i], fi[i], dg[i])
		}
	}
	if _, err := tryOpen(t, minimaxWithEnv(`VLLM_USE_DEEP_GEMM: "off"`, "layered")); err == nil || !strings.Contains(err.Error(), "VLLM_USE_DEEP_GEMM") {
		t.Errorf("a non-integer VLLM_USE_DEEP_GEMM: %v, want a refusal naming it", err)
	}
}
