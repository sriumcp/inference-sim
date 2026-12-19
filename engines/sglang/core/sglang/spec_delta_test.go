// Original to blis-sglang.

package sglang

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"

	"github.com/inference-sim/inference-sim/engines/sglang/internal/testgz"
)

// specFlat prices a pass from per-request integer terms, a verify's rows and its drafter's pass
// included, and implements DraftTotalsPricer with the same terms summed from width totals, so a
// pass priced either way costs the same. Each total enters at its own weight, so a total stated
// wrong changes the price.
type specFlat struct{}

func (specFlat) row(s engine.Scheduled) engine.Duration {
	if s.Drafts > 0 && s.Tokens == s.Drafts+1 {
		ctx := s.Computed + s.Tokens
		d := engine.Duration(ctx)
		for _, b := range flatBounds {
			d += engine.Duration(b.Term(ctx))
			for j := 0; j < s.Tokens; j++ {
				d += 3 * engine.Duration(b.Term(s.Computed+1+j))
			}
			d += 5 * engine.Duration(b.Term(ctx+1))
		}
		return d
	}
	return 7*engine.Duration(s.Tokens) + engine.Duration(s.Computed)
}

func (p specFlat) StepTime(b engine.Batch) engine.Duration {
	t := engine.Duration(1000)
	for _, s := range b.Reqs {
		t += p.row(s)
	}
	return t
}

func (specFlat) DecodeBounds() ([]kernel.DecodeBound, bool) { return flatBounds, true }
func (specFlat) DraftWidth() int                            { return 1 }

func (p specFlat) StepTimeTotals(b engine.Batch, d *kernel.DecodeTotals) engine.Duration {
	t := p.StepTime(b) + engine.Duration(d.Context)
	for i, v := range d.Bounded {
		t += engine.Duration(v) + 3*engine.Duration(d.Rows[i]) + 5*engine.Duration(d.Draft.Bounded[i])
	}
	return t
}

func (p specFlat) StepTimeClassesTotals(b engine.Batch, d *kernel.DecodeTotals) (engine.Duration, map[string]int64) {
	return p.StepTimeTotals(b, d), nil
}

// specCases are the recorded speculative configurations an engine serves, under the loop each
// was recorded with and the other.
func specCases(t *testing.T, seeds int) []deltaCase {
	t.Helper()
	files, _ := testgz.Glob(filepath.Join("../sched/testdata/golden-sched-spec", "*.trace.json"))
	var out []deltaCase
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".trace.json")
		b, err := testgz.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var tr goldenTrace
		if err := json.Unmarshal(b, &tr); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		c := tr.Config
		if c.SpecNumDraftTokens <= 1 || len(c.EOSTokenIDs) == 0 || c.DisableOverlapAfterPrefill {
			continue
		}
		for s := 0; s < seeds; s++ {
			out = append(out, deltaCase{name: fmt.Sprintf("%s/seed%d", name, s), cfg: c, seed: int64(len(out)*7919 + s + 17)})
		}
	}
	if len(out) == 0 {
		t.Fatal("no recorded speculative configuration")
	}
	return out
}

// driverOutcome is the driver's acceptance (sim.EngineDriver.outcome): each request that verifies
// drafts accrues its carry by the rule and is told the whole part.
func driverOutcome(rule engine.SteadyOutcome) func(engine.Batch) engine.Outcome {
	carry := map[string]float64{}
	return func(b engine.Batch) engine.Outcome {
		var o engine.Outcome
		for _, s := range b.Reqs {
			if s.Drafts <= 0 {
				continue
			}
			c, n := rule.AcceptStep(carry[s.ID], s.Drafts)
			carry[s.ID] = c
			if n > 0 {
				if o.Accepted == nil {
					o.Accepted = map[string]int{}
				}
				o.Accepted[s.ID] = n
			}
		}
		return o
	}
}

// GIVEN every recorded speculative SGLang configuration (EAGLE-style verifies of 1 + K tokens),
// under both loops, with random arrivals, prefixes, budgets, ignore_eos and client ends, and an
// acceptance rate of 0, 0.35, 0.7 or 1
// WHEN one engine is driven by the full methods, told each verify's acceptance by the driver's
// carry rule, and a twin (SetSpeculativeDeltas) by its deltas, told the rule for its steady
// drafters and the counts of its listed requests only, read back through the contract's reference
// reading (engine.SteadyTracker.ResultWith)
// THEN every pass's batch, price (from width totals and the drafter's pass totals) and result,
// and the scheduler state at random steps, are equal; steady drafters are covered, a drafter
// that stays steady never leaves and re-joins in one pass (the engine advances it by what its
// results committed, as the reader does), and covered drafters emit their accepted drafts.
func TestDeltaEngineEqualsFullEngineUnderSpeculation(t *testing.T) {
	passes, covered, rejoined, multi := 0, 0, 0, 0
	for i, c := range specCases(t, 2) {
		for _, overlap := range []bool{false, true} {
			if !servedLoop(c, overlap) {
				continue
			}
			c := c
			c.cfg.EnableOverlap = overlap
			rule := engine.SteadyOutcome{Alpha: []float64{0, 0.35, 0.7, 1}[(i+map[bool]int{false: 0, true: 1}[overlap])%4]}
			c.name = fmt.Sprintf("%s/overlap=%v/alpha=%v", c.name, overlap, rule.Alpha)
			kit := twinKit{
				build: func() (deltaTwin, error) {
					e, err := New(c.cfg, specFlat{}, emptyList())
					if err != nil {
						return nil, err
					}
					return e, e.SetSpeculativeDeltas(true)
				},
				state: func(e deltaTwin) string { return engineState(e.(*Engine)) },
				fast:  func(e deltaTwin) int { return e.(*Engine).sc.FastPasses() },
				rule:  &rule,
				scheduled: func(b engine.Batch) {
					if st := b.Steady; st != nil {
						for _, j := range st.Joined {
							if _, ok := slices.BinarySearch(st.Left, j.ID); ok {
								rejoined++
							}
						}
					}
				},
				completed: func(delta, full engine.Result) {
					if delta.Steady == nil {
						return
					}
					for id, n := range full.Emitted {
						_, listed := delta.Emitted[id]
						if !listed && n > 1 {
							multi++
						}
					}
				},
			}
			// One carry per twin: the delta twin's outcome is the same rule over the same batch.
			kit.outcome = driverOutcome(rule)
			p, cv, _, _ := runTwins(t, c, kit)
			passes, covered = passes+p, covered+cv
		}
	}
	if covered == 0 || multi == 0 || rejoined != 0 {
		t.Fatalf("%d passes, %d steady drafters, %d covered results of accepted drafts, %d re-joined in one pass", passes, covered, multi, rejoined)
	}
	t.Logf("%d passes, %d steady drafters, %d covered results of accepted drafts", passes, covered, multi)
}
