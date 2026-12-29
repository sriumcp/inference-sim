// Original to blis-sglang.

package lower

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// fp4IndexEntries is DeepSeek-V4's index cache under enable_deepseek_v4_fp4_indexer: two values a byte and four scales of a
// byte, where the graph states a byte a value and an fp32 scale (get_bytes_per_token, mem_cache/deepseek_v4_memory_pool.py
// @v0.5.17; get_dsv4_indexer_bytes_per_token@c4af57ff). The state of its compressor stays as it is.
func fp4IndexEntries(g *model.Graph) []plan.CacheEntry {
	const scales = 4
	var out []plan.CacheEntry
	seen := map[string]bool{}
	g.EachNode(func(_ string, n model.Node) {
		for _, c := range n.Caches {
			if c.Kind == model.CacheIndex && c.Owned && n.HeadDim > 0 && !seen[c.Name] {
				seen[c.Name] = true
				out = append(out, plan.CacheEntry{Cache: c.Name, Bytes: n.HeadDim/2 + scales})
			}
		}
	})
	return out
}
