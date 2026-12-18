// Original to blis-vllm.

package vllm

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"

	"github.com/inference-sim/inference-sim/engines/vllm/internal/refpath"
)

// diffWorkload is one randomized engine configuration and arrival sequence for the reference-vs-
// optimized differential tests.
type diffWorkload struct {
	name     string
	extra    string
	arrivals []enginetest.Arrival
	opt      enginetest.Options
}

// genDiffWorkload draws a workload: the configuration varies the KV size (down to preemption
// pressure), block size, chunked prefill and its long-prefill cap, prefix caching, the policy,
// max_num_seqs, async scheduling and speculative decoding; the requests vary in arrival, prompt
// and output length, priority, and share prompt prefixes so prefix-cache hits occur.
func genDiffWorkload(seed int64) diffWorkload {
	rng := rand.New(rand.NewSource(seed))
	bs := []int{16, 32}[rng.Intn(2)]
	maxLen := []int{256, 512, 2048}[rng.Intn(3)]
	n := 3 + rng.Intn(40)
	extra := fmt.Sprintf("block_size: %d\nmax_model_len: %d\nmax_num_seqs: %d\nmax_num_batched_tokens: %d\n",
		bs, maxLen, 1+rng.Intn(32), []int{maxLen, 2 * maxLen, 8192}[rng.Intn(3)])
	tight := rng.Intn(3) == 0
	if tight {
		// Room for a couple of full sequences beside the null block: preemption pressure.
		extra += fmt.Sprintf("num_gpu_blocks: %d\n", maxLen/bs*(1+rng.Intn(2))+1+rng.Intn(4))
	} else {
		extra += fmt.Sprintf("num_gpu_blocks: %d\n", maxLen/bs+2+rng.Intn(2000))
	}
	chunkedOff := rng.Intn(4) == 0
	if chunkedOff {
		extra += "enable_chunked_prefill: false\n"
	} else if rng.Intn(2) == 0 {
		extra += fmt.Sprintf("long_prefill_token_threshold: %d\n", 1+rng.Intn(64))
	}
	if rng.Intn(4) == 0 {
		extra += "enable_prefix_caching: false\n"
	}
	if rng.Intn(3) == 0 {
		extra += "scheduling_policy: priority\n"
	}
	async := rng.Intn(2) == 0
	extra += fmt.Sprintf("async_scheduling: %t\n", async)
	var opt enginetest.Options
	if !chunkedOff && rng.Intn(4) == 0 { // the engine refuses speculation with chunked prefill off
		k := 1 + rng.Intn(3)
		extra += fmt.Sprintf("speculative_config: {method: eagle3, num_speculative_tokens: %d}\n", k)
		acc := rng.Intn(k + 1)
		opt.Accepted = func(_ engine.Batch, s engine.Scheduled) int { return min(acc, s.Drafts) }
	}
	prefixes := make([][]int32, 1+rng.Intn(4))
	for i := range prefixes {
		prefixes[i] = make([]int32, rng.Intn(3*bs))
		for j := range prefixes[i] {
			prefixes[i][j] = int32(1 + rng.Intn(50000))
		}
	}
	at := engine.Time(0)
	arr := make([]enginetest.Arrival, n)
	for i := range arr {
		p := prefixes[rng.Intn(len(prefixes))]
		promptLen := len(p) + 1 + rng.Intn(maxLen/2)
		promptLen = min(promptLen, maxLen-2)
		outLen := 1 + rng.Intn(max(1, maxLen-promptLen-1))
		if rng.Intn(3) > 0 {
			outLen = min(outLen, 1+rng.Intn(64))
		}
		r := engine.Request{ID: fmt.Sprintf("r%03d", i), Priority: rng.Intn(3),
			Prompt: make([]int32, promptLen), Output: make([]int32, outLen)}
		copy(r.Prompt, p)
		for j := len(p); j < promptLen; j++ {
			r.Prompt[j] = int32(1 + rng.Intn(50000))
		}
		for j := range r.Output {
			r.Output[j] = int32(1 + rng.Intn(50000))
		}
		arr[i] = enginetest.Arrival{At: at, Req: r}
		if rng.Intn(3) > 0 {
			at += engine.Time(rng.Intn(400))
		}
	}
	return diffWorkload{name: fmt.Sprintf("seed%d", seed), extra: extra, arrivals: arr, opt: opt}
}

// driveBoth runs w on the reference path and on the optimized one and returns both traces. The
// traces keep every Batch and Result the engine returned, uncopied, so a buffer the optimized
// path reused after handing it out shows as a difference.
func driveBoth(t *testing.T, w diffWorkload) (ref, opt enginetest.Trace) {
	t.Helper()
	newEngine := build(t, w.extra)
	refpath.On = true
	ref, errRef := enginetest.Drive(newEngine, w.arrivals, w.opt)
	refpath.On = false
	opt, errOpt := enginetest.Drive(newEngine, w.arrivals, w.opt)
	if errRef != nil || errOpt != nil {
		t.Fatalf("%s: reference error %v, optimized error %v\n%s", w.name, errRef, errOpt, w.extra)
	}
	return ref, opt
}

// TestReferencePathDifferential runs randomized workloads on the reference path (a fresh buffer
// every step) and the optimized path side by side and requires identical traces: every batch's
// membership, order, tokens, drafts, preemptions and transfers; every result's emitted tokens,
// first tokens and finishes; every step's start and end; and every request's finish. It also
// requires the run to reach the behaviours it covers (preemption, drafting, prefix hits), so a
// pass is not vacuous.
func TestReferencePathDifferential(t *testing.T) {
	seeds := 400
	if testing.Short() {
		seeds = 60
	}
	preempted, drafted, hits := 0, 0, 0
	for seed := int64(1); seed <= int64(seeds); seed++ {
		w := genDiffWorkload(seed)
		ref, opt := driveBoth(t, w)
		if len(ref.Steps) != len(opt.Steps) {
			t.Fatalf("%s: %d reference steps, %d optimized\n%s", w.name, len(ref.Steps), len(opt.Steps), w.extra)
		}
		for i := range ref.Steps {
			if !reflect.DeepEqual(ref.Steps[i], opt.Steps[i]) {
				t.Fatalf("%s step %d:\nreference %+v\noptimized %+v\n%s", w.name, i, ref.Steps[i], opt.Steps[i], w.extra)
			}
			preempted += len(ref.Steps[i].Batch.Preempted)
			for _, r := range ref.Steps[i].Batch.Reqs {
				drafted += r.Drafts
				hits += r.CachedTokens
			}
		}
		if !reflect.DeepEqual(ref.Finished, opt.Finished) || ref.End != opt.End {
			t.Fatalf("%s: finishes or end differ\n%s", w.name, w.extra)
		}
	}
	if preempted == 0 || drafted == 0 || hits == 0 {
		t.Fatalf("the workloads reached %d preemptions, %d drafts, %d cached tokens; want each > 0", preempted, drafted, hits)
	}
}

// TestOptimizedPathKeepsTheEngineContract runs the contract's own laws (enginetest.TestEngine:
// conservation — no request lost or finished twice —, batch order, in-flight bounds, determinism
// across fresh engines) on the optimized path over randomized workloads.
func TestOptimizedPathKeepsTheEngineContract(t *testing.T) {
	seeds := 100
	if testing.Short() {
		seeds = 20
	}
	for seed := int64(1000); seed < 1000+int64(seeds); seed++ {
		w := genDiffWorkload(seed)
		enginetest.TestEngine(t, build(t, w.extra), w.arrivals, w.opt)
	}
}
