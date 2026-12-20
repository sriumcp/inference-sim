// Original to this repository: the leader/member path of an external data-parallel group stepped by
// deltas (RFC delta-engine-contract, vLLM DP).

package sim

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllm"
	"github.com/inference-sim/inference-sim/engines/vllm/core/vllm/dprankview"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// lockstepPricer prices a lockstep iteration as a padded group would: each rank's time is a fixed
// cost, twice its own tokens and the largest rank's tokens (the all-reduced pad), an empty rank
// running its dummy batch. It prices steady decoders from totals (vllm.DPTotalsPricer) exactly as
// listed, and under speculation (spec) states a drafter of one row.
type lockstepPricer struct{ spec bool }

func rankTimes(tokens []int) []engine.Duration {
	most := slices.Max(tokens)
	out := make([]engine.Duration, len(tokens))
	for i, n := range tokens {
		out[i] = engine.Duration(50 + 2*n + most)
	}
	return out
}

func totalsTokens(ranks []engine.Batch, totals []*kernel.DecodeTotals) []int {
	n := make([]int, len(ranks))
	for i, b := range ranks {
		n[i] = b.Tokens()
		if i < len(totals) && totals[i] != nil {
			n[i] += totals[i].Count * totals[i].RowWidth()
		}
	}
	return n
}

func (lockstepPricer) StepTime(b engine.Batch) engine.Duration {
	return rankTimes([]int{b.Tokens()})[0]
}
func (lockstepPricer) StepTimesAcrossDP(ranks []engine.Batch) []engine.Duration {
	return rankTimes(totalsTokens(ranks, nil))
}
func (lockstepPricer) StepTimesAcrossDPTotals(ranks []engine.Batch, t []*kernel.DecodeTotals) []engine.Duration {
	return rankTimes(totalsTokens(ranks, t))
}
func (p lockstepPricer) StepTimesClassesAcrossDPTotals(ranks []engine.Batch, t []*kernel.DecodeTotals) ([]engine.Duration, []map[string]int64) {
	return p.StepTimesAcrossDPTotals(ranks, t), make([]map[string]int64, len(ranks))
}
func (lockstepPricer) StepClassNanosAcrossDPTotals(ranks []engine.Batch, _ []*kernel.DecodeTotals) []map[string]int64 {
	return make([]map[string]int64, len(ranks))
}
func (p lockstepPricer) DecodeBounds() ([]kernel.DecodeBound, bool)      { return nil, !p.spec }
func (p lockstepPricer) DraftDecodeBounds() ([]kernel.DecodeBound, bool) { return nil, p.spec }
func (lockstepPricer) DraftWidth() int                                   { return 1 }
func (lockstepPricer) StepTimeTotals(b engine.Batch, d *kernel.DecodeTotals) engine.Duration {
	return rankTimes(totalsTokens([]engine.Batch{b}, []*kernel.DecodeTotals{d}))[0]
}
func (p lockstepPricer) StepTimeClassesTotals(b engine.Batch, d *kernel.DecodeTotals) (engine.Duration, map[string]int64) {
	return p.StepTimeTotals(b, d), nil
}
func (lockstepPricer) StepClassNanosTotals(engine.Batch, *kernel.DecodeTotals) map[string]int64 {
	return nil
}
func (lockstepPricer) StepFLOPsTotals(engine.Batch, *kernel.DecodeTotals) float64 { return 0 }

var _ vllm.DPTotalsPricer = lockstepPricer{}

// listedView hides a view's delta capability, so its drivers step the group by the full methods:
// the reference the delta path must reproduce.
// Embedding the interface promotes only engine.Engine's methods; the group-step surface and the
// plan are forwarded.
type listedView struct{ engine.Engine }

func (l listedView) Plan() plan.PoolPlan          { return l.Engine.(engine.Planned).Plan() }
func (l listedView) StepDue(now engine.Time) bool { return l.Engine.(groupEngine).StepDue(now) }
func (l listedView) LockstepSteps() (int, int)    { return l.Engine.(groupEngine).LockstepSteps() }
func (l listedView) LastActive() []bool           { return l.Engine.(groupEngine).LastActive() }

// groupDeltaRun is one external group's run on the leader path: every request's record and every
// driver's Metrics, with or without the delta form.
type groupDeltaRun struct {
	reqs    []*Request
	drivers []*EngineDriver
	steady  int // the steady decoders the group's delta batches stated
}

func runExternalGroup(t *testing.T, seed int64, deltas bool) groupDeltaRun {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	dp := 2 + rng.Intn(3)
	async := rng.Intn(2) == 0
	bs := []int{4, 16}[rng.Intn(2)]
	spec := rng.Intn(2) == 0
	src := fmt.Sprintf("block_size: %d\nmax_num_seqs: %d\nmax_num_batched_tokens: %d\nmax_model_len: 256\n"+
		"num_gpu_blocks: %d\nasync_scheduling: %t\npipeline_parallel_size: 1\n"+
		"enable_prefix_caching: true\ndata_parallel_size: %d\ndata_parallel_external_lb: true\n",
		bs, 2+rng.Intn(8), 128+rng.Intn(256), 256/bs+2+rng.Intn(300), async, dp)
	acceptance := 0.0
	if spec {
		src += fmt.Sprintf("speculative_config: {method: eagle3, num_speculative_tokens: %d}\n", 1+rng.Intn(3))
		acceptance = []float64{0, 0.35, 0.7, 1}[rng.Intn(4)]
	}
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(src), &n); err != nil {
		t.Fatal(err)
	}
	f := vllm.Factory{Pricer: func(engine.Spec) (vllm.Pricer, error) { return lockstepPricer{spec: spec}, nil }}
	eng, err := f.New(engine.Spec{Kind: vllm.Kind, UpstreamVersion: vllm.Version, Config: *n.Content[0]})
	if err != nil {
		t.Fatalf("seed %d: %v\n%s", seed, err, src)
	}
	g := eng.(*vllm.DPGroup)
	views := dprankview.NewEndpointViews(g)
	drivers := make([]*EngineDriver, len(views))
	for k, v := range views {
		if !deltas {
			v = listedView{v}
		}
		drivers[k] = NewEngineDriver(v, EngineDriverConfig{Horizon: 1 << 60, Acceptance: acceptance})
	}
	for k := range drivers {
		drivers[k].JoinGroup(drivers[0], k)
	}
	// Uneven ranks: a skewed assignment, some ranks idle for long stretches; bursts and gaps.
	weights := make([]int, dp)
	for k := range weights {
		weights[k] = rng.Intn(5)
	}
	weights[rng.Intn(dp)] += 3
	total := 0
	for _, w := range weights {
		total += w
	}
	run := groupDeltaRun{drivers: drivers}
	at := int64(0)
	for i := range 10 + rng.Intn(40) {
		x, k := rng.Intn(total), 0
		for x >= weights[k] {
			x -= weights[k]
			k++
		}
		r := &Request{ID: fmt.Sprintf("r%03d", i), InputTokens: tokens(1 + rng.Intn(150)),
			OutputTokens: tokens(1 + rng.Intn(60)), ArrivalTime: at}
		r.MaxOutputLen = len(r.OutputTokens)
		run.reqs = append(run.reqs, r)
		drivers[k].InjectArrivalAt(r, at)
		if rng.Intn(3) > 0 {
			at += int64(rng.Intn(800))
		}
	}
	var lastSeen engine.BatchID
	for range 5_000_000 {
		best := -1
		var bt int64
		for i, d := range drivers {
			if d.HasPendingEvents() {
				if tt := d.PeekNextEventTime(); best == -1 || tt < bt {
					best, bt = i, tt
				}
			}
		}
		if best == -1 {
			break
		}
		drivers[best].ProcessNextEvent()
		for _, gb := range drivers[0].groupInFlight {
			if gb.b.ID > lastSeen {
				lastSeen = gb.b.ID
				if gb.b.Steady != nil {
					run.steady += gb.b.Steady.Count
				}
			}
		}
	}
	for _, d := range drivers {
		d.Finalize()
	}
	return run
}

// TestExternalGroupDeltasRunAsTheirFullForm is the leader/member path's delta evidence:
// GIVEN external data-parallel groups of two to four ranks, skewed and bursty assignments with idle
// ranks, async scheduling on or off, speculation at acceptance 0..1, under a padded lockstep price
// WHEN the group is stepped once by the full methods and once by deltas, each rank's driver applying
// its share of every step's delta
// THEN every request finishes at the same instants with the same first-token time and inter-token
// latencies, and every driver's Metrics (busy split, tokens, latencies) are identical.
func TestExternalGroupDeltasRunAsTheirFullForm(t *testing.T) {
	seeds := 120
	if testing.Short() {
		seeds = 30
	}
	steady := 0
	for seed := int64(1); seed <= int64(seeds); seed++ {
		full, del := runExternalGroup(t, seed, false), runExternalGroup(t, seed, true)
		steady += del.steady
		for i, a := range full.reqs {
			b := del.reqs[i]
			if a.State != b.State || a.DepartureTime != b.DepartureTime || a.FirstTokenTime != b.FirstTokenTime ||
				a.GeneratedTokens != b.GeneratedTokens || !slices.Equal(a.ITL, b.ITL) {
				t.Fatalf("seed %d: %s differs\nfull  %s %d %d %d %v\ndelta %s %d %d %d %v", seed, a.ID,
					a.State, a.DepartureTime, a.FirstTokenTime, a.GeneratedTokens, a.ITL,
					b.State, b.DepartureTime, b.FirstTokenTime, b.GeneratedTokens, b.ITL)
			}
			if a.State != StateCompleted {
				t.Fatalf("seed %d: %s ended %s", seed, a.ID, a.State)
			}
		}
		for k := range full.drivers {
			if ma, mb := full.drivers[k].Metrics, del.drivers[k].Metrics; !reflect.DeepEqual(ma, mb) {
				t.Fatalf("seed %d: rank %d's Metrics differ\nfull  %+v\ndelta %+v", seed, k, ma, mb)
			}
		}
	}
	if steady == 0 {
		t.Fatal("no delta step stated a steady decoder: the leader path ran no deltas")
	}
	t.Logf("%d steady decoders over %d seeds", steady, seeds)
}

// GIVEN a group's delta result whose Except names steady decoders held by two ranks' drivers
// WHEN the leader splits it across the drivers
// THEN each driver's result states exactly its own Except, in order, and a driver that holds none
// states no Except.
func TestSplitGroupResultSplitsExceptByRank(t *testing.T) {
	g := externalDPGroupEngine(t, 3)
	drivers := externalDPDrivers(t, g)
	drivers[0].reqs["a"], drivers[1].reqs["b"], drivers[1].reqs["c"] = &driverReq{}, &driverReq{}, &driverReq{}
	res := engine.Result{Emitted: map[string]int{"a": 1}, Steady: &engine.SteadyResult{Except: []string{"a", "b", "c", "gone"}}}
	got := drivers[0].splitGroupResult(res)
	if e := got[drivers[0]].Steady; e == nil || !slices.Equal(e.Except, []string{"a"}) {
		t.Errorf("rank 0's Except = %+v, want [a]", e)
	}
	if e := got[drivers[1]].Steady; e == nil || !slices.Equal(e.Except, []string{"b", "c"}) {
		t.Errorf("rank 1's Except = %+v, want [b c]", e)
	}
	if r, ok := got[drivers[2]]; ok && r.Steady != nil {
		t.Errorf("rank 2 holds no request and states Except %v", r.Steady.Except)
	}
}
