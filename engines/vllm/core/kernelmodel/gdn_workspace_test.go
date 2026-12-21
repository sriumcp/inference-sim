package kernelmodel

import (
	"strconv"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
)

// gdnWorkspaceDoc is a Qwen3.5-family deployment at the pin, with prefix caching stated.
const gdnWorkspaceDoc = `kind: Scenario
name: gdnws
model: MODEL
engine: {kind: vllm}
cluster: {hardware: HW, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: gdnws
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: TP, pp: 1, dp: 1, enable_expert_parallel: EP}
    engine: {max_model_len: 8192, max_num_seqs: 256, max_num_batched_tokens: 8192, language_model_only: true,
      enable_prefix_caching: PC}
`

func gdnWorkspaceModel(t *testing.T, model, hw string, tp int, ep, prefix bool) *Model {
	t.Helper()
	return openEP(t, strings.NewReplacer("MODEL", model, "HW", hw, "TP", strconv.Itoa(tp),
		"EP", strconv.FormatBool(ep), "PC", strconv.FormatBool(prefix)).Replace(gdnWorkspaceDoc))
}

// GIVEN Qwen3.8-27B at TP 1 and Qwen3.5-397B-A17B-FP8 at TP 8 with expert parallelism, on H200 (SM90, so
// FlashInfer's GDN prefill and its checkpoint grid), at max_num_batched_tokens 8192, each with prefix
// caching on and off
// WHEN each deployment is opened and its KV budget derived
// THEN with prefix caching off no engine buffer is stated; with it on the stated engine buffers are the
// pin's checkpoint workspace, round_up(cdiv(8192, grid) x (value heads / tp) x 128 x 128 x 4, 256) with
// the grid the engine's block size (the mamba block under prefix caching), computed here from the
// spec (qwen_gdn_linear_attn.py:1152-1175, workspace.py:34,203-233@3b3ffc97); and the KV budget's fixed
// bytes carry it: the pool's allocatable bytes are the budget less every fixed term, the workspace
// among them, so the pool holds floor((budget - fixed) / page) blocks (#3175).
func TestGDNCheckpointWorkspaceComesOutOfTheKVBudget(t *testing.T) {
	for _, c := range []struct {
		model  string
		tp     int
		ep     bool
		vHeads int
	}{
		{"qwen3.8-27b", 1, false, 48},
		{"qwen3.5-397b-a17b-fp8", 8, true, 64},
	} {
		off := gdnWorkspaceModel(t, c.model, "h200", c.tp, c.ep, false)
		if b := off.k.FixedBytes().EngineBuffers; b != 0 {
			t.Errorf("%s without prefix caching: %d bytes of engine buffers, want none", c.model, b)
		}
		on := gdnWorkspaceModel(t, c.model, "h200", c.tp, c.ep, true)
		kv, err := on.KVBudget()
		if err != nil {
			t.Fatal(err)
		}
		grid := int64(kv.BlockSize)
		want := (8192 + grid - 1) / grid * int64(c.vHeads/c.tp) * 128 * 128 * 4
		want = (want + 255) / 256 * 256
		fixed := on.k.FixedBytes()
		if fixed.EngineBuffers != want {
			t.Errorf("%s: engine buffers %d bytes, want the checkpoint workspace %d (grid %d)", c.model, fixed.EngineBuffers, want, grid)
		}
		if kv.FixedBytes != fixed.Total() || kv.AllocatableBytes != kv.BudgetBytes-kv.FixedBytes ||
			kv.PerRankBlocks != kv.AllocatableBytes/kv.PerBlockBytes {
			t.Errorf("%s: budget %d, fixed %d (breakdown %d), allocatable %d, %d blocks of %d bytes", c.model,
				kv.BudgetBytes, kv.FixedBytes, fixed.Total(), kv.AllocatableBytes, kv.PerRankBlocks, kv.PerBlockBytes)
		}
		t.Logf("%s: checkpoint workspace %.1f MiB, %d KV blocks of %d tokens", c.model, float64(want)/(1<<20), kv.PerRankBlocks, kv.BlockSize)
	}
}

// GIVEN a Gated DeltaNet layer of 48 value heads of 128 at TP 1, 2 and 8
// WHEN its checkpoint workspace is sized on FlashInfer's grid and on the Triton backend
// THEN FlashInfer's holds one float32 state per started grid step of the batched tokens and Triton's
// one state per sequence in the ssm cache dtype, each split over the ranks and rounded up to 256 bytes;
// it grows with the batched tokens on the grid and with max_num_seqs on Triton, and not with the other.
func TestGDNCheckpointWorkspaceIsThePinsSpec(t *testing.T) {
	n := gdn
	n.NumHeads, n.StateSize = 48, 128
	state := func(tp int) int64 { return int64(48/tp) * 128 * 128 }
	round := func(b int64) int64 { return (b + 255) / 256 * 256 }
	for _, tp := range []int{1, 2, 8} {
		for _, c := range []struct {
			grid                    bool
			align, tokens, seqs, sb int
			want                    int64
		}{
			{true, 832, 8192, 256, 2, round(10 * state(tp) * 4)},
			{true, 832, 8320, 256, 2, round(10 * state(tp) * 4)},
			{true, 832, 8321, 256, 2, round(11 * state(tp) * 4)},
			{true, 832, 8192, 1024, 4, round(10 * state(tp) * 4)},
			{false, 64, 8192, 256, 2, round(256 * state(tp) * 2)},
			{false, 64, 16384, 256, 4, round(256 * state(tp) * 4)},
			{false, 64, 8192, 512, 2, round(512 * state(tp) * 2)},
		} {
			got, err := gdnCheckpointWorkspace(n, tp, c.grid, c.align, c.tokens, c.seqs, c.sb)
			if err != nil || got != c.want {
				t.Errorf("tp %d %+v: %d bytes (%v), want %d", tp, c, got, err, c.want)
			}
		}
	}
	// A state that is not a multiple of the 256-byte view alignment: 3 heads of 10, one grid row.
	small := n
	small.NumHeads, small.StateSize = 3, 10
	if got, err := gdnCheckpointWorkspace(small, 1, true, 64, 64, 1, 2); err != nil || got != 1280 {
		t.Errorf("3 x 10 x 10 float32 state, one row: %d bytes (%v), want 1200 rounded up to 1280", got, err)
	}
	if _, err := gdnCheckpointWorkspace(n, 5, true, 64, 8192, 256, 2); err == nil {
		t.Error("48 value heads over 5 ranks sized a workspace")
	}
}

// GIVEN a hybrid Gated DeltaNet graph planned at TP 8 on SM90 with prefix caching on and off
// WHEN the recurrent layers' plan is built
// THEN a checkpoint workspace is sized exactly when prefix caching exports checkpoints.
func TestGDNCheckpointWorkspaceOnlyUnderPrefixCaching(t *testing.T) {
	attn := gqa
	attn.HeadDim = 256
	g := hybridGraph(gdn, &attn)
	off := false
	for _, pc := range []*bool{nil, &off} {
		p, err := planMamba(g, engineconfig.Engine{BlockSize: 16, EnablePrefixCaching: pc},
			mambaEnv{tp: 8, dcp: 1, pcp: 1, capability: 9, maxModelLen: 131072})
		if err != nil {
			t.Fatal(err)
		}
		ws, ok, err := p.checkpointWorkspace(8192, 256)
		if on := pc == nil; err != nil || ok != on || (ws > 0) != on {
			t.Errorf("prefix caching %v: workspace %d bytes (%v, %v)", on, ws, ok, err)
		}
	}
}
