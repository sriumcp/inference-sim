// Original to blis-sglang.

package sglang

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// watched is a P/D node whose host sees every batch with its price and every result, logged. When
// deltas is set the node is driven through its deltas, priced by them, and read back in full.
type watched struct {
	pdEng
	deltas engine.Engine
	read   enginetest.FullReader
	last   engine.Batch
	log    *[]string
	// steady counts the steady decoders the node's deltas stated.
	steady int
}

func (w *watched) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	b, err := w.pdEng.(engine.DeltaScheduler).ScheduleDelta(now)
	if err == nil {
		w.last = b
		w.steady += b.Steady.Count
	}
	return b, err
}

func (w *watched) CompleteDelta(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	return w.pdEng.(engine.DeltaCompleter).CompleteDelta(id, o, end)
}

func (w *watched) Schedule(now engine.Time) (b engine.Batch, err error) {
	if w.deltas != nil {
		b, err = w.read.Schedule(w, now)
	} else {
		b, err = w.pdEng.Schedule(now)
		w.last = b
	}
	if err == nil {
		*w.log = append(*w.log, fmt.Sprintf("%d %s schedules %+v", now, w.PeerAddr(), sortedBatch(b)))
	}
	return b, err
}

func (w *watched) StepTime(engine.Batch) engine.Duration {
	d := w.pdEng.StepTime(w.last)
	*w.log = append(*w.log, fmt.Sprintf("%s pass %d takes %d", w.PeerAddr(), w.last.ID, d))
	return d
}

func (w *watched) Complete(id engine.BatchID, o engine.Outcome, end engine.Time) (r engine.Result, err error) {
	if w.deltas != nil {
		r, err = w.read.Complete(w, id, o, end)
	} else {
		r, err = w.pdEng.Complete(id, o, end)
	}
	if err == nil {
		*w.log = append(*w.log, fmt.Sprintf("%d %s completes %d: %+v", end, w.PeerAddr(), id, sortedResult(r)))
	}
	return r, err
}

// A P/D pair driven by its deltas serves as the pair driven request by request does: the same
// passes at the same instants for the same prices, the same results, messages, WRITEs and finishes,
// under both loops, alone and in attention-DP groups, with and without a drafter, and when the
// client ends requests at any time. Its decode node must have stated steady decoders.
func TestAPDPairDrivenByDeltasServesAsItsFullForm(t *testing.T) {
	bothLoops(t, func(t *testing.T) {
		for seed := int64(1); seed <= 48; seed++ {
			rng := rand.New(rand.NewSource(seed))
			page, steps, dp := []int{1, 16}[rng.Intn(2)], rng.Intn(3), 1+int(seed%2)
			if steps > 0 {
				page = 16
			}
			rows, n := 2+rng.Intn(5), 3+rng.Intn(12)
			type req struct {
				at          int64
				prompt, out int
				end         int64
			}
			var reqs []req
			var at int64
			for range n {
				r := req{at: at, prompt: 1 + rng.Intn(200), out: 2 + rng.Intn(40)}
				if rng.Intn(4) == 0 {
					r.end = at + int64(rng.Intn(60000))
				}
				reqs = append(reqs, r)
				at += int64(rng.Intn(4000))
			}
			run := func(deltas bool) ([]string, *pair, int) {
				var log []string
				mk := func(mode string, rows, extra int) *watched {
					e := pdEngine(t, mode, page, 4096, rows, extra)
					cfg := e.cfg
					if steps > 0 {
						cfg.SpecNumSteps, cfg.SpecNumDraftTokens = steps, steps+1
					}
					var pricer Pricer = totalsFlatDP{}
					if steps > 0 {
						pricer = specFlatDP{}
					}
					w := &watched{log: &log}
					if dp > 1 {
						method := BalanceRoundRobin
						if mode == "prefill" {
							method = BalanceFollowBootstrapRoom
						}
						g, err := NewDP(cfg, dp, method, pricer, emptyList())
						if err != nil {
							t.Fatal(err)
						}
						g.SetKVBytesPerToken(kvToken)
						w.pdEng = g
					} else {
						e, err := New(cfg, pricer, emptyList())
						if err != nil {
							t.Fatal(err)
						}
						e.SetKVBytesPerToken(kvToken)
						w.pdEng = e
					}
					if deltas {
						if err := w.pdEng.(engine.SpeculativeDeltas).SetSpeculativeDeltas(true); err != nil {
							t.Fatal(err)
						}
						if why := engine.DeltaRefusal(w.pdEng); why != "" {
							t.Fatalf("seed %d: the %s node offers no deltas: %s", seed, mode, why)
						}
						w.deltas = w.pdEng
						if steps > 0 {
							w.read.Rule = &engine.SteadyOutcome{Alpha: 1}
						}
					}
					return w
				}
				pre, dec := mk("prefill", 8, 0), mk("decode", rows, 4)
				p := newPair(t, pre, dec)
				p.accept = steps
				for i, r := range reqs {
					id := fmt.Sprintf("r%d", i)
					p.send(r.at, id, r.prompt, r.out, roomOf(i))
					if r.end > 0 {
						p.at(r.end, kArrive, func() {
							for _, leg := range []struct{ addr, id string }{{"d:1", id + "/d"}, {"p:1", id + "/p"}} {
								nd := p.nodes[leg.addr]
								if err := nd.e.Finish(leg.id, engine.FinishAbort, p.now); err != nil {
									t.Fatal(err)
								}
								p.drain(nd)
								p.kick(nd)
							}
						})
					}
				}
				p.run()
				return log, p, dec.steady
			}
			full, fp, _ := run(false)
			delta, dp2, steady := run(true)
			for i := range min(len(full), len(delta)) {
				if full[i] != delta[i] {
					t.Fatalf("seed %d (page %d, %d draft steps, dp %d), entry %d:\nfull   %s\ndeltas %s", seed, page, steps, dp, i, full[i], delta[i])
				}
			}
			if len(full) != len(delta) || !slices.Equal(fp.msgs, dp2.msgs) || !slices.Equal(fp.writes, dp2.writes) {
				t.Fatalf("seed %d: the pair by deltas logs %d entries, %d messages and %d WRITEs; in full %d, %d and %d", seed,
					len(delta), len(dp2.msgs), len(dp2.writes), len(full), len(fp.msgs), len(fp.writes))
			}
			if steady == 0 {
				t.Errorf("seed %d: the decode node stated no steady decoder", seed)
			}
		}
	})
}
