// Original to blis-vllm.

package kv

import "math"

// DecodeQuiet bounds the steps over which a running request's one-token decode Allocate is a
// no-op: it frees, allocates, pads and caches nothing, emits no event, and succeeds. It returns
// two bounds, both exclusive: the Allocate is a no-op while its main-model tokens (computed plus
// the one scheduled) stay below mainBelow and its processed tokens (computed less those in
// flight, what removeSkipped reads) stay below processedBelow. Not in vLLM: an evaluation-order
// shortcut of the event-driven decode path (RFC "delta engine contract", H3), which skips a call
// that would change nothing.
//
// The bounds hold while the request runs: the blocks it holds only grow, and its cached count
// only grows, until it is preempted or freed, which a caller treats as the bounds' end. Groups
// whose allocation this does not model -- Mamba, a circular buffer, a DFlash window, an aligned
// manager -- and a request that holds no table yet give zero, which no step is below.
//
// Each term is the first count at which one of Allocate's parts would act, for a one-token
// decode of a request that holds its table (toAllocateByPool's running branch):
//   - a new block: slotBlocks(main + lookahead) exceeds the blocks held;
//   - caching: cacheable(main) reaches a block past the cached count (a bound on main, which
//     is at least the count Allocate caches up to). With prefix caching off, or in a group that
//     opts out of it, or before the first full block, nothing is cached and the table alone
//     decides: the request's need is then counted by get_num_blocks_to_allocate's other branch,
//     which the blocks held bound the same way;
//   - removeSkipped: a sliding window's skipped blocks reach past the null prefix it already
//     freed.
//
// The deficit check cannot fail a no-op: a running request's need is zero and carries no
// watermark (anyDeficit).
func (m *Manager) DecodeQuiet(id string, lookahead int) (mainBelow, processedBelow int) {
	st := m.req(id)
	if st == nil {
		return 0, 0
	}
	mainBelow, processedBelow = math.MaxInt, math.MaxInt
	for _, g := range m.groups {
		if g.align != nil || g.spec.Kind == CircularBuffer || g.spec.Kind == Mamba || g.spec.DFlash.On {
			return 0, 0
		}
		sl := &st.slots[g.id]
		if !sl.has {
			return 0, 0
		}
		held := len(sl.blocks)
		// slotBlocks(n) = cdiv(n, bs) <= held  <=>  n <= held*bs.
		mainBelow = min(mainBelow, held*g.blockSize-lookahead+1)
		if m.caching && g.spec.cacheable() {
			mainBelow = min(mainBelow, (sl.cached+1)*g.blockSize)
		}
		if g.spec.window() {
			nulls := min(sl.freed, held)
			for nulls < held && sl.blocks[nulls] == g.pool.null {
				nulls++
			}
			if nulls < held {
				// skippedTokens(p)/bs > nulls  <=>  p - Window + 1 - extra >= (nulls+1)*bs.
				processedBelow = min(processedBelow, (nulls+1)*g.blockSize+g.spec.Window-1+g.extraRetained)
			}
		}
	}
	return mainBelow, processedBelow
}
