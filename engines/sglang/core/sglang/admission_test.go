// Original to blis-sglang.

package sglang

import (
	"fmt"
	"testing"

	"github.com/inference-sim/inference-sim/engines/sglang/core/sched"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// admission is one pass that gave requests their first tokens: how many, how many others were being served, and how many
// had arrived and still waited.
type admission struct {
	at                      engine.Time
	first, serving, waiting int
}

// driveOne serves reqs, which arrive at the times at, on one engine of configuration cfg to the end.
func driveOne(t *testing.T, cfg sched.Config, reqs []engine.Request, at []engine.Time) (passes []admission, first map[string]engine.Time) {
	t.Helper()
	e, err := New(cfg, &dpCost{}, emptyList())
	if err != nil {
		t.Fatal(err)
	}
	first = map[string]engine.Time{}
	now, next, done := engine.Time(0), 0, 0
	for range 100000 {
		for ; next < len(reqs) && at[next] <= now; next++ {
			if err := e.Add(reqs[next], now); err != nil {
				t.Fatal(err)
			}
		}
		arrived := next
		b, err := e.Schedule(now)
		if err != nil {
			t.Fatal(err)
		}
		if b.Empty() {
			if done == len(reqs) {
				return passes, first
			}
			if next == len(reqs) {
				t.Fatalf("idle at %d with %d of %d requests served", now, done, len(reqs))
			}
			now = max(now+1, at[next])
			continue
		}
		serving := len(first) - done
		now += e.StepTime(b)
		res, err := e.Complete(b.ID, engine.Outcome{}, now)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range res.FirstTokens {
			first[id] = now
		}
		done += len(res.Finished)
		if n := len(res.FirstTokens); n > 0 {
			passes = append(passes, admission{at: now, first: n, serving: serving, waiting: arrived - len(first)})
		}
	}
	t.Fatal("the engine did not finish")
	return nil, nil
}

// crowd is n requests of unequal lengths, all there from the start.
func crowd(n int) ([]engine.Request, []engine.Time) {
	reqs := make([]engine.Request, n)
	for i := range reqs {
		p := make([]int32, 20)
		for j := range p {
			p[j] = int32(1000 + i*100 + j)
		}
		reqs[i] = engine.Request{ID: fmt.Sprintf("r%03d", i), Prompt: p, Output: outputOf(5+i*37%60, 9)}
	}
	return reqs, make([]engine.Time, n)
}

// roomy is a configuration whose seats run out and whose memory never does.
func roomy() sched.Config {
	cfg := dpConfig()
	cfg.MaxTotalNumTokens = 1 << 17
	return cfg
}

// GIVEN more requests than seats, of unequal lengths WHEN --min-free-slots-delay asks for more free seats
// THEN no pass admits requests beside a running batch with fewer free; a setting past the seats waits for all of them;
// 1 changes nothing; fewer and larger prefills serve the same requests; and a request that finds the engine idle waits for none.
func TestAdmissionWaitsForFreeSlots(t *testing.T) {
	reqs, at := crowd(96)
	cfg := roomy()
	seats := cfg.MaxRunningRequests
	plain, _ := driveOne(t, cfg, reqs, at)
	for _, want := range []int{1, 4, 8, 1000} {
		cfg.MinFreeSlots = want
		got, _ := driveOne(t, cfg, reqs, at)
		if want == 1 {
			if fmt.Sprint(got) != fmt.Sprint(plain) {
				t.Errorf("a wait for one slot moved a prefill")
			}
			continue
		}
		for _, p := range got {
			if p.serving > 0 && seats-p.serving < min(want, seats) {
				t.Errorf("%d slots: at %d, %d requests were admitted beside %d of %d seats", want, p.at, p.first, p.serving, seats)
			}
		}
		if len(got) >= len(plain) {
			t.Errorf("%d slots: %d prefills, %d without the wait", want, len(got), len(plain))
		}
	}
	cfg.MinFreeSlots = 1000
	if _, first := driveOne(t, cfg, reqs[:1], at); first["r000"] > 5000 {
		t.Errorf("a request alone in the server got its first token at %d", first["r000"])
	}
}

// GIVEN a scheduler whose delayer waits for a queue of a share of the running requests, and requests that trickle in after a burst
// WHEN the share, the time it may wait and the largest prefill vary
// THEN a larger share gathers more requests a prefill; a wait that may take no time changes nothing; and a cap on a prefill's
// requests is as long a queue as it waits for.
func TestTheDelayerWaitsForAQueue(t *testing.T) {
	reqs, at := crowd(96)
	for i := range at {
		at[i] = engine.Time(max(i-15, 0) * 2500)
	}
	prefills := func(q *sched.QueueTrigger, most *int) int {
		cfg := roomy()
		cfg.MaxRunningRequests, cfg.PPMaxMicroBatchSize, cfg.ReqPoolSize = 64, 64, 64 // seats never run out
		cfg.PrefillDelayerPasses, cfg.PrefillDelayerQueue, cfg.PrefillMaxRequests = 1000, q, most
		got, _ := driveOne(t, cfg, reqs, at)
		return len(got)
	}
	const long = 3600
	none, some, more := prefills(nil, nil), prefills(&sched.QueueTrigger{Ratio: 0.1, Seconds: long}, nil), prefills(&sched.QueueTrigger{Ratio: 0.5, Seconds: long}, nil)
	if more >= some || some >= none {
		t.Errorf("%d prefills without the trigger, %d at a tenth of the running requests, %d at half", none, some, more)
	}
	if got := prefills(&sched.QueueTrigger{Ratio: 0.5}, nil); got <= some {
		t.Errorf("%d prefills where the queue may be waited for no time, %d where it may be for an hour", got, some)
	}
	if short := prefills(&sched.QueueTrigger{Ratio: 0.5, Seconds: 0.01}, nil); short >= none*2/3 || short <= more {
		t.Errorf("%d prefills where each may wait 10 ms, %d for ever, %d not at all", short, more, none)
	}
	if all := prefills(&sched.QueueTrigger{Ratio: 1, Seconds: long}, nil); all >= more {
		t.Errorf("%d prefills at as many as run, %d at half", all, more)
	}
	if got := prefills(&sched.QueueTrigger{Ratio: 0.5, Seconds: long}, ptrInt(1)); got <= more {
		t.Errorf("%d prefills of at most one request, %d without the cap", got, more)
	}
}

// GIVEN requests that never came in a burst, so that every prefill so far was of one
// WHEN the largest prefill the server allows is stated THEN the delayer waits for a queue that long, not for one.
func TestTheDelayerWaitsForTheStatedLargestPrefill(t *testing.T) {
	reqs, at := crowd(96)
	for i := range at {
		at[i] = engine.Time(i * 2500)
	}
	cfg := roomy()
	cfg.PrefillDelayerPasses, cfg.PrefillDelayerQueue = 1000, &sched.QueueTrigger{Ratio: 0.5, Seconds: 3600}
	alone, _ := driveOne(t, cfg, reqs, at)
	cfg.PrefillMaxRequests = ptrInt(16)
	if got, _ := driveOne(t, cfg, reqs, at); len(got) >= len(alone) {
		t.Errorf("%d prefills with a largest prefill of 16 stated, %d without", len(got), len(alone))
	}
}

// GIVEN the recorded configurations with a wait for free slots, or with the delayer and its queue trigger
// WHEN a full engine and a delta engine are driven through the same random inputs
// THEN they agree at every pass, and the deltas still run fast passes.
func TestDelayedAdmissionKeepsTheFastPath(t *testing.T) {
	for name, set := range map[string]func(*sched.Config){
		"slots": func(c *sched.Config) { c.MinFreeSlots = max(c.MaxRunningRequests/2, 2) },
		"queue": func(c *sched.Config) {
			c.PrefillDelayerPasses, c.PrefillDelayerQueue = 6, &sched.QueueTrigger{Ratio: 0.5, Seconds: 0.01}
		},
	} {
		fast, promised := 0, 0
		for _, c := range deltaCases(t, 1) {
			set(&c.cfg)
			c.cfg.EnableOverlap = true
			c.name += "/" + name
			_, _, f, w := runTwins(t, c, engineKit(c, func() Pricer { return totalsFlat{} }))
			fast, promised = fast+f, promised+w
		}
		if fast == 0 || promised == 0 {
			t.Errorf("%s: %d fast passes, %d promised", name, fast, promised)
		}
	}
}
