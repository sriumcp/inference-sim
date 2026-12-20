package ncclsel

import "testing"

// GIVEN a captured NCCL call that runs as NVLS on one sm_90 node with h heads
// WHEN its user buffers are graph-registered (nccl@v2.28.9-1:src/transport/nvls.cc:906-917)
// THEN reduce-scatter is capped at DIVUP(40, h) channels and all-reduce/all-gather at DIVUP(32, h):
// on 8 heads 5 and 4, on 4 heads 10 and 8, on 2 heads 20 and 16.
func TestCapturedNVLSChannelsByOp(t *testing.T) {
	for _, c := range []struct{ heads, rs, other int64 }{{8, 5, 4}, {4, 10, 8}, {2, 20, 16}, {3, 14, 11}} {
		if got := nvlsRegChannels(ReduceScatter, c.heads); got != c.rs {
			t.Errorf("RS %d heads: %d channels, want %d", c.heads, got, c.rs)
		}
		for _, op := range []Op{AllReduce, AllGather} {
			if got := nvlsRegChannels(op, c.heads); got != c.other {
				t.Errorf("op %d %d heads: %d channels, want %d", op, c.heads, got, c.other)
			}
		}
	}
}
