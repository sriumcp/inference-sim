// Original to inference-sim.

package kernelfacts

// TritonTile is the tile of a Triton JIT kernel an engine's tuned config fixes (fused_moe's
// BLOCK_SIZE_M/N/K, num_warps, num_stages) with the widths of its two operands. Triton ships no
// cubin for it, so its resources are estimated by rule (DESIGN_R4 §2.5): the files are
// substrate/registry/kernelfacts/estimated/*-triton-*.json.gz.
type TritonTile struct {
	BM, BN, BK     int `json:"-"`
	Warps, Stages  int `json:"-"`
	ABytes, BBytes int `json:"-"`
}

// EstimatedSmem is the shared memory of the tile's software pipeline: Triton's pipeliner keeps
// stages-1 tile pairs in flight (the loads it issues ahead of the stage it consumes), each an
// A tile of BM x BK and a B tile of BK x BN. It is an estimate: the epilogue's layout-conversion
// scratch and barriers are not counted.
func (t TritonTile) EstimatedSmem() int {
	return (t.Stages - 1) * (t.BM*t.BK*t.ABytes + t.BK*t.BN*t.BBytes)
}

// Threads is the tile's thread count, 32 per warp.
func (t TritonTile) Threads() int { return 32 * t.Warps }
