// Original to blis-vllm.

package lowering

import "github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"

// unrecorded states, on each layer's eager host entry, the operations the whole layer issues in a pass that replays no
// recorded graph: every host term of the layer's entries, from least padded tokens (the capture ceiling + 1; 0 where no graph
// is recorded for such passes). A layer without an eager host entry has no such count.
func unrecorded(entries []plan.LoweredLayer, least int) {
	terms := map[int][]plan.HostTerm{}
	for i := range entries {
		for _, t := range entries[i].EagerHostTerms() {
			if t.MaxTokens > 0 && t.MaxTokens < least || t.Count.Ops == 0 {
				continue
			}
			t.MinTokens = max(t.MinTokens, least)
			t.Count = plan.HostCount{Unrecorded: t.Count.Ops}
			terms[entries[i].Layer] = append(terms[entries[i].Layer], t)
		}
	}
	for i := range entries {
		if e := &entries[i]; e.Role == plan.RoleEagerHost && len(terms[e.Layer]) > 0 {
			all := append(append([]plan.HostTerm(nil), e.EagerHostTerms()...), terms[e.Layer]...)
			e.EagerHost = &all
			delete(terms, e.Layer)
		}
	}
}
