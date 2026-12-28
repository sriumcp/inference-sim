package ncclsel

import "testing"

// GIVEN a captured NCCL call that runs as NVLS in one node with h heads
// WHEN its user buffers are graph-registered (nccl@v2.30.7-1:src/transport/nvls.cc:1086-1108)
// THEN its channels are capped at DIVUP(8*factor, h): reduce-scatter 5, all-reduce and all-gather 4 on sm_90;
// reduce-scatter 6, all-reduce 8, all-gather 4 on sm_100.
func TestCapturedNVLSChannelsByOp(t *testing.T) {
	for _, c := range []struct {
		compCap           int
		heads, rs, ar, ag int64
	}{{90, 8, 5, 4, 4}, {90, 4, 10, 8, 8}, {90, 2, 20, 16, 16}, {90, 3, 14, 11, 11}, {100, 8, 6, 8, 4}, {100, 4, 12, 16, 8}} {
		for op, want := range map[Op]int64{ReduceScatter: c.rs, AllReduce: c.ar, AllGather: c.ag} {
			if got := nvlsRegChannels(op, c.compCap, c.heads); got != want {
				t.Errorf("capability %d, op %d, %d heads: %d channels, want %d", c.compCap, op, c.heads, got, want)
			}
		}
	}
}
