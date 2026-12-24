package gdn

import (
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

func work(t *testing.T, k facts.KernelID, s motif.Shape, sms int) []motif.Work {
	t.Helper()
	ws, err := motifs.Coster{}.CostAll(facts.Instance{Kernel: k}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: sms}, nil)
	if err != nil {
		t.Fatalf("kernel %d at %+v: %v", k, s, err)
	}
	return ws
}

// GIVEN every kernel of the family WHEN its tag is set on flags that carry other bits below 8
// THEN KernelOf returns the kernel; flags with no tag, a tag past the family, or any of bits
// 24-31 set (another family's tag on a shared row) name none.
func TestTagRoundTripsAndForeignTagsAreRefused(t *testing.T) {
	for k := KernelConvUpdate; k <= KernelTritonChunk; k++ {
		f := Tag(k) | motifs.FlagGraph
		if got, ok := KernelOf(f); !ok || got != k {
			t.Errorf("kernel %d: KernelOf(%#x) = %d, %v", k, f, got, ok)
		}
		if _, ok := KernelOf(f | 1<<24); ok {
			t.Errorf("kernel %d: a tag with bits 24-31 set was claimed", k)
		}
	}
	for _, f := range []uint32{0, motifs.FlagGraph, uint32(KernelTritonChunk-KernelConvUpdate+2) << TagShift} {
		if k, ok := KernelOf(f); ok {
			t.Errorf("flags %#x name kernel %d", f, k)
		}
	}
}

// GIVEN the decode kernels (conv update, packed decode, sigmoid-gated update) WHEN the requests
// double THEN the grid and the bytes moved double (each request has its own state and its own
// programs) and the per-program work does not change.
func TestDecodeWorkIsLinearInRequests(t *testing.T) {
	for _, k := range []facts.KernelID{KernelConvUpdate, KernelPackedDecode, KernelSigmoidDec} {
		s := motif.Shape{M: 3, N: 16, K: 64, Flags: motifs.FlagGraph}
		if k == KernelConvUpdate {
			s.N, s.K = 12288, 4
		}
		a := work(t, k, s, 132)
		s.M *= 2
		b := work(t, k, s, 132)
		if len(a) != 1 || len(b) != 1 {
			t.Fatalf("kernel %d: %d and %d launches", k, len(a), len(b))
		}
		if b[0].Grid != 2*a[0].Grid || b[0].HBM != 2*a[0].HBM-float64(convWeights(k, s)) || b[0].CC != a[0].CC {
			t.Errorf("kernel %d: grid %v -> %v, HBM %v -> %v, CC %v -> %v", k, a[0].Grid, b[0].Grid, a[0].HBM, b[0].HBM, a[0].CC, b[0].CC)
		}
		if a[0].Graph != 1 {
			t.Errorf("kernel %d: a graphed problem's launch is not in the graph", k)
		}
	}
}

// convWeights is the conv update's weight read, which does not scale with the requests.
func convWeights(k facts.KernelID, s motif.Shape) int64 {
	if k != KernelConvUpdate {
		return 0
	}
	return s.N * s.K * bf16
}

// GIVEN FlashInfer's chunked delta rule WHEN the prefill tokens cross 8192 THEN it switches from
// one fused launch to the four-launch context-parallel pipeline only while the fused grid
// (requests x value heads x 2) under-fills the SMs: metamorphically, the same problem on a chip
// with fewer SMs than that grid stays fused. The chunk kernels never run in a graph.
func TestChunkSwitchesToTheCPPipelineAtItsThreshold(t *testing.T) {
	s := motif.Shape{M: 1, N: 8191, K: 8191, Batch: 2, Groups: 8, Flags: motifs.FlagGraph}
	if n := len(work(t, KernelChunk, s, 132)); n != 1 {
		t.Errorf("8191 tokens: %d launches, want the fused one", n)
	}
	s.N, s.K = 8192, 8192
	cp := work(t, KernelChunk, s, 132)
	if len(cp) != 4 {
		t.Errorf("8192 tokens over 1 x 8 heads on 132 SMs: %d launches, want the 4-launch pipeline", len(cp))
	}
	if n := len(work(t, KernelChunk, s, 16)); n != 1 {
		t.Errorf("8192 tokens with the fused grid filling 16 SMs: %d launches, want the fused one", n)
	}
	for i, w := range cp {
		if w.Graph != 0 {
			t.Errorf("launch %d of the chunk pipeline is graphed", i)
		}
	}
}

// GIVEN the fused chunk kernel WHEN the query grows THEN its tensor-core work and bytes never fall
// (more chunks, more state traffic), and are exactly proportional to the 64-token chunks walked.
func TestChunkWorkGrowsWithChunks(t *testing.T) {
	prev := motif.Work{}
	for _, l := range []int64{1, 64, 65, 128, 1000, 4096} {
		w := work(t, KernelChunk, motif.Shape{M: 1, N: l, K: l, Batch: 2, Groups: 8}, 132)[0] // below the CP threshold
		if w.TCBF16 < prev.TCBF16 || w.HBM < prev.HBM {
			t.Errorf("query %d: TC %v HBM %v below the shorter query's %v %v", l, w.TCBF16, w.HBM, prev.TCBF16, prev.HBM)
		}
		if want := float64(motifs.Cdiv(l, chunk) * fChunk); w.TCBF16 != want {
			t.Errorf("query %d: TC %v, want %v (chunks x per-chunk work)", l, w.TCBF16, want)
		}
		prev = w
	}
}

// GIVEN the context-parallel chunk length WHEN it is chosen for any geometry THEN it is a positive
// multiple of 64, and in the many-program branch it is the smallest multiple of 512 whose chunk
// count per value head fits the SMs (one fewer 512 block would not fit).
func TestCPChunkLenIsTheSmallestThatFits(t *testing.T) {
	for _, c := range [][5]int64{{8192, 8, 8192, 1, 132}, {20000, 4, 20000, 1, 132}, {9000, 16, 40000, 5, 132}, {8192, 2, 8192, 1, 132}} {
		ml, h, tk, b, sms := c[0], c[1], c[2], c[3], c[4]
		cl := cpChunkLen(ml, h, tk, b, sms)
		if cl <= 0 || cl%chunk != 0 {
			t.Errorf("%v: chunk length %d", c, cl)
		}
		if motifs.Cdiv(tk, cpChunkStep)*h*2 >= sms {
			target := max(1, sms/h)
			remLen, remSeqs := max(0, tk-ml), max(0, b-1)
			bound := func(x int64) int64 {
				m := min(remSeqs, remLen)
				return motifs.Cdiv(ml, x) + m + (remLen-m)/x
			}
			if cl%cpChunkStep != 0 || (bound(cl) > target && cl < motifs.Cdiv(ml, cpChunkStep)*cpChunkStep) ||
				(cl > cpChunkStep && bound(cl-cpChunkStep) <= target) {
				t.Errorf("%v: chunk length %d is not the smallest that fits %d programs", c, cl, target)
			}
		}
	}
}

// GIVEN the family's streaming kernel (SFU work in tenths per element) WHEN it states 10 tenths
// THEN its work equals the shared streaming motif's at 1 SFU operation per element (differential),
// and 1 tenth is a tenth of that.
func TestStreamTenthsMatchTheSharedStream(t *testing.T) {
	s := motif.Shape{M: 1 << 20, N: 3 << 20, K: 2 << 20, Batch: 8, Groups: 10, Flags: motifs.FlagGraph}
	got := work(t, KernelStream, s, 132)
	s.Groups = 1
	want := work(t, motifs.KernelStream, s, 132)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("10 tenths %+v, shared stream at 1 %+v", got, want)
	}
	one := work(t, KernelStream, s, 132)
	if one[0].SFU*10 != want[0].SFU {
		t.Errorf("1 tenth: SFU %v, want a tenth of %v", one[0].SFU, want[0].SFU)
	}
}

// GIVEN a pure prefill WHEN it is lowered on the CUDA prefill conv THEN its bytes include the gate
// prep writes over the prefill tokens (the prep fused into the conv), so the same rows through the
// Triton mixed-batch conv (which writes no gates) move fewer bytes per token.
func TestPrefillConvCarriesTheFusedPrep(t *testing.T) {
	p := work(t, KernelPrefillConv, motif.Shape{M: 2, N: 512, K: 1024, Batch: 12288, Groups: 64, Wide: [3]int64{4}}, 132)[0]
	noPrep := work(t, KernelPrefillConv, motif.Shape{M: 2, N: 512, K: 0, Batch: 12288, Groups: 64, Wide: [3]int64{4}}, 132)[0]
	if d := p.HBM - noPrep.HBM; d != float64(1024*(12288*bf16+64*8)) {
		t.Errorf("prep bytes %v, want the prefill tokens' gate writes", d)
	}
}

// GIVEN shapes the kernels cannot run (no heads, no channels, no conv width) WHEN costed THEN the
// motif refuses them, naming the kernel, rather than pricing zero work.
func TestImpossibleShapesAreRefused(t *testing.T) {
	for k, s := range map[facts.KernelID]motif.Shape{
		KernelConvUpdate: {M: 1}, KernelPackedDecode: {M: 1, N: 0, K: 8}, KernelSigmoidDec: {M: 1, N: 2},
		KernelPrefillConv: {M: 1, N: 1, K: 1}, KernelConvMixed: {M: 1}, KernelChunk: {M: 1, N: 1, K: 1},
		KernelSpecVerify: {M: 1, N: 2}, KernelStream: {M: -1},
	} {
		if _, err := (motifs.Coster{}).CostAll(facts.Instance{Kernel: k}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil); err == nil {
			t.Errorf("kernel %d at %+v: no error", k, s)
		}
	}
}

// GIVEN the MTP verify WHEN the verify width grows THEN its CTAs walk the tokens serially (the
// chain grows with the width) and keep one more state per token (bytes grow).
func TestSpecVerifyWalksTokensSerially(t *testing.T) {
	var prev []motif.Work
	for q := int64(1); q <= 4; q++ {
		w := work(t, KernelSpecVerify, motif.Shape{M: 4, N: q, K: 12288, Batch: 16, Groups: 64, Wide: [3]int64{4}}, 132)
		if len(w) != 2 || w[1].UChain != float64(q) {
			t.Fatalf("width %d: %d launches, chain %v", q, len(w), w[1].UChain)
		}
		if prev != nil && w[1].HBM <= prev[1].HBM {
			t.Errorf("width %d: bytes %v not above width %d's %v", q, w[1].HBM, q-1, prev[1].HBM)
		}
		prev = w
	}
}

// GIVEN the Triton chunk kernel at 8,192 tokens and 16 value heads
// WHEN requests are added or the prompt doubles
// THEN the programs grow with (requests x heads x chunks) while the walk grows with the longest prompt alone.
func TestTritonChunkSpreadsItsProgramsAndWalksTheLongestPrompt(t *testing.T) {
	of := func(b, l int64) (walk, programs motif.Work) {
		w := tritonChunk(motif.Shape{M: b, N: l, K: b * l, Batch: 4, Groups: 16}, nil)
		if len(w) != 2 {
			t.Fatalf("%d launches, want the walk and the programs", len(w))
		}
		return w[0], w[1]
	}
	w1, p1 := of(1, 8192)
	if p1.Units != 16*128 {
		t.Errorf("%v programs, want one per head and 64-token chunk (%d)", p1.Units, 16*128)
	}
	w4, p4 := of(4, 8192)
	if p4.Units != 4*p1.Units || w4.Clocks != w1.Clocks {
		t.Errorf("4 requests: %v programs and a walk of %v; want %v and %v", p4.Units, w4.Clocks, 4*p1.Units, w1.Clocks)
	}
	if w2, p2 := of(1, 16384); p2.Units != 2*p1.Units || w2.Clocks <= w1.Clocks {
		t.Errorf("a doubled prompt: %v programs, walk %v", p2.Units, w2.Clocks)
	}
}
