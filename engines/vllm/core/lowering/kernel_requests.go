// Original to blis-vllm.

package lowering

import (
	"fmt"
	"strconv"

	"github.com/inference-sim/inference-sim/engines/vllm/core/rulepack/pack"
	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// lowerIndexerTopK checks the kernel a pool names to rank its sparse indexer's scores
// (sparse_indexer_topk_backend) as vLLM does, and states where the price is another kernel's. A model without an indexer builds no ranking, so the
// setting changes nothing for it.
func lowerIndexerTopK(g *model.Graph, eng vllmsettings.Settings, family int,
	note func(name, value, reason string)) error {
	backend := pack.NormalizeMoEBackend(eng.SparseIndexerTopKBackend)
	if backend == "" || backend == "auto" || !hasIndexer(g) {
		return nil
	}
	if (backend == "deep_select" || backend == "flashinfer_gvr2") && family != 10 {
		return fmt.Errorf("sparse_indexer_topk_backend %q runs on compute capability 10.x only, and vLLM refuses it on "+
			"this part (SparseIndexerTopk.resolve_backend, vllm/model_executor/layers/indexer_topk.py:195-283@3b3ffc97)", backend)
	}
	// A DeepSeek-V4-family indexer over MXFP4 keys scores in bf16 and ranks with DeepSelect alone
	// (vllm/v1/attention/backends/mla/sparse_indexer.py:127-141@3b3ffc97), so "auto" is that kernel too.
	if deepseekV4Family(g) && eng.IndexerKVDType == "mxfp4" {
		if backend != "deep_select" {
			return fmt.Errorf("sparse_indexer_topk_backend %q beside an MXFP4 indexer cache: vLLM ranks its scores with "+
				"DeepSelect and refuses any other kernel (vllm/v1/attention/backends/mla/sparse_indexer.py:127-141@3b3ffc97)", backend)
		}
		return nil
	}
	note("sparse_indexer_topk_backend", "auto",
		"the pool names "+strconv.Quote(backend)+", whose speed no table in the registry gives, so the ranking is priced as the "+
			"kernel vLLM picks when none is named (vllm/config/kernel.py:473-503@3b3ffc97)")
	return nil
}

// hasIndexer is whether the graph states a sparse indexer's key cache.
func hasIndexer(g *model.Graph) bool {
	for _, k := range g.LayerKinds {
		for _, n := range k.Nodes {
			for _, c := range n.Caches {
				if c.Kind == model.CacheIndex {
					return true
				}
			}
		}
	}
	return false
}

// noteDecodeBackend states that a pool's own decode executor is priced as the model's stock decode.
func noteDecodeBackend(eng vllmsettings.Settings, note func(name, value, reason string)) {
	if eng.DecodeBackend == "" || eng.DecodeBackend == "auto" {
		return
	}
	note("additional_config.decode_backend", "auto",
		"the pool names "+strconv.Quote(eng.DecodeBackend)+", an executor of the model's own for full-graph decode steps "+
			"(vllm/models/deepseek_v41/nvidia/specialized_decode/__init__.py@3b3ffc97) that fuses collectives with the "+
			"residual kernels and runs low-latency GEMMs; no registry entry measures them, so a decode step is priced on "+
			"the stock kernels and its time is an upper estimate")
}
