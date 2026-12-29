// Original to blis-sglang.

package lower

import (
	"strings"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

const fusedSumReason = "the substrate prices the routed experts as one launch sequence; only the layered core's Triton experts " +
	"(op/forward/experts SummedInDown) price the sum over the chosen experts inside the second GEMM"

// kvRecord names the catalog's record of a cache kept in t, and whether t is a format the lowering holds.
func kvRecord(t string) (string, bool) {
	bytes, ok := kvElementBytes(t)
	if bytes == 1 {
		return "fp8", ok
	}
	return "", ok
}

// lowerCacheEntries states the caches SGLang keeps at another width than kv_cache_dtype's: Qwen4-Exp's pooled keys under
// qsa_indexer_dtype (resolve_qsa_indexer_dtype, mem_cache/qsa_kv_pool.py:42-52@c4af57ff; the ring of keys not yet pooled
// stays bf16) and a drafter's rows under speculative_draft_kv_cache_dtype (configure_kv_cache_dtype,
// mem_cache/kv_cache_dtype.py:39-70@c4af57ff). Only Qwen4-Exp's graph states both caches' records, so a width that
// changes another model's pool is refused.
func lowerCacheEntries(a *config.ServerArgs, g *model.Graph, c *plan.CacheFormat, override func(field, requested, resolved, reason string)) error {
	qwen4 := qwen4ExpArchs[g.Global.Architecture]
	if a.EnableFusedMoeSumAllReduce {
		if !qwen4 && !qwen35Archs[g.Global.Architecture] {
			return &NotLowered{Name: "enable_fused_moe_sum_all_reduce for " + g.Global.Architecture, Issue: issueLower}
		}
		override("enable_fused_moe_sum_all_reduce", "true", "false outside the layered core", fusedSumReason)
	}
	if a.EnableDeepseekV4Fp4Indexer {
		c.Entries = append(c.Entries, fp4IndexEntries(g)...)
	}
	narrow := a.QsaIndexerDtype == "fp8_e4m3"
	if narrow && !qwen4 {
		return &NotLowered{Name: "qsa_indexer_dtype=" + a.QsaIndexerDtype + " for " + g.Global.Architecture, Issue: issueLower}
	}
	draft := ""
	block := a.SpeculativeAlgorithm != nil && (strings.EqualFold(*a.SpeculativeAlgorithm, "DSPARK") || strings.EqualFold(*a.SpeculativeAlgorithm, "DFLASH"))
	if t := a.SpeculativeDraftKvCacheDtype; !qwen4 && block {
		draft = c.Record // swa.go charges a block drafter's rows at their own width
	} else if t != nil {
		var ok bool
		if draft, ok = kvRecord(*t); !ok || !qwen4 && draft != c.Record {
			return &NotLowered{Name: "speculative_draft_kv_cache_dtype=" + *t + " for " + g.Global.Architecture, Issue: issueLower}
		}
	} else {
		draft = c.Record
	}
	if !narrow && draft == c.Record {
		return nil
	}
	stated := map[string]bool{}
	g.EachNode(func(_ string, n model.Node) {
		for _, k := range n.Caches {
			if !k.Owned || stated[k.Name] {
				continue
			}
			switch {
			case k.Kind == model.CacheIndex && narrow:
				stated[k.Name] = true
				for _, d := range []bool{false, true} {
					c.Entries = append(c.Entries, plan.CacheEntry{Cache: k.Name, Draft: d, Bytes: k.BytesPerEntry / bf16Bytes})
				}
			case k.Kind == model.CacheKV && draft != c.Record:
				stated[k.Name] = true
				c.Entries = append(c.Entries, plan.CacheEntry{Cache: k.Name, Draft: true, Bytes: k.EntryBytes(draft)})
			}
		}
	})
	return nil
}
