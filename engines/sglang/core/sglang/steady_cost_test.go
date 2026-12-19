// Original to blis-sglang.

package sglang

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// steadyEngine is a delta engine whose n requests, each with output length l, are all decoding:
// past their admission, so each further pass is a steady decode of all of them.
func steadyEngine(tb testing.TB, n, l int) *Engine {
	tb.Helper()
	tr, _ := load(&testing.T{}, "retract1")
	cfg := tr.Config
	cfg.MaxTotalNumTokens = 1 << 26
	cfg.MaxRunningRequests, cfg.ReqPoolSize, cfg.PPMaxMicroBatchSize = n+1, n+1, n+1
	cfg.ContextLen, cfg.MaxContextLen = 1<<15, 1<<15+1
	cfg.MaxReqLen, cfg.MaxReqInputLen = 1<<15, 1<<14
	cfg.ClipMaxNewTokens = 1 << 15
	cfg.EnableOverlap = true
	e, err := New(cfg, totalsFlat{}, emptyList())
	if err != nil {
		tb.Fatal(err)
	}
	for i := 0; i < n; i++ {
		r := engine.Request{ID: fmt.Sprintf("r%04d", i), Prompt: outputOf(16, int32(100+i)), Output: outputOf(l, 7),
			Tags: map[string]string{"ignore_eos": "true"}}
		if err := e.Add(r, 0); err != nil {
			tb.Fatal(err)
		}
	}
	// Drive until every request runs and the last passes were fast.
	for i, streak := 0, 0; i < 20000 && streak < 5; i++ {
		before := e.sc.FastPasses()
		steadyPass(tb, e)
		if e.sc.Running() == n && e.sc.FastPasses() > before {
			streak++
		} else {
			streak = 0
		}
	}
	if e.sc.Running() != n || e.sc.FastPasses() == 0 {
		tb.Fatalf("%d running, %d fast passes: the engine is not in steady decode", e.sc.Running(), e.sc.FastPasses())
	}
	return e
}

// steadyPass schedules a pass and completes the oldest in flight, as a simulator does under the
// overlap loop.
func steadyPass(tb testing.TB, e *Engine) {
	b, err := e.ScheduleDelta(0)
	if err != nil && err != engine.ErrNoCapacity {
		tb.Fatal(err)
	}
	_ = b
	if len(e.inFlight) == 0 {
		return
	}
	if _, err := e.CompleteDelta(e.inFlight[0].id, engine.Outcome{}, 0); err != nil {
		tb.Fatal(err)
	}
}

// GIVEN engines in steady decode of n requests of output length l, for n from 8 to 512 and l from
// 8192 to 16384
// WHEN each runs further steady passes
// THEN every pass is a fast pass, and the heap allocations and bytes allocated per pass do not grow
// with n or l (within a byte and an allocation of amortized growth per pass): a steady pass's work is independent of
// the batch and of the request length.
func TestASteadyPassCostsTheSameWhateverTheBatchAndTheRequestLength(t *testing.T) {
	const passes = 2000
	refAllocs, refBytes := -1.0, -1.0
	for _, n := range []int{8, 64, 512} {
		for _, l := range []int{8192, 16384} {
			e := steadyEngine(t, n, l)
			before := e.sc.FastPasses()
			var m0, m1 runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&m0)
			for i := 0; i < passes; i++ {
				steadyPass(t, e)
			}
			runtime.ReadMemStats(&m1)
			if got := e.sc.FastPasses() - before; got != passes {
				t.Fatalf("n=%d l=%d: %d of %d passes were fast", n, l, got, passes)
			}
			allocs := float64(m1.Mallocs-m0.Mallocs) / passes
			bytes := float64(m1.TotalAlloc-m0.TotalAlloc) / passes
			if refAllocs < 0 {
				refAllocs, refBytes = allocs, bytes
			}
			if allocs > refAllocs+1 || bytes > refBytes+64 {
				t.Fatalf("n=%d l=%d: %.1f allocations, %.0f bytes per steady pass; %.1f and %.0f at n=8 l=8192", n, l, allocs, bytes, refAllocs, refBytes)
			}
		}
	}
}

// BenchmarkSteadyPass is the time of one steady pass (schedule and complete) by batch size and
// request length: flat in both. Run with -benchtime=2000x, below the shortest output.
func BenchmarkSteadyPass(b *testing.B) {
	for _, n := range []int{8, 64, 512} {
		for _, l := range []int{4096, 1 << 13} {
			b.Run(fmt.Sprintf("n=%d/l=%d", n, l), func(b *testing.B) {
				e := steadyEngine(b, n, l)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					steadyPass(b, e)
				}
			})
		}
	}
}

// BenchmarkPerStepPass is BenchmarkSteadyPass on the per-step path (the full methods), the
// reference the steady pass is compared with.
func BenchmarkPerStepPass(b *testing.B) {
	for _, n := range []int{8, 64, 512} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			tr, _ := load(&testing.T{}, "retract1")
			cfg := tr.Config
			cfg.MaxTotalNumTokens = 1 << 26
			cfg.MaxRunningRequests, cfg.ReqPoolSize, cfg.PPMaxMicroBatchSize = n+1, n+1, n+1
			cfg.ContextLen, cfg.MaxContextLen = 1<<15, 1<<15+1
			cfg.MaxReqLen, cfg.MaxReqInputLen = 1<<15, 1<<14
			cfg.ClipMaxNewTokens = 1 << 15
			cfg.EnableOverlap = true
			e, err := New(cfg, totalsFlat{}, emptyList())
			if err != nil {
				b.Fatal(err)
			}
			for i := 0; i < n; i++ {
				_ = e.Add(engine.Request{ID: fmt.Sprintf("r%04d", i), Prompt: outputOf(16, int32(100+i)), Output: outputOf(1<<13, 7),
					Tags: map[string]string{"ignore_eos": "true"}}, 0)
			}
			pass := func() {
				if _, err := e.Schedule(0); err != nil && err != engine.ErrNoCapacity {
					b.Fatal(err)
				}
				if len(e.inFlight) > 0 {
					if _, err := e.Complete(e.inFlight[0].id, engine.Outcome{}, 0); err != nil {
						b.Fatal(err)
					}
				}
			}
			for i := 0; i < 2000; i++ {
				pass()
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				pass()
			}
		})
	}
}
