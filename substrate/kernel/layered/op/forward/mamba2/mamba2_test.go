package mamba2

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math/rand"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm2 "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mamba2"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

func lowerer(t *testing.T, lib string) (*forward.Lowerer, *plan.LoweredLayer) {
	t.Helper()
	k := func(l, v string) plan.KernelImpl {
		return plan.KernelImpl{Library: l, Version: "x", Variant: v, Arch: "sm_90a", CodeHash: "h", Toolkit: "t"}
	}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{{Role: plan.RoleMamba2Core, Primitive: plan.PrimRecurrentUpdate,
		KernelImpl: k(lib, "triton.recurrent[jit]"),
		Shape:      plan.PrimitiveShape{Heads: 16, HeadDim: 64, KVHeads: 1, M: 128, N: 16*64 + 2*128, K: 4, Window: 128}}},
		ForwardRows: []plan.KernelImpl{k("pytorch", "aten")}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o, &p.Forward[0]
}

func lower(t *testing.T, o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) []op.Problem {
	t.Helper()
	ps, err := core(o, l, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

type mm2Kernel = facts.KernelID

func kernels(ps []op.Problem) map[uint32]op.Problem {
	m := map[uint32]op.Problem{}
	for _, p := range ps {
		if k, ok := mm2.KernelOf(p.Desc.Shape.Flags); ok {
			m[uint32(k)] = p
		}
	}
	return m
}

// GIVEN decode rows WHEN they are listed (one token on a computed context) or stated as totals, at any
// contexts THEN the core lowers the same problems: a decode's Mamba work is the conv update and the
// state update of one request whatever its context (DESIGN_R4 §2.9 rules 1-2), on both layouts.
func TestDecodesPriceTheSameListedOrAsTotalsAtAnyContext(t *testing.T) {
	for _, lib := range []string{LibrarySGLang, LibraryVLLM} {
		o, l := lowerer(t, lib)
		for _, b := range []int{1, 5, 64} {
			var listed []kernel.ReqShape
			var tot kernel.DecodeTotals
			for i := range b {
				c := 100 + 977*i
				listed = append(listed, kernel.ReqShape{Scheduled: 1, Computed: c, PromptLen: c})
				tot.Add(c, nil)
			}
			a := lower(t, o, l, &op.Shape{Prefill: listed})
			c := lower(t, o, l, &op.Shape{Decodes: tot})
			tot.Context *= 3
			d := lower(t, o, l, &op.Shape{Decodes: tot})
			if !reflect.DeepEqual(a, c) || !reflect.DeepEqual(c, d) || len(a) != 2 {
				t.Fatalf("%s, %d decodes: listed %+v, totals %+v, longer contexts %+v", lib, b, a, c, d)
			}
			if got := kernels(a)[uint32(mm2.KernelSSU)].Desc.Shape.M; got != int64(b) {
				t.Fatalf("%s: the state update runs %d rows for %d decodes", lib, got, b)
			}
		}
	}
}

// GIVEN prefill rows WHEN the engines cut them into chunks THEN SGLang's chunks run over the
// concatenated tokens, ceil(T/L) of them, with one serial run over all (grid batch 1), while vLLM's
// sit on each sequence's absolute multiples of L, at least SGLang's count, with a serial run of the
// longest sequence's chunks over a grid batch of the sequences; vLLM's count does not depend on the
// rows' order; and SGLang alone recomputes and scatters the final states.
func TestTheEnginesCutTheStepIntoChunksTheirOwnWay(t *testing.T) {
	sg, lsg := lowerer(t, LibrarySGLang)
	vl, lvl := lowerer(t, LibraryVLLM)
	r := rand.New(rand.NewSource(7))
	for range 200 {
		var rows []kernel.ReqShape
		var T, longest, pre int64
		for range 1 + r.Intn(6) {
			n, c := 2+r.Intn(3000), 0
			if r.Intn(2) == 0 {
				c = r.Intn(5000)
			}
			if c > 0 {
				pre++
			}
			rows = append(rows, kernel.ReqShape{Scheduled: n, Computed: c, PromptLen: n + c})
			T += int64(n)
			longest = max(longest, int64(n))
		}
		a := kernels(lower(t, sg, lsg, &op.Shape{Prefill: rows}))
		b := kernels(lower(t, vl, lvl, &op.Shape{Prefill: rows}))
		sp, vp := a[uint32(mm2.KernelStatePass)].Desc.Shape, b[uint32(mm2.KernelStatePass)].Desc.Shape
		if want := (T + 127) / 128; sp.M != want || sp.K != want || sp.Batch != 1 {
			t.Fatalf("sglang %v: chunks %d, chain %d, batch %d; want %d, %d, 1", rows, sp.M, sp.K, sp.Batch, want, want)
		}
		if vp.M < sp.M || vp.K < (longest+127)/128 || vp.K > vp.M || vp.Batch != int64(len(rows)) {
			t.Fatalf("vllm %v: chunks %d (sglang %d), chain %d, batch %d", rows, vp.M, sp.M, vp.K, vp.Batch)
		}
		if sp.Groups != pre || vp.Groups != pre {
			t.Fatalf("initial states read %d / %d, want %d", sp.Groups, vp.Groups, pre)
		}
		if _, ok := a[uint32(mm2.KernelStateVarlen)]; !ok {
			t.Fatal("sglang does not recompute the final states")
		}
		if _, ok := b[uint32(mm2.KernelStateVarlen)]; ok {
			t.Fatal("vllm recomputes the final states")
		}
		rev := append([]kernel.ReqShape(nil), rows...)
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		if c := kernels(lower(t, vl, lvl, &op.Shape{Prefill: rev})); !reflect.DeepEqual(c, b) {
			t.Fatalf("vllm's chunks depend on the rows' order: %v vs %v", rows, rev)
		}
	}
}

// GIVEN SGLang's layout WHEN no sequence carries a prefix THEN the chunk scan runs over the physical
// chunks; WHEN one does THEN over one more per sequence boundary off a multiple of L.
func TestSGLangsScanRunsOverLogicalChunksOnlyWithAPrefix(t *testing.T) {
	o, l := lowerer(t, LibrarySGLang)
	scan := func(rows ...kernel.ReqShape) (int64, int64) {
		k := kernels(lower(t, o, l, &op.Shape{Prefill: rows}))
		return k[uint32(mm2.KernelChunkScan)].Desc.Shape.M, k[uint32(mm2.KernelCumsum)].Desc.Shape.M
	}
	if s, c := scan(kernel.ReqShape{Scheduled: 100}, kernel.ReqShape{Scheduled: 100}); s != c || c != 2 {
		t.Fatalf("no prefix: scan %d, physical %d", s, c)
	}
	if s, c := scan(kernel.ReqShape{Scheduled: 100}, kernel.ReqShape{Scheduled: 100, Computed: 5}); s != c+1 {
		t.Fatalf("a prefix and a boundary at 100: scan %d, physical %d", s, c)
	}
	if s, c := scan(kernel.ReqShape{Scheduled: 128}, kernel.ReqShape{Scheduled: 100, Computed: 5}); s != c {
		t.Fatalf("a prefix and a boundary at 128: scan %d, physical %d", s, c)
	}
}

// GIVEN two steps WHEN the role's key is equal THEN the problems are equal (the core's cross-step memo
// is exact), over random mixed steps on both layouts.
func TestEqualKeysLowerEqualProblems(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	for _, lib := range []string{LibrarySGLang, LibraryVLLM} {
		o, l := lowerer(t, lib)
		seen := map[op.ContextKey][]op.Problem{}
		for range 400 {
			s := &op.Shape{}
			for range r.Intn(3) {
				s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: 1 + r.Intn(300), Computed: r.Intn(2) * r.Intn(400)})
			}
			for range r.Intn(4) {
				s.Decodes.Add(1+r.Intn(1000), nil)
			}
			if len(s.Prefill) == 0 && s.Decodes.Count == 0 {
				continue
			}
			k, ok := key(o, l, s)
			if !ok {
				t.Fatal("no key")
			}
			ps := lower(t, o, l, s)
			if prev, ok := seen[k]; ok && !reflect.DeepEqual(prev, ps) {
				t.Fatalf("%s: key %v lowers %+v and %+v", lib, k, prev, ps)
			}
			seen[k] = ps
		}
	}
}

// GIVEN a step stating speculative verifies beside decodes, or an entry on a library with no layout THEN
// the core refuses it rather than pricing it as something else.
func TestMixedVerifiesAndUnknownLayoutsAreRefused(t *testing.T) {
	o, l := lowerer(t, LibrarySGLang)
	var v kernel.DecodeTotals
	v.AddRows(500, 3, nil)
	if _, err := core(o, l, &op.Shape{Verifies: v, Decodes: kernel.DecodeTotals{Count: 1, Context: 9}}, nil); err == nil {
		t.Fatal("verifies beside decodes were priced")
	}
	l.KernelImpl.Library = "other"
	if _, err := core(o, l, &op.Shape{Decodes: kernel.DecodeTotals{Count: 1, Context: 5}}, nil); err == nil {
		t.Fatal("an entry with no layout was priced")
	}
}

// GIVEN n verifies of w rows each (stated by width totals) at any contexts WHEN the core lowers them, on
// both layouts THEN it runs the conv update and the state update once each over the n requests, w tokens a
// request, writing the intermediate buffers (Groups 1) and nothing else; the problems do not depend on
// the contexts (a verify's Mamba work is per-request constant work, DESIGN_R4 §2.9); and in a full graph
// they run the graph's padded requests.
func TestVerifiesRunTheUpdatesOverEveryRowFromTheCountAlone(t *testing.T) {
	for _, lib := range []string{LibrarySGLang, LibraryVLLM} {
		o, l := lowerer(t, lib)
		o.Plan.Graphs.Buckets = []int{1, 2, 4, 8, 16}
		for _, n := range []int{1, 3, 8} {
			for _, w := range []int{2, 4} {
				var a, b kernel.DecodeTotals
				for i := range n {
					a.AddRows(100+i*37, w, nil)
					b.AddRows(9000+i*991, w, nil)
				}
				pa := lower(t, o, l, &op.Shape{Verifies: a})
				pb := lower(t, o, l, &op.Shape{Verifies: b})
				if !reflect.DeepEqual(pa, pb) || len(pa) != 2 {
					t.Fatalf("%s n %d w %d: contexts change the problems: %+v vs %+v", lib, n, w, pa, pb)
				}
				k := kernels(pa)
				for _, id := range []mm2Kernel{mm2.KernelConvUpdate, mm2.KernelSSU} {
					sh := k[uint32(id)].Desc.Shape
					if sh.M != int64(n) || sh.Batch != int64(w) || sh.Groups != 1 {
						t.Fatalf("%s kernel %d: %+v for %d verifies of %d", lib, id, sh, n, w)
					}
				}
				s := &op.Shape{Verifies: a}
				s.Counts = op.Counts{Tokens: n * w, Padded: n * w, Requests: n, Launch: plan.LaunchGraph}
				if n == 3 {
					s.Padded = 4 * w // the engine pads to the 4-request graph
				}
				want := int64(n)
				if n == 3 {
					want = 4
				}
				if got := kernels(lower(t, o, l, s))[uint32(mm2.KernelSSU)].Desc.Shape.M; got != want {
					t.Fatalf("%s graphed %d verifies of %d: %d requests, want %d", lib, n, w, got, want)
				}
			}
		}
	}
}

// GIVEN n verifies of w rows WHEN they are listed (w rows on a finished prompt), stated by width totals,
// or split between the two THEN the core and the commit lower the same problems (metamorphic); a listed
// row still prefilling, or of another width, beside them is refused on SGLang, which schedules no such step;
// and the commit scatters every
// verifying request's state and window over every Mamba layer, nothing on a step with no verify.
func TestListedVerifiesPriceAsTotalsAndTheCommitScattersEachRequest(t *testing.T) {
	cm := plan.LoweredLayer{Role: plan.RoleMamba2Commit, Primitive: plan.PrimRecurrentUpdate,
		Shape: plan.PrimitiveShape{Experts: 40, Heads: 16, HeadDim: 64, M: 128, N: 16*64 + 2*128, K: 4}}
	for _, lib := range []string{LibrarySGLang, LibraryVLLM} {
		o, l := lowerer(t, lib)
		cm.KernelImpl = l.KernelImpl
		both := func(s *op.Shape) []op.Problem {
			ps := lower(t, o, l, s)
			c, err := commit(o, &cm, s, nil)
			if err != nil {
				t.Fatal(err)
			}
			return append(ps, c...)
		}
		for _, n := range []int{1, 5} {
			for _, w := range []int{2, 4} {
				var tot kernel.DecodeTotals
				var listed []kernel.ReqShape
				for i := range n {
					tot.AddRows(8192+i, w, nil)
					listed = append(listed, kernel.ReqShape{Scheduled: w, Computed: 8192 + i, PromptLen: 8192})
				}
				a := both(&op.Shape{Verifies: tot})
				if b := both(&op.Shape{Prefill: listed}); !reflect.DeepEqual(a, b) {
					t.Fatalf("%s n %d w %d: listed %+v vs totals %+v", lib, n, w, b, a)
				}
				var some kernel.DecodeTotals
				some.AddRows(8192, w, nil)
				if b := both(&op.Shape{Verifies: some, Prefill: listed[1:]}); !reflect.DeepEqual(a, b) {
					t.Fatalf("%s n %d w %d: split %+v vs totals %+v", lib, n, w, b, a)
				}
				k := kernels(a)
				for _, id := range []mm2Kernel{mm2.KernelStateScatter, mm2.KernelConvScatter} {
					if sh := k[uint32(id)].Desc.Shape; sh.M != int64(n) || sh.K != 40 {
						t.Fatalf("%s commit kernel %d: %+v for %d verifies", lib, id, sh, n)
					}
				}
				for _, other := range []kernel.ReqShape{{Scheduled: 300, Computed: 100, PromptLen: 8192}, {Scheduled: w + 1, Computed: 8192, PromptLen: 8192}} {
					_, err := core(o, l, &op.Shape{Prefill: append(append([]kernel.ReqShape(nil), listed...), other)}, nil)
					if refused := err != nil; refused != (lib == LibrarySGLang) {
						t.Fatalf("%s: verifies beside %+v refused: %v", lib, other, err)
					}
				}
			}
		}
		if c, err := commit(o, &cm, &op.Shape{Prefill: []kernel.ReqShape{{Scheduled: 1, Computed: 9000, PromptLen: 8192}}}, nil); err != nil || len(c) != 0 {
			t.Fatalf("%s: a step with no verify commits %+v (%v)", lib, c, err)
		}
	}
}

// GIVEN random prefill rows WHEN each engine lowers them THEN (differential, against a walk over every
// token's position) vLLM's chunks are the distinct absolute chunk indices floor(pos/L) each sequence's
// tokens touch, summed, and its serial run the most any one sequence touches; SGLang's final-state
// recompute covers, per sequence, the tokens from the last chunk boundary of the concatenated batch it
// crosses to its end; and the prefill conv launches every sequence at the longest's programs on SGLang
// (a 2-D grid of sequences by token blocks) but only the programs with tokens on vLLM, both covering
// each sequence's ceil(n/8) busy programs.
func TestTheChunkGeometryMatchesATokenWalk(t *testing.T) {
	sg, lsg := lowerer(t, LibrarySGLang)
	vl, lvl := lowerer(t, LibraryVLLM)
	r := rand.New(rand.NewSource(3))
	const L, blk = 128, 8
	for range 300 {
		var rows []kernel.ReqShape
		var chunks, chain, tail, busy, longest, at int64
		for range 1 + r.Intn(5) {
			n, c := 2+r.Intn(700), r.Intn(2)*r.Intn(900) // a one-token row on a context is a decode
			rows = append(rows, kernel.ReqShape{Scheduled: n, Computed: c, PromptLen: n + c})
			seen := map[int]bool{}
			for p := c; p < c+n; p++ {
				seen[p/L] = true
			}
			chunks += int64(len(seen))
			chain = max(chain, int64(len(seen)))
			end := at + int64(n)
			for p := at; p < end; p++ {
				if p/L == (end-1)/L {
					tail++
				}
			}
			at = end
			busy += (int64(n) + blk - 1) / blk
			longest = max(longest, int64(n))
		}
		v := kernels(lower(t, vl, lvl, &op.Shape{Prefill: rows}))
		s := kernels(lower(t, sg, lsg, &op.Shape{Prefill: rows}))
		if vp := v[uint32(mm2.KernelStatePass)].Desc.Shape; vp.M != chunks || vp.K != chain {
			t.Fatalf("vllm %v: chunks %d, chain %d; want %d, %d", rows, vp.M, vp.K, chunks, chain)
		}
		if got := s[uint32(mm2.KernelStateVarlen)].Desc.Shape.K; got != tail {
			t.Fatalf("sglang %v: final-state tail %d, want %d", rows, got, tail)
		}
		sc, vc := s[uint32(mm2.KernelConvFwd)].Desc.Shape, v[uint32(mm2.KernelConvFwd)].Desc.Shape
		if sc.Groups != busy || vc.Groups != busy || vc.Batch != busy || sc.Batch != int64(len(rows))*((longest+blk-1)/blk) {
			t.Fatalf("%v: conv sglang launched %d busy %d, vllm launched %d busy %d; busy %d", rows, sc.Batch, sc.Groups, vc.Batch, vc.Groups, busy)
		}
	}
}

// GIVEN a decode-only step of 5 requests captured in an 8-row graph WHEN it replays THEN the conv
// update and the state update run the graph's 8 rows; eager, they run the 5 requests.
func TestAGraphedDecodeRunsItsCapturedRows(t *testing.T) {
	for _, lib := range []string{LibrarySGLang, LibraryVLLM} {
		o, l := lowerer(t, lib)
		o.Plan.Graphs.Buckets = []int{1, 2, 4, 8, 16}
		for _, c := range []struct {
			launch plan.Launch
			want   int64
		}{{plan.LaunchGraph, 8}, {plan.LaunchEager, 5}} {
			s := &op.Shape{Decodes: kernel.DecodeTotals{Count: 5, Context: 5000}}
			s.Counts = op.Counts{Tokens: 5, Padded: 5, Requests: 5, Launch: c.launch}
			k := kernels(lower(t, o, l, s))
			if a, b := k[uint32(mm2.KernelSSU)].Desc.Shape.M, k[uint32(mm2.KernelConvUpdate)].Desc.Shape.M; a != c.want || b != c.want {
				t.Fatalf("%s %s: state update %d rows, conv update %d; want %d", lib, c.launch, a, b, c.want)
			}
		}
	}
}

// GIVEN a commit that folds a record only once it might overflow WHEN the verify widens THEN more requests fold, and all
// of them do once two verifies fill the record; their convolution windows always go at once.
func TestARecordFoldsMoreOftenTheWiderTheVerify(t *testing.T) {
	cm := plan.LoweredLayer{Role: plan.RoleMamba2Commit, Primitive: plan.PrimRecurrentUpdate,
		Shape: plan.PrimitiveShape{Experts: 30, Heads: 8, HeadDim: 128, M: 128, N: 1536, K: 4, Dtype: plan.DtypeFP32, Window: shapeflag.CommitFoldsRecord}}
	const n = 32
	last := int64(0)
	for w := 2; w <= 9; w++ {
		c, err := commit(&forward.Lowerer{}, &cm, &op.Shape{Verifies: kernel.DecodeTotals{Count: n, Width: w}}, nil)
		if err != nil || len(c) != 2 {
			t.Fatalf("width %d: %d launches (%v)", w, len(c), err)
		}
		folds, windows := c[0].Desc.Shape.M, c[1].Desc.Shape.M
		if folds < last || folds > n || windows != n {
			t.Errorf("width %d: %d folds after %d, %d windows of %d", w, folds, last, windows, n)
		}
		last = folds
	}
	if last != n {
		t.Errorf("two verifies of 9 rows overflow the record, yet %d of %d fold", last, n)
	}
}

// GIVEN verifies, plain decodes and prompts scheduled in one step on vLLM's layout
// WHEN the core lowers it
// THEN it runs exactly the verifies' two launches and the prompts' own (metamorphic: a step of each alone), the decodes one row
// more each of the two; the launches are captured in a full graph and in no other step; and the step's key tells it from every
// step that lowers otherwise.
func TestVLLMRunsVerifiesBesidePrompts(t *testing.T) {
	o, l := lowerer(t, LibraryVLLM)
	r := rand.New(rand.NewSource(3))
	type seen struct {
		ps []op.Problem
		s  op.Shape
	}
	keys := map[op.ContextKey]seen{}
	for range 300 {
		var ver, dec kernel.DecodeTotals
		w := 2 + r.Intn(5)
		for range 1 + r.Intn(4) {
			ver.AddRows(8192, w, nil)
		}
		for range r.Intn(3) {
			dec.Add(9000, nil)
		}
		var prompts []kernel.ReqShape
		for range 1 + r.Intn(3) {
			prompts = append(prompts, kernel.ReqShape{Scheduled: 2 + r.Intn(900), Computed: 128 * r.Intn(3), PromptLen: 8192})
		}
		mixed := op.Shape{Verifies: ver, Decodes: dec, Prefill: prompts, Counts: op.Counts{Launch: plan.LaunchPiecewise}}
		ps := lower(t, o, l, &mixed)
		joined := ver
		for range dec.Count {
			joined.AddRows(8192, w, nil)
		}
		want := append(lower(t, o, l, &op.Shape{Verifies: joined}), lower(t, o, l, &op.Shape{Prefill: prompts})...)
		if !reflect.DeepEqual(ps, want) {
			t.Fatalf("%d verifies of %d, %d decodes, prompts %+v: %+v, want %+v", ver.Count, w, dec.Count, prompts, ps, want)
		}
		k, ok := key(o, l, &mixed)
		if p, dup := keys[k]; !ok || dup && !reflect.DeepEqual(p.ps, ps) {
			t.Fatalf("steps %+v and %+v share the key %v", p.s, mixed, k)
		}
		keys[k] = seen{ps, mixed}
	}
	full := op.Shape{Counts: op.Counts{Tokens: 6, Padded: 6, Requests: 1, Launch: plan.LaunchGraph}}
	full.Verifies.AddRows(8192, 6, nil)
	for _, p := range lower(t, o, l, &full) {
		if p.Desc.Shape.Flags&motifs.FlagGraph == 0 {
			t.Errorf("a full graph launched %+v on its own", p.Desc)
		}
	}
}

// GIVEN a prompt under prefix caching on vLLM's layout, its mamba block a multiple of the scan's chunk or not
// WHEN the chunk that ends it is lowered, and one that does not
// THEN the ending chunk keeps the state at the last block boundary below the prompt's end: three launches more, which move that
// state and window and every prompt's final state twice, and one scan chunk more where the boundary is none of the scan's; the
// other chunk, and every chunk with no prefix caching, runs as before.
func TestVLLMKeepsTheStateAtTheLastReusableBlock(t *testing.T) {
	o, l := lowerer(t, LibraryVLLM)
	const state, window, L = 16 * 64 * 128, (16*64 + 2*128) * 3, 128
	for _, c := range []struct{ scheduled, computed, prompt, block, extra int }{
		{8192, 0, 8192, 128, 0}, {8193, 0, 8193, 128, 0}, {4096, 4096, 8192, 64, 1}, {200, 0, 200, 192, 1}, {4096, 0, 8192, 64, -1}, {60, 0, 60, 64, -1},
	} {
		s := &op.Shape{Prefill: []kernel.ReqShape{{Scheduled: c.scheduled, Computed: c.computed, PromptLen: c.prompt}, {Scheduled: 40, PromptLen: 100}}}
		l.Shape.Experts = 0
		off := lower(t, o, l, s)
		l.Shape.Experts = c.block
		on := lower(t, o, l, s)
		if c.extra < 0 {
			if !reflect.DeepEqual(on, off) {
				t.Errorf("%+v keeps a state: %+v", c, on)
			}
			continue
		}
		if len(on) != len(off)+3 {
			t.Fatalf("%+v: %d launches, %d without prefix caching", c, len(on), len(off))
		}
		if a, b := kernels(on)[uint32(mm2.KernelChunkScan)].Desc.Shape.M, kernels(off)[uint32(mm2.KernelChunkScan)].Desc.Shape.M; a != b+int64(c.extra) {
			t.Errorf("%+v: %d scan chunks, %d without the checkpoint", c, a, b)
		}
		var moved int64
		for _, p := range on[len(off):] {
			moved += p.Desc.Shape.K
		}
		if want := int64(2*2*state*4 + state*4 + window*2); moved != want {
			t.Errorf("%+v: %d bytes written, want %d", c, moved, want)
		}
	}
	l.Shape.Experts = 0
}
