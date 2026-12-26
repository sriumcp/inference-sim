package csa_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// byToken is sparse's attention entries (the index, the two attentions and the metadata) with every new token a row of its own.
func byToken(t *testing.T) (*forward.Lowerer, []plan.LoweredLayer) {
	t.Helper()
	_, ls := sparse(t, 0, 0)
	p := &plan.PoolPlan{ForwardRows: rows, Forward: []plan.LoweredLayer{ls[0], ls[1], ls[2], ls[4]}}
	for i := range p.Forward {
		p.Forward[i].Shape.KVHeads = shapeflag.TokenRows
	}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o, p.Forward
}

// GIVEN an engine that attends every new token as a query row of its own
// WHEN requests each bring n tokens on c computed ones, as listed requests or as verifies stated by totals
// THEN both statements lower alike, and to the launches of n one-token decoders a request at the same positions, on as many
// rows of the same length; only the keys read differ, which one request's rows share.
func TestEveryNewTokenIsAttendedAsADecoder(t *testing.T) {
	o, ls := byToken(t)
	for _, reqs := range []int{1, 7} {
		for _, n := range []int{1, 3, 200} {
			for _, c := range []int{0, 60, 9000} {
				prompt := listed(reqs, n, c)
				totals := &op.Shape{Counts: prompt.Counts, Verifies: kernel.DecodeTotals{Count: reqs, Width: n, Context: int64(reqs * (c + n)), Longest: c + n}}
				decoders := &op.Shape{Counts: prompt.Counts}
				for j := range n {
					decoders.Prefill = append(decoders.Prefill, listed(reqs, 1, c+j).Prefill...)
				}
				for i := range ls {
					a, b, d := problems(t, o, &ls[i], prompt), problems(t, o, &ls[i], totals), problems(t, o, &ls[i], decoders)
					if len(a) == 0 || len(a) != len(b) || len(a) != len(d) {
						t.Fatalf("%d requests of %d on %d, %s: %d launches listed, %d by totals, %d as decoders", reqs, n, c, ls[i].Role, len(a), len(b), len(d))
					}
					for k := range a {
						x, y := a[k].Desc.Shape, d[k].Desc.Shape
						if x != b[k].Desc.Shape {
							t.Errorf("%d requests of %d on %d, %s launch %d: listed %+v, by totals %+v", reqs, n, c, ls[i].Role, k, x, b[k].Desc.Shape)
						}
						if x.Coll.Bytes > y.Coll.Bytes || n > 1 && x.Coll.Bytes > 0 && x.Coll.Bytes == y.Coll.Bytes {
							t.Errorf("%d requests of %d on %d, %s launch %d: reads %d distinct tokens, its decoders %d", reqs, n, c, ls[i].Role, k, x.Coll.Bytes, y.Coll.Bytes)
						}
						x.Coll, x.Groups, y.Groups = y.Coll, 0, 0
						if ls[i].Role == plan.RoleSparseMLA {
							x.Groups, y.Groups = a[k].Desc.Shape.Groups, d[k].Desc.Shape.Groups // the heads
						}
						if x != y {
							t.Errorf("%d requests of %d on %d, %s launch %d: %+v, its decoders %+v", reqs, n, c, ls[i].Role, k, x, y)
						}
					}
				}
			}
		}
	}
}

// GIVEN such an engine and rows on growing contexts
// WHEN the attention is lowered
// THEN an indexed layer reads at most its window and the index's records a row, a window-only layer its window, and
// neither changes once the context holds them; the distinct tokens read never exceed those cached.
func TestARowReadsNoMoreThanItsWindowAndTheIndex(t *testing.T) {
	o, ls := byToken(t)
	for i, most := range map[int]int64{1: 128 + 1024, 2: 128} {
		var before int64
		for _, c := range []int{0, 10, 130, 2000, 4224, 9000, 200000} {
			ps := problems(t, o, &ls[i], listed(2, 5, c))
			got := ps[len(ps)-1].Desc.Shape
			if got.N < before || got.N > most || c >= 4224 && got.N != most {
				t.Errorf("entry %d on %d tokens reads %d a row after %d, at most %d", i, c, got.N, before, most)
			}
			if cached := int64(2 * (c + 5)); got.Coll.Bytes <= 0 || got.Coll.Bytes > cached+cached/4 {
				t.Errorf("entry %d on %d tokens reads %d distinct tokens of %d cached and their records", i, c, got.Coll.Bytes, cached)
			}
			before = got.N
		}
	}
}
