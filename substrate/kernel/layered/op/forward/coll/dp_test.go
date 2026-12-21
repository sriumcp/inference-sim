package coll_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	mcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

var aten = plan.KernelImpl{Library: "pytorch", Variant: "aten", CodeHash: "a", Toolkit: "t", Version: "1", Arch: "sm_90a"}

// dpPair is a gather and scatter of hidden h over n ranks, sampled rows when m is 1.
func dpPair(n, h, m int) *plan.PoolPlan {
	col := &plan.Collective{Group: n}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{
		{Role: plan.RoleDPGather, KernelImpl: row, Shape: plan.PrimitiveShape{N: h, M: m}, Collective: col},
		{Role: plan.RoleDPScatter, KernelImpl: row, Shape: plan.PrimitiveShape{N: h, M: m}, Collective: col},
	}, ForwardRows: []plan.KernelImpl{aten}}
	p.Graphs.Buckets = []int{1, 2, 4, 8, 16, 24, 32}
	return p
}

// GIVEN the attention data-parallel gather and scatter of hidden 7168 over 8 ranks, for this rank's
// padded rows 1..40 with the group's rows unstated, stated or stated below this rank's, in a full
// graph, eagerly and between captured pieces, and the head's gather of the sampled rows
// WHEN Layer 5 lowers them
// THEN the group's rows are GroupTokens (at least this rank's; n x this rank's when unstated), or n x
// the requests for the sampled rows; a piecewise (prefill-graph) step gathers by one all-gather and
// combines by one reduce-scatter of those rows (MAX_LEN), while a graphed or eager step, and the
// sampled rows always, zero-fill a buffer of them, copy this rank's rows in and all-reduce it, then
// all-reduce and copy this rank's rows out (SUM_LEN; the sampled rows' scatter is the copy alone);
// every collective moves rows x 7168 x 2 bytes over the 8 ranks; captured unless eager.
func TestTheAttentionDPGatherAndScatterMoveTheGroupsRows(t *testing.T) {
	const n, h = 8, 7168
	for _, launch := range []plan.Launch{plan.LaunchGraph, plan.LaunchEager, plan.LaunchPiecewise} {
		for own := 1; own <= 40; own++ {
			for _, group := range []int{0, 5 * own, own - 1} {
				for _, sampled := range []bool{false, true} {
					m := 0
					if sampled {
						m = 1
					}
					p := dpPair(n, h, m)
					o, err := forward.New(p)
					if err != nil {
						t.Fatal(err)
					}
					c := &op.Counts{Tokens: own, Padded: own, Requests: (own + 1) / 2, Launch: launch, GroupTokens: group}
					t0 := o.Padded(c)
					rows := int64(n) * t0
					if group > 0 {
						rows = max(int64(group), t0)
					}
					mine := t0
					if sampled {
						rows, mine = int64(n*c.Requests), int64(c.Requests)
					}
					g, err := o.Counts(&p.Forward[0], c, nil)
					if err != nil {
						t.Fatal(err)
					}
					s, err := o.Counts(&p.Forward[1], c, nil)
					if err != nil {
						t.Fatal(err)
					}
					var graph uint32
					if launch != plan.LaunchEager {
						graph = motifs.FlagGraph
					}
					coll := func(x op.Problem, flag uint32, r int64) {
						t.Helper()
						sh := x.Desc.Shape
						if x.Desc.Kind != dispatch.ProblemCollective || sh.Flags != flag|graph || sh.Coll.Group != n || sh.M != r || sh.Coll.Bytes != r*h*2 {
							t.Fatalf("%s own %d group %d sampled %v: collective %+v, want %d rows, flags %x", launch, own, group, sampled, sh, r, flag|graph)
						}
					}
					copyOf := func(x op.Problem, elems int64) {
						t.Helper()
						if x.Desc.Kind != dispatch.ProblemElementwise || x.Desc.Shape.M != elems {
							t.Fatalf("%s own %d group %d sampled %v: copy %+v, want %d elements", launch, own, group, sampled, x.Desc, elems)
						}
					}
					if launch == plan.LaunchPiecewise && !sampled {
						r := (rows + n - 1) / n * n
						if len(g) != 1 || len(s) != 1 {
							t.Fatalf("own %d: MAX_LEN gather %d, scatter %d problems", own, len(g), len(s))
						}
						coll(g[0], mcoll.FlagAllGather, r)
						coll(s[0], mcoll.FlagReduceScatter, r)
						continue
					}
					if len(g) != 3 {
						t.Fatalf("%s own %d sampled %v: SUM_LEN gather %d problems", launch, own, sampled, len(g))
					}
					copyOf(g[0], rows*h)
					copyOf(g[1], mine*h)
					coll(g[2], 0, rows)
					if sampled {
						if len(s) != 1 {
							t.Fatalf("%s own %d: the sampled rows' scatter is %d problems", launch, own, len(s))
						}
						copyOf(s[0], mine*h)
						continue
					}
					if len(s) != 2 {
						t.Fatalf("%s own %d: SUM_LEN scatter %d problems", launch, own, len(s))
					}
					coll(s[0], 0, rows)
					copyOf(s[1], mine*h)
				}
			}
		}
	}
}

// GIVEN a graphed decode step's gather of hidden 7168 over 8 ranks with a SUM_LEN capacity of 16 MiB,
// for group rows across the capacity (1170 rows fit, 1171 do not), with and without an idle rank
// (alike rows), and the head's sampled-row gather
// WHEN Layer 5 lowers it
// THEN it all-reduces (SUM_LEN: three problems) exactly while no rank is idle and the summed buffer
// fits the capacity, else all-gathers (MAX_LEN: one problem); the sampled rows gather by all-reduce
// whatever the ranks; an eager step gathers by all-reduce at every size.
func TestAGraphedDecodeGathersBySumOnlyWhileNoRankIdlesAndTheBufferFits(t *testing.T) {
	const n, h, capBytes = 8, 7168, 16 << 20
	for _, rows := range []int{8, 1168, 1170, 1171, 4096} {
		for _, alike := range []int{0, 7} {
			for _, sampled := range []bool{false, true} {
				for _, launch := range []plan.Launch{plan.LaunchGraph, plan.LaunchEager} {
					m := 0
					if sampled {
						m = 1
					}
					p := dpPair(n, h, m)
					p.Forward[0].Shape.K, p.Forward[1].Shape.K = capBytes, capBytes
					o, err := forward.New(p)
					if err != nil {
						t.Fatal(err)
					}
					c := &op.Counts{Tokens: 1, Padded: 1, Requests: 1, Launch: launch, GroupTokens: rows, GroupAlikeTokens: alike}
					g, err := o.Counts(&p.Forward[0], c, nil)
					if err != nil {
						t.Fatal(err)
					}
					sum := sampled || launch == plan.LaunchEager || (alike == 0 && int64(rows)*h*2 <= capBytes)
					if sum != (len(g) == 3) || !sum && g[0].Desc.Shape.Flags&mcoll.FlagAllGather == 0 {
						t.Fatalf("%s rows %d alike %d sampled %v: %d problems, want SUM_LEN %v", launch, rows, alike, sampled, len(g), sum)
					}
				}
			}
		}
	}
}
