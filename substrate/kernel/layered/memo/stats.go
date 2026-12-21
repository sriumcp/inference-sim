package memo

import "sync/atomic"

// stats are the process's memo counters: lookups answered from a memo (hits) and computed
// (misses), for the run's fast-path report. They are counters only: nothing on the price path
// reads them, so they change no value.
var stats struct {
	sharedHits, sharedMisses, lastHits, lastMisses atomic.Int64
}

// Stats is the memo counters since the process started. A caller that wants one run's counts
// subtracts the Stats taken before it (Sub).
type Stats struct {
	// SharedHits and SharedMisses are Shared.Get's lookups (memos on).
	SharedHits, SharedMisses int64
	// LastHits and LastMisses are Last.Get's lookups (memos on).
	LastHits, LastMisses int64
}

// ReadStats is the counters now.
func ReadStats() Stats {
	return Stats{SharedHits: stats.sharedHits.Load(), SharedMisses: stats.sharedMisses.Load(),
		LastHits: stats.lastHits.Load(), LastMisses: stats.lastMisses.Load()}
}

// Sub is s less an earlier reading.
func (s Stats) Sub(before Stats) Stats {
	return Stats{SharedHits: s.SharedHits - before.SharedHits, SharedMisses: s.SharedMisses - before.SharedMisses,
		LastHits: s.LastHits - before.LastHits, LastMisses: s.LastMisses - before.LastMisses}
}

// Lookups is every lookup counted, Hits those answered from a memo. A step that the Last memo
// misses and Shared answers counts as one miss and one hit.
func (s Stats) Lookups() int64 { return s.SharedHits + s.SharedMisses + s.LastHits + s.LastMisses }

// Hits is the lookups answered from a memo.
func (s Stats) Hits() int64 { return s.SharedHits + s.LastHits }
