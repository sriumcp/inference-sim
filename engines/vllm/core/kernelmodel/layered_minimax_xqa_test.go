package kernelmodel

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/xqa"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// GIVEN MiniMax-M2.5 at TP 4 on H200 stating attention_backend FLASHINFER and an fp8 cache (16-token pages,
// max_model_len 9472), and the same deployment on FA3
// WHEN the engine lowers and prices it
// THEN every attention entry runs XQA and every KV write stores 8 bits; the library options carry the block
// table's tiles, ceil(9472/64) = 148 (and none on FA3); and (the cache's bytes) a long-context decode step,
// whose KV reads dominate, prices below the bf16-cache FA3 step.
func TestMiniMaxFlashInferDecodesOnXQA(t *testing.T) {
	base := strings.ReplaceAll(minimaxScenarioDoc, "max_model_len: 131072, moe_backend: triton, block_size: 64,\n      override_generation_config: {temperature: 0.7, top_k: 40, top_p: 0.95}}",
		"max_model_len: 9472, moe_backend: triton, block_size: 16%s}")
	fi := openDoc(t, strings.Replace(base, "%s", ", attention_backend: FLASHINFER, kv_cache_dtype: fp8", 1), true)
	fa := openDoc(t, strings.Replace(base, "%s", "", 1), true)
	low := fi.Lowered()
	p := &low.Plan
	var att, kvw int
	for i := range p.Forward {
		l := &p.Forward[i]
		switch l.Role {
		case plan.RoleAttention:
			att++
			if l.KernelImpl.Library != xqa.Library || l.KernelImpl.Variant != xqa.Variant || l.Shape.Dtype != plan.DtypeFP8 {
				t.Fatalf("attention entry %d: %s %s %s", i, l.KernelImpl.Library, l.KernelImpl.Variant, l.Shape.Dtype)
			}
		case plan.RoleKVWrite:
			kvw++
			if l.Shape.Format.PayloadBits != 8 {
				t.Fatalf("KV write %d: %+v", i, l.Shape.Format)
			}
		}
	}
	if att != 62 || kvw != 62 {
		t.Fatalf("%d attention entries, %d KV writes; want 62 each", att, kvw)
	}
	if got := options(p) >> xqa.OptionTilesShift & xqa.OptionTilesMask; got != 148 {
		t.Errorf("tiles %d, want 148", got)
	}
	faLow := fa.Lowered()
	if got := options(&faLow.Plan) >> xqa.OptionTilesShift; got != 0 {
		t.Errorf("FA3 plan carries tiles %d", got)
	}
	b := kernel.Batch{Reqs: uniformDecodes(64, 8700)}
	if x, y := fi.Kernel().StepTime(b).Overlap, fa.Kernel().StepTime(b).Overlap; x >= y {
		t.Errorf("64 decodes at 8700 keys: XQA step %v, FA3 bf16 step %v", x, y)
	}
}

// GIVEN the same two MiniMax-M2.5 TP4 deployments (FLASHINFER with an fp8 cache, and FA3), on piecewise graphs
// WHEN the engine lowers them
// THEN the FlashInfer plan charges each attention layer FlashInfer's own split-op count (attrib/
// host_counts_l6.json attn.forward_flashinfer_xqa: 3 dispatches, 60 metadata or view bindings, 61 frames)
// and the FA3 plan keeps the FA pair; both replay one piece per layer plus one (a layer's KV update and
// attention are one split group, compilation/backends.py:562-573@3b3ffc97) with 1 op and 10 frames of glue
// each (cuda_graph.py:234-370); and, the counts being
// larger, a one-request piecewise decode, where the host binds, prices above the FA3 step.
func TestMiniMaxXQAChargesFlashInfersHostCount(t *testing.T) {
	base := strings.ReplaceAll(minimaxScenarioDoc, "max_model_len: 131072, moe_backend: triton, block_size: 64,\n      override_generation_config: {temperature: 0.7, top_k: 40, top_p: 0.95}}",
		"max_model_len: 9472, moe_backend: triton, block_size: 16, compilation_config: {cudagraph_mode: PIECEWISE}%s}")
	fi := openDoc(t, strings.Replace(base, "%s", ", attention_backend: FLASHINFER, kv_cache_dtype: fp8", 1), true)
	fa := openDoc(t, strings.Replace(base, "%s", "", 1), true)
	fiLow, faLow := fi.Lowered(), fa.Lowered()
	x, y := fiLow.Plan.HostActions, faLow.Plan.HostActions
	if want := (plan.HostCount{Ops: 3, Views: 60, Frames: 61}); x.EagerAttention != want {
		t.Errorf("FlashInfer XQA eager attention %+v, want %+v", x.EagerAttention, want)
	}
	if want := (plan.HostCount{Ops: 4, Views: 16, Frames: 38}); y.EagerAttention != want {
		t.Errorf("FA3 eager attention %+v, want the FA pair %+v", y.EagerAttention, want)
	}
	for _, a := range []plan.HostActions{x, y} {
		if a.Pieces != 62+1 {
			t.Errorf("%d pieces, want 62 layers + 1", a.Pieces)
		}
		if want := (plan.HostCount{Ops: 1, Frames: 10}); a.PieceGlue != want {
			t.Errorf("piece glue %+v, want %+v (host_counts_l6.json piecewise.piece_glue)", a.PieceGlue, want)
		}
	}
	b := kernel.Batch{Reqs: uniformDecodes(1, 1100)}
	if p, q := fi.Kernel().StepTime(b).Overlap, fa.Kernel().StepTime(b).Overlap; p <= q {
		t.Errorf("one decode: XQA step %v, FA3 step %v; want the larger host count to price above", p, q)
	}
}
