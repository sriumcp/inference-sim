package gdn

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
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
	for k := KernelConvUpdate; k <= KernelCuteDecode; k++ {
		f := Tag(k) | motifs.FlagGraph
		if got, ok := KernelOf(f); !ok || got != k {
			t.Errorf("kernel %d: KernelOf(%#x) = %d, %v", k, f, got, ok)
		}
		if _, ok := KernelOf(f | 1<<24); ok {
			t.Errorf("kernel %d: a tag with bits 24-31 set was claimed", k)
		}
	}
	for _, f := range []uint32{0, motifs.FlagGraph, uint32(KernelCuteDecode-KernelConvUpdate+2) << TagShift} {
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

// GIVEN the Triton chunk kernels at 8,192 tokens and 16 value heads
// WHEN requests are added or the prompt doubles
// THEN the bytes follow the tokens, a longer prompt takes longer even where the added requests would fit beside it, since a
// request's chunks are walked in turn, and no launch is priced without programs.
func TestTritonChunkWalksAPromptAndSpreadsRequests(t *testing.T) {
	of := func(b, l int64) (longest, bytes float64) {
		for _, w := range tritonChunk(motif.Shape{M: b, N: l, K: b * l, Batch: 4, Groups: 16}, 148, nil) {
			if w.Units <= 0 {
				t.Fatalf("a launch of no programs: %+v", w)
			}
			longest, bytes = longest+w.Clocks+w.Tail, bytes+w.HBM
		}
		return longest, bytes
	}
	one, io := of(1, 8192)
	more, ioMore := of(2, 8192)
	long, ioLong := of(1, 16384)
	if ioMore != 2*io || ioLong <= 1.9*io || ioLong > 2*io {
		t.Errorf("bytes %.0f, of two requests %.0f, of a doubled prompt %.0f", io, ioMore, ioLong)
	}
	if more < one || long <= more {
		t.Errorf("clocks %.0f, of two requests %.0f, of a doubled prompt %.0f", one, more, long)
	}
}

// blackwellWork is one launch of kernel k at s on a B200: its clocks and its bytes.
func blackwellWork(t *testing.T, k facts.KernelID, s motif.Shape) motif.Work {
	t.Helper()
	ws, err := motifs.Coster{}.CostAll(facts.Instance{Kernel: k}, s, motif.Load{}, facts.KernelFacts{},
		&motif.Env{SMs: 148, Chip: &hardware.Chip{ComputeCapability: "10.0"}}, nil)
	if err != nil || len(ws) != 1 {
		t.Fatalf("kernel %d at %+v: %d launches, %v", k, s, len(ws), err)
	}
	return ws[0]
}

// GIVEN FlashInfer's chunked delta rule on Blackwell
// WHEN few programs leave most SMs idle, then as many as fill a quarter of them, and with state checkpoints
// THEN a long prompt is cut into pieces, and takes less than walking it, only where SMs are idle and no checkpoint is
// written; a short one never costs less for running in pieces; and past the SMs the walk comes in waves.
func TestTheBlackwellChunkKernelCutsALongPromptWhereSMsAreIdle(t *testing.T) {
	clocks := func(b, l, hv, checkpoints int64) float64 {
		return blackwellWork(t, KernelChunk, motif.Shape{M: b, N: l, K: b * l, Batch: hv / 4, Groups: hv, Wide: [3]int64{checkpoints}}).Clocks
	}
	const long = 32768
	if cut, walked := clocks(1, long, 16, 0), clocks(1, long, 16, 1); cut >= walked/2 {
		t.Errorf("one request of 16 heads: %.0f clocks in pieces, %.0f walked", cut, walked)
	}
	if a, b := clocks(3, long, 16, 0), clocks(3, long, 16, 1); a != b {
		t.Errorf("48 programs on 148 SMs: %.0f clocks, %.0f walked; they are not cut", a, b)
	}
	if a, b := clocks(1, 256, 16, 0), clocks(1, 256, 16, 1); a < b {
		t.Errorf("256 tokens: %.0f clocks in pieces, %.0f walked", a, b)
	}
	if one, four := clocks(8, long, 16, 0), clocks(37, long, 16, 0); four < 3.9*one || four > 4.1*one {
		t.Errorf("592 programs take %.0f clocks, 128 %.0f; want four waves", four, one)
	}
	if a, b := clocks(8, long, 16, 0), clocks(8, 2*long, 16, 0); b <= 1.8*a || b >= 2*a {
		t.Errorf("a doubled prompt takes %.0f clocks, from %.0f", b, a)
	}
}

// GIVEN FlashInfer's one-token update on Blackwell WHEN a verify walks more tokens a request
// THEN each further token adds the same clocks and one written state, while the state is read once; an fp32 state moves twice the
// bytes a bf16 one does; and Hopper, which runs another kernel, refuses a bf16 state.
func TestTheBlackwellUpdateReadsAStateOnceAndWritesItEachToken(t *testing.T) {
	at := func(q int64, in plan.Dtype) motif.Work {
		return blackwellWork(t, KernelCuteDecode, motif.Shape{M: 32, N: 8, K: 32, Batch: q, In: in})
	}
	one, two, three, four := at(1, "bf16"), at(2, "bf16"), at(3, "bf16"), at(4, "bf16")
	if a, b := three.Clocks-two.Clocks, four.Clocks-three.Clocks; math.Abs(a-b) > 1 || a <= 0 || two.Clocks <= one.Clocks {
		t.Errorf("clocks at 1 to 4 tokens: %.0f, %.0f, %.0f, %.0f", one.Clocks, two.Clocks, three.Clocks, four.Clocks)
	}
	if step, read := two.HBM-one.HBM, 2*one.HBM-two.HBM; math.Abs(four.HBM-one.HBM-3*step) > 1 || read <= 0 || read >= step {
		t.Errorf("bytes at 1, 2 and 4 tokens: %.0f, %.0f, %.0f", one.HBM, two.HBM, four.HBM)
	}
	if wide := at(1, "fp32"); wide.HBM < 1.9*one.HBM || wide.HBM > 2*one.HBM {
		t.Errorf("an fp32 state moves %.0f bytes, a bf16 one %.0f", wide.HBM, one.HBM)
	}
	if _, err := hopperUpdate(1, 1, "bf16"); err == nil {
		t.Error("Hopper's update of a bf16 state, which no kernel here does, was priced")
	}
}

func hopperUpdate(requests, tokens int64, state plan.Dtype) (motif.Work, error) {
	ws, err := motifs.Coster{}.CostAll(facts.Instance{Kernel: KernelCuteDecode}, motif.Shape{M: requests, N: 8, K: 32, Batch: tokens, In: state},
		motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132, Chip: &hardware.Chip{ComputeCapability: "9.0"}}, nil)
	if err != nil || len(ws) != 1 {
		return motif.Work{}, errors.Join(err, fmt.Errorf("%d launches", len(ws)))
	}
	return ws[0], nil
}

// GIVEN FlashInfer's one-token update on Hopper, whose state is fp32
// WHEN more requests, or more tokens a request, are updated
// THEN the bytes and the work follow the requests; a verify reads the state once and writes it after every token, and works
// through each of them.
func TestTheHopperUpdateReadsAStateOnceAndWritesItEachToken(t *testing.T) {
	at := func(requests, tokens int64) motif.Work {
		w, err := hopperUpdate(requests, tokens, "fp32")
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	const state = 32 * 128 * 128 * 4
	one, two, four := at(32, 1), at(32, 2), at(32, 4)
	if a, b := at(64, 1).HBM, one.HBM; math.Abs(a-2*b) > 0.01*a {
		t.Errorf("64 requests move %.0f bytes, 32 move %.0f", a, b)
	}
	if one.HBM < 32*2*state || one.HBM > 32*2.2*state {
		t.Errorf("32 requests move %.0f bytes; reading and writing their states is %d", one.HBM, 32*2*state)
	}
	if step := two.HBM - one.HBM; step < 32*state || step > 32*1.2*state || math.Abs(four.HBM-one.HBM-3*step) > 1 {
		t.Errorf("bytes at 1, 2 and 4 tokens: %.0f, %.0f, %.0f; want a state written for each more", one.HBM, two.HBM, four.HBM)
	}
	ops := func(w motif.Work) float64 { return w.Grid * w.CC }
	if a, b := ops(two), ops(four); a < 1.5*ops(one) || b < 1.5*a {
		t.Errorf("instructions at 1, 2 and 4 tokens: %.0f, %.0f, %.0f", ops(one), a, b)
	}
	if a, b := ops(at(1, 1)), ops(at(1000, 1)); b < 500*a {
		t.Errorf("a thousand requests take %.0f instructions, one %.0f", b, a)
	}
}

// GIVEN verifies of growing width WHEN they keep the state after every token, or record rows for the commit to replay
// THEN the bytes a further token adds are a whole state in the first case and two orders of magnitude less in the
// others; reconstructing the outputs from the state reads it once and never writes it, however many rows were recorded.
func TestARecordingVerifyMovesTheStateOnce(t *testing.T) {
	const state = 64 * 128 * 128 * 2
	bytes := func(q, kind, past int64) float64 {
		w := work(t, KernelSpecVerify, motif.Shape{M: 1, N: q, K: 12288, Batch: 16, Groups: 64, Wide: [3]int64{4, kind, past}, In: "bf16"}, 132)
		return w[1].HBM
	}
	for q := int64(2); q <= 6; q++ {
		if d := bytes(q, KeepStates, 0) - bytes(q-1, KeepStates, 0); d < state {
			t.Errorf("width %d: a kept state adds %v bytes, less than the state's %d", q, d, state)
		}
		for _, kind := range []int64{RecordInputs, RecordUpdates} {
			if d := bytes(q, kind, 0) - bytes(q-1, kind, 0); d <= 0 || d > state/20 {
				t.Errorf("width %d, record %d: a token adds %v bytes against a state of %d", q, kind, d, state)
			}
			if b := bytes(q, kind, 0); b < state || b > 1.5*state {
				t.Errorf("width %d, record %d: %v bytes, want about one state of %d", q, kind, b, state)
			}
		}
	}
	if bytes(4, RecordUpdates, 6) <= bytes(4, RecordUpdates, 0) {
		t.Error("rows recorded before the step cost nothing to replay")
	}
}
