package gemm

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// GIVEN DeepGEMM's activation scales on compute capability 10 (one fp32 scale per 128 inputs, four to a packed word)
// WHEN m rows of them are repacked
// THEN rows that are a multiple of 4, or one row, take one launch of ceil(m/128) x ceil(words/16) blocks, and other rows
// PyTorch's five launches.
func TestPackScalesIsOneLaunchOnAlignedRows(t *testing.T) {
	for _, c := range []struct {
		m, g     int64
		launches int
		grid     float64
	}{{1, 24, 1, 1}, {4, 24, 1, 1}, {128, 24, 1, 1}, {132, 24, 1, 2}, {256, 128, 1, 4}, {3, 24, 5, 1}, {130, 24, 5, 7}} {
		ws := packScales(c.m, c.g, &motif.Shape{}, nil)
		if len(ws) != c.launches || ws[0].Grid != c.grid || ws[0].HBM <= 0 {
			t.Errorf("%d rows of %d scales: %d launches of %g blocks, want %d of %g", c.m, c.g, len(ws), ws[0].Grid, c.launches, c.grid)
		}
	}
}
