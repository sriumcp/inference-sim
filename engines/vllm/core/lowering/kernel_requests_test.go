// Original to blis-vllm.

package lowering

import (
	"reflect"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// A pool may name the kernel that ranks its sparse indexer's scores. vLLM refuses the two that exist for
// SM100 alone elsewhere, and any but DeepSelect over an MXFP4 indexer cache; a kernel it accepts changes no
// price, and is named wherever the price is another kernel's.
func TestANamedTopKKernelIsRefusedAsVLLMRefusesItOrStated(t *testing.T) {
	b200 := where{"deepseek-v4.1-flash", "b200", "tp: 4, pp: 1, dp: 1"}
	h200 := where{"deepseek-v4.1-flash", "h200", "tp: 4, pp: 1, dp: 1"}
	for _, c := range []struct {
		name, backend, indexer string
		at                     where
		refusal                string
		stated                 bool
	}{
		{"auto says nothing", "auto", "", b200, "", false},
		{"DeepSelect on SM100", "deep_select", "", b200, "", true},
		{"spelled with a dash", "Deep-Select", "", b200, "", true},
		{"DeepSelect on SM90", "deep_select", "", h200, "compute capability 10.x only", false},
		{"FlashInfer's on SM90", "flashinfer_gvr2", "", h200, "compute capability 10.x only", false},
		{"a per-row ranking on SM90", "per_row", "", h200, "", true},
		{"MXFP4 keys rank with DeepSelect", "deep_select", "mxfp4", b200, "", false},
		{"MXFP4 keys and another kernel", "per_row", "mxfp4", b200, "refuses any other kernel", false},
		{"a model without an indexer", "deep_select", "", dense, "", false},
	} {
		base := vllmsettings.Settings{IndexerKVDType: c.indexer}
		if c.at != dense {
			base.CacheDType = "fp8"
		}
		s := base
		s.SparseIndexerTopKBackend = c.backend
		l, err := tryLower(t, c.at, s)
		if c.refusal != "" {
			if err == nil || !strings.Contains(err.Error(), c.refusal) {
				t.Errorf("%s: %v, want a refusal containing %q", c.name, err, c.refusal)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if _, ok := noted(l, "sparse_indexer_topk_backend"); ok != c.stated {
			t.Errorf("%s: the price's kernel is stated %t, want %t", c.name, ok, c.stated)
		}
		if unnamed := lowered(t, c.at, base); !reflect.DeepEqual(l.Plan, unnamed.Plan) {
			t.Errorf("%s: the named kernel changes the plan the price is read from", c.name)
		}
	}
}

// The decode executor a DeepSeek-V4.1 pool may ask for has no measured kernel, so the run is priced on the
// stock ones and says so; the default says nothing.
func TestADecodeExecutorWithoutTimingsIsStatedNotHidden(t *testing.T) {
	at := where{"deepseek-v4.1-flash", "gb300", "tp: 4, pp: 1, dp: 1"}
	for backend, stated := range map[string]bool{"": false, "auto": false, "latency_specialized": true} {
		l := lowered(t, at, vllmsettings.Settings{CacheDType: "fp8", DecodeBackend: backend})
		if _, ok := noted(l, "additional_config.decode_backend"); ok != stated {
			t.Errorf("decode_backend %q: stated %t, want %t", backend, ok, stated)
		}
	}
}

// embedding_across_dp makes every data-parallel rank an owner of the Engram tables, so N ranks of one GPU
// hold 1/N each, on one node or several. It changes nothing for tables in host memory or for a
// tensor-parallel pool, whose tables vLLM already splits over TP (vllm/distributed/parallel_state.py:2278-2285@3b3ffc97).
func TestTablesAcrossDataParallelRanksAreHeldOnce(t *testing.T) {
	shards := func(parallel string, across, host bool) int {
		t.Helper()
		at := where{"deepseek-v4.1-flash", "b200", parallel}
		return lowered(t, at, vllmsettings.Settings{CacheDType: "fp8", EngramConfig: &vllmsettings.EngramConfig{
			CPUOffload: &host, DPSharedMemory: ptr(false), EmbeddingAcrossDP: &across}}).Plan.Engram.Shards
	}
	const ranks8, nodes2 = "tp: 1, pp: 1, dp: 8, enable_expert_parallel: true", "tp: 1, pp: 1, dp: 16, dp_local: 8, enable_expert_parallel: true"
	if got := shards(ranks8, true, false); got != 8 {
		t.Errorf("8 data-parallel ranks share the tables: %d shards, want 8", got)
	}
	if one, two := shards(nodes2, false, false), shards(nodes2, true, false); one != 8 || two != 16 {
		t.Errorf("16 ranks on two nodes: %d shards a node's tables, %d across all ranks; want 8 and 16", one, two)
	}
	for _, c := range []struct {
		parallel string
		host     bool
	}{{nodes2, true}, {"tp: 4, pp: 1, dp: 1", false}} {
		if off, on := shards(c.parallel, false, c.host), shards(c.parallel, true, c.host); off != on {
			t.Errorf("%s, tables on the host %t: embedding_across_dp moves %d shards to %d", c.parallel, c.host, off, on)
		}
	}
}

// The block size vLLM resolves for DeepSeek-V4.1 is its attention backend's one kernel block.
func TestV41BlockSizeIsItsBackendsKernelBlock(t *testing.T) {
	for _, c := range []struct {
		family  int
		backend string
		want    int
	}{
		{9, "", 64}, {9, "FLASHMLA_SPARSE_DSV41", 64}, {9, "FLASHINFER_MLA_SPARSE_DSV41", 128},
		{10, "", 128}, {10, "FLASHMLA_MEGA_ATTN_DSV41", 128}, {10, "flashinfer_mla_sparse_dsv41", 128},
		{12, "FLASHINFER_MLA_SPARSE_DSV41", 64},
	} {
		if got := V41BlockSize(c.family, c.backend); got != c.want {
			t.Errorf("compute capability %d.x, backend %q: block %d, want %d", c.family, c.backend, got, c.want)
		}
	}
}
