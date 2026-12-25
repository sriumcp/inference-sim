package mamba2

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

func cost(t *testing.T, inst facts.Instance, s motif.Shape) motif.Work {
	t.Helper()
	s.Flags |= Tag(inst.Kernel)
	ws, err := motifs.Coster{}.CostAll(inst, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 1 {
		t.Fatalf("kernel %d: %d launches", inst.Kernel, len(ws))
	}
	return ws[0]
}

func near(a, b float64) bool { return a == b || (a-b)/b < 1e-9 && (b-a)/b < 1e-9 }

// The tile sets the engines' autotuners choose from (ssd_chunk_state.py, ssd_bmm.py, ssd_chunk_scan.py).
var tilesTried = []facts.Instance{
	{Tile: [3]uint16{32, 32, 32}, Warps: 4}, {Tile: [3]uint16{64, 64, 64}, Warps: 4}, {Tile: [3]uint16{64, 128, 32}, Warps: 4},
	{Tile: [3]uint16{64, 32, 32}, Warps: 2}, {Tile: [3]uint16{128, 128, 32}, Warps: 4}, {Tile: [3]uint16{128, 64, 32}, Warps: 4},
}

// GIVEN the chunked scan's MMA kernels WHEN their tile changes THEN the tensor work they do is the
// tile-free total the math states: chunk state 2·P·S·L per (chunk, head), bmm 2·L²·S per (chunk,
// group), and the chunk scan's state term 2·L·S·P plus a causal term between half and all of 2·L²·P
// per (chunk, head), exact at a tile of the whole chunk; and each grows linearly in the chunks. A tile
// wider than the dimension it covers (which SGLang prunes, prune_oversized_tiles) runs its masked
// remainder through the MMA, so it does at least the exact work.
func TestTheChunkKernelsDoTheirMathAtEveryTile(t *testing.T) {
	const p, st, l, h, g = 64, 128, 128, 16, 1
	for _, nc := range []int64{1, 7, 64} {
		for _, in := range tilesTried {
			fits := func(m, n int64) bool { return int64(in.Tile[0]) <= m && int64(in.Tile[1]) <= n }
			law := func(name string, got, want float64, exact bool) {
				if exact && !near(got, want) || !exact && got < want*(1-1e-12) {
					t.Errorf("%s nc %d tile %v: %v, want %v (exact %t)", name, nc, in.Tile, got, want, exact)
				}
			}
			in.Kernel = KernelChunkState
			w := cost(t, in, motif.Shape{M: nc, N: h, K: l, Batch: g, Wide: [3]int64{p, st}})
			law("chunk state", w.TCBF16*w.Units, float64(2*p*st*l*nc*h), fits(p, st))
			in.Kernel = KernelBmm
			w = cost(t, in, motif.Shape{M: nc, N: g, K: l, Wide: [3]int64{p, st}})
			law("bmm", w.TCBF16*w.Units, float64(2*l*l*st*nc*g), fits(l, l))
			in.Kernel = KernelChunkScan
			w = cost(t, in, motif.Shape{M: nc, N: h, K: l, Batch: g, Wide: [3]int64{p, st}})
			state, causal := float64(2*l*st*p*nc*h), float64(2*l*l*p*nc*h)
			got := w.TCBF16 * w.Units
			if !fits(l, p) {
				law("chunk scan", got, state+causal/2, false)
				continue
			}
			if got < state+causal/2 || got > state+causal*(1+1e-12) {
				t.Errorf("chunk scan nc %d tile %v: %v outside [%v, %v]", nc, in.Tile, got, state+causal/2, state+causal)
			}
			if in.Tile[0] == l && !near(got, state+causal) {
				t.Errorf("chunk scan at a whole-chunk tile: %v, want %v", got, state+causal)
			}
			// row tile i of the chunk's L/BLOCK_M reads the i+1 key tiles at or before it (the causal mask
			// skips the rest): BLOCK_M²·n(n+1)/2 query-key pairs a (chunk, head)
			if bm := int64(in.Tile[0]); l%bm == 0 && p%int64(in.Tile[1]) == 0 {
				n := l / bm
				if want := float64(2*p*nc*h) * float64(l*st+bm*bm*n*(n+1)/2); !near(got, want) {
					t.Errorf("chunk scan nc %d tile %v: %v, want %v (causal key tiles)", nc, in.Tile, got, want)
				}
			}
		}
	}
}

// GIVEN selective_state_update WHEN the requests grow THEN its bytes grow by exactly one request's
// state read and written (fp32 H·P·S, twice) plus its inputs and outputs, and its program count by
// ceil(P/BLOCK_M)·H a request: a decode's work is a constant per request (DESIGN_R4 §2.9 rule 1).
func TestTheStateUpdateIsConstantWorkPerRequest(t *testing.T) {
	const p, st, h, g = 64, 128, 16, 1
	for _, bm := range []uint16{4, 8, 32} {
		in := facts.Instance{Kernel: KernelSSU, Tile: [3]uint16{bm}, Warps: 1}
		one := cost(t, in, motif.Shape{M: 1, N: h, K: g, Wide: [3]int64{p, st}})
		if min := float64(2 * h * p * st * f32); one.HBM < min {
			t.Fatalf("one request moves %v bytes, under its state read and write %v", one.HBM, min)
		}
		for _, b := range []int64{2, 16, 513} {
			w := cost(t, in, motif.Shape{M: b, N: h, K: g, Wide: [3]int64{p, st}})
			if !near(w.HBM, one.HBM*float64(b)) || !near(w.Grid, one.Grid*float64(b)) || w.CC != one.CC {
				t.Fatalf("BLOCK_M %d, %d requests: bytes %v grid %v cc %v, one request %v %v %v", bm, b, w.HBM, w.Grid, w.CC, one.HBM, one.Grid, one.CC)
			}
		}
	}
}

// GIVEN state passing WHEN the serial run lengthens at fixed chunks THEN the loop's dependent chain
// is that run (one load per chunk after the previous update) and the bytes do not change; and the
// chain may not exceed the chunks.
func TestStatePassingChainsOverItsSerialRun(t *testing.T) {
	in := facts.Instance{Kernel: KernelStatePass, Tile: [3]uint16{256}, Warps: 4}
	s := motif.Shape{M: 64, N: 16, Batch: 1, Wide: [3]int64{64, 128}}
	var prev motif.Work
	for _, chain := range []int64{1, 8, 64} {
		s.K = chain
		w := cost(t, in, s)
		if w.UMchain != float64(chain) {
			t.Fatalf("chain %d: memory chain %v", chain, w.UMchain)
		}
		if chain > 1 && w.HBM != prev.HBM {
			t.Fatalf("chain %d moved the bytes: %v vs %v", chain, w.HBM, prev.HBM)
		}
		prev = w
	}
	s.K = 65
	s.Flags |= Tag(KernelStatePass)
	if _, err := (motifs.Coster{}).CostAll(in, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil); err == nil {
		t.Fatal("a chain longer than the chunks was priced")
	}
}

// GIVEN the family's tag WHEN it is read back THEN it names the kernel, and a flag word carrying
// another family's tag on the shared rows (bits 8-15 or 24-31) names none of the family's.
func TestTheTagNamesOneKernelAndNeverAnotherFamilys(t *testing.T) {
	for k := KernelConvFwd; k <= lastKernel; k++ {
		if got, ok := KernelOf(Tag(k) | motifs.FlagGraph); !ok || got != k {
			t.Fatalf("kernel %d read back as %d, %v", k, got, ok)
		}
		for _, other := range []uint32{1 << 8, 0x80 << 8, 1 << 24} {
			if _, ok := KernelOf(Tag(k) | other); ok {
				t.Fatalf("kernel %d with flags %#x was read as the family's", k, other)
			}
		}
	}
	if _, ok := KernelOf(0); ok {
		t.Fatal("no tag named a kernel")
	}
	if _, ok := KernelOf(uint32(lastKernel-KernelConvFwd+2) << TagShift); ok {
		t.Fatal("a tag past the family named a kernel")
	}
}

// GIVEN the prefill conv WHEN the launch carries masked programs (SGLang's grid over the longest
// sequence) THEN the grid grows and the work and bytes do not; and a sequence with a prefix adds its
// conv state's read.
func TestTheConvsMaskedProgramsAddNoWork(t *testing.T) {
	in := facts.Instance{Kernel: KernelConvFwd}
	base := motif.Shape{M: 8192 + 512, N: 1280, K: 4, Batch: 1024 + 64, Groups: 1024 + 64, Wide: [3]int64{2, 0}}
	a := cost(t, in, base)
	masked := base
	masked.Batch = 2 * 1024
	b := cost(t, in, masked)
	if b.Grid <= a.Grid || !near(b.CC*b.Units, a.CC*a.Units) || b.HBM != a.HBM {
		t.Fatalf("masked programs: grid %v -> %v, work %v -> %v, bytes %v -> %v", a.Grid, b.Grid, a.CC*a.Units, b.CC*b.Units, a.HBM, b.HBM)
	}
	pre := base
	pre.Wide[1] = 1
	if c := cost(t, in, pre); c.HBM != a.HBM+float64(1280*3*2) {
		t.Fatalf("a prefix adds %v bytes, want one conv state %d", c.HBM-a.HBM, 1280*3*2)
	}
}

// GIVEN state passing over the chunks WHEN more sequences start from a cached initial state THEN each
// adds exactly one fp32 H·P·S state read (metamorphic in the initial states).
func TestStatePassingReadsEachInitialStateOnce(t *testing.T) {
	const p, st, h = 64, 128, 16
	in := facts.Instance{Kernel: KernelStatePass, Tile: [3]uint16{64}, Warps: 4}
	base := cost(t, in, motif.Shape{M: 9, N: h, K: 9, Batch: 1, Wide: [3]int64{p, st}})
	for _, init := range []int64{1, 2, 5} {
		w := cost(t, in, motif.Shape{M: 9, N: h, K: 9, Batch: 1, Groups: init, Wide: [3]int64{p, st}})
		if !near(w.HBM-base.HBM, float64(init*h*p*st*f32)) {
			t.Errorf("%d initial states add %v bytes, want %v", init, w.HBM-base.HBM, init*h*p*st*f32)
		}
	}
}

// GIVEN SGLang's final-state recompute WHEN the sequences double at the same tail per sequence THEN its
// programs double (each sequence's state is its own tile grid over every head).
func TestTheFinalStateRecomputeRunsEverySequence(t *testing.T) {
	in := facts.Instance{Kernel: KernelStateVarlen, Tile: [3]uint16{32, 32, 32}, Warps: 4}
	a := cost(t, in, motif.Shape{M: 3, N: 16, K: 300, Batch: 1, Wide: [3]int64{64, 128}})
	b := cost(t, in, motif.Shape{M: 6, N: 16, K: 600, Batch: 1, Wide: [3]int64{64, 128}})
	if b.Grid != 2*a.Grid || a.Grid != 3*16*(64/32)*(128/32) {
		t.Errorf("grid %v for 3 sequences, %v for 6", a.Grid, b.Grid)
	}
}

// GIVEN the fused gated RMSNorm (_layer_norm_fwd_1pass_kernel) WHEN the rows grow THEN it reads x and the
// gate and writes the output once each (bf16) plus one fp32 rstd per row and group, and its programs
// take rows_per_block = min(next_pow2(ceil(M/(2·SMs))), 4) rows each: one row a program up to 2·SMs rows,
// four from 6·SMs+1 on.
func TestTheGatedNormPacksRowsPerProgram(t *testing.T) {
	const n, g, sms = 1024, 1, 132
	for _, c := range []struct{ m, rows int64 }{{1, 1}, {2 * sms, 1}, {2*sms + 1, 2}, {4 * sms, 2}, {6*sms + 1, 4}, {8192, 4}} {
		w := cost(t, facts.Instance{Kernel: KernelGatedNorm}, motif.Shape{M: c.m, N: n, K: g})
		if want := float64((c.m + c.rows - 1) / c.rows * g); w.Grid != want {
			t.Errorf("M %d: %v programs, want %v (%d rows each)", c.m, w.Grid, want, c.rows)
		}
		if want := float64(c.m*n*g*bf16*3 + c.m*g*f32); !near(w.HBM, want) {
			t.Errorf("M %d: %v bytes, want %v", c.m, w.HBM, want)
		}
	}
}

// GIVEN a verify of t rows a request (Groups 1: each row's state and conv window written to the
// intermediate buffers) WHEN it is costed beside the same rows run as one update writing the cache once
// (Groups 0) THEN it moves exactly t-1 more fp32 states (H·P·S) and t-1 more bf16 windows (C·(W-1)) a
// request, on the same programs; and the commit's scatters move each (request, layer) entry once read
// and once written, over ceil(n/1024) programs an entry, linear in requests and layers.
func TestAVerifyWritesEveryRowsStateAndTheCommitScattersEachOnce(t *testing.T) {
	const p, st, h, g, c, w = 64, 128, 16, 1, 16*64 + 2*128, 4
	ssuIn := facts.Instance{Kernel: KernelSSU, Tile: [3]uint16{8}, Warps: 1}
	convIn := facts.Instance{Kernel: KernelConvUpdate, Warps: 4}
	for _, b := range []int64{1, 7} {
		for _, tk := range []int64{1, 2, 4} {
			s0 := cost(t, ssuIn, motif.Shape{M: b, N: h, K: g, Batch: tk, Wide: [3]int64{p, st}})
			s1 := cost(t, ssuIn, motif.Shape{M: b, N: h, K: g, Batch: tk, Groups: 1, Wide: [3]int64{p, st}})
			if d := s1.HBM - s0.HBM; !near(d+1, float64((tk-1)*b*h*p*st*f32)+1) || s1.Grid != s0.Grid {
				t.Errorf("state update b %d t %d: %v more bytes, want %d; grid %v vs %v", b, tk, d, (tk-1)*b*h*p*st*f32, s1.Grid, s0.Grid)
			}
			c0 := cost(t, convIn, motif.Shape{M: b, N: c, K: w, Batch: tk})
			c1 := cost(t, convIn, motif.Shape{M: b, N: c, K: w, Batch: tk, Groups: 1})
			if d := c1.HBM - c0.HBM; !near(d+1, float64((tk-1)*b*c*(w-1)*bf16)+1) || c1.Grid != c0.Grid {
				t.Errorf("conv update b %d t %d: %v more bytes, want %d", b, tk, d, (tk-1)*b*c*(w-1)*bf16)
			}
		}
	}
	for _, k := range []struct {
		id facts.KernelID
		n  int64
		el float64
	}{{KernelStateScatter, h * p * st, f32}, {KernelConvScatter, c * (w - 1), bf16}} {
		in := facts.Instance{Kernel: k.id, Warps: 4}
		for _, b := range []int64{1, 5} {
			for _, layers := range []int64{1, 40} {
				x := cost(t, in, motif.Shape{M: b, N: k.n, K: layers})
				if !near(x.HBM, 2*float64(b*layers*k.n)*k.el) || x.Grid != float64(b*layers*((k.n+1023)/1024)) {
					t.Errorf("kernel %d b %d layers %d: %v bytes over %v programs", k.id, b, layers, x.HBM, x.Grid)
				}
			}
		}
	}
}

// GIVEN the commit of accepted states with one fused kernel, and with a gather and a put that index every element
// WHEN the requests grow THEN both grow in proportion, and the indexed commit moves at least the fused one's bytes in two
// launches and costs more instructions for the same state.
func TestAnIndexedCommitMovesTheSameStateInTwoDearerLaunches(t *testing.T) {
	commit := func(k facts.KernelID, requests, indexed int64) (launches int, bytes, cycles float64) {
		s := motif.Shape{M: requests, N: 16, K: 60, Groups: indexed, Wide: [3]int64{64, 128}, Flags: Tag(k)}
		ws, err := motifs.Coster{}.CostAll(facts.Instance{Kernel: k, Warps: 1}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			bytes, cycles = bytes+w.HBM, cycles+w.CC*w.Grid
		}
		return len(ws), bytes, cycles
	}
	for _, k := range []facts.KernelID{KernelStateScatter, KernelConvScatter} {
		_, fusedBytes, fusedCycles := commit(k, 8, 0)
		n, bytes, cycles := commit(k, 8, 1)
		if n != 2 || bytes < fusedBytes || cycles <= fusedCycles {
			t.Errorf("kernel %d indexed: %d launches, %v bytes, %v cycles; fused %v bytes, %v cycles", k, n, bytes, cycles, fusedBytes, fusedCycles)
		}
		if _, b, c := commit(k, 32, 1); !near(b, 4*bytes) || math.Abs(c/cycles-4) > 0.05 {
			t.Errorf("kernel %d indexed: 4 times the requests move %v times the bytes in %v times the cycles", k, b/bytes, c/cycles)
		}
	}
}
