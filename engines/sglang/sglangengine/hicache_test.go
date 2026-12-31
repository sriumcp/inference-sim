// Original to blis-sglang.

package sglangengine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"

	"github.com/inference-sim/inference-sim/engines/sglang/core/sglang"
)

// cellBytes is what a token of KV takes in the test's pool: sized so the device pool holds about
// poolTokens tokens (the fake chip's budget over it).
const cellBytes = 337 * 100 << 10

// tierKernel states the larger cell, and prices a copy between the device and the host tier at a
// fixed rate (1 TB/s: about 35 microseconds a token).
type tierKernel struct{ fakeKernel }

func (tierKernel) SequenceVariableBytes(tokens int) int64 { return int64(tokens) * cellBytes }

func (tierKernel) TierTime(_ string, _ kernel.Direction, bytes int64, _ int) time.Duration {
	return time.Duration(bytes/1000) * time.Nanosecond
}

// tierHost opens the fake pool with a host tier of hostTokens tokens (none when zero).
type tierHost struct {
	fakeHost
	hostTokens int
}

func (h tierHost) Open(s engine.Spec) (Pool, error) {
	p, err := h.fakeHost.Open(s)
	p.Kernel = tierKernel{fakeKernel: h.k}
	if h.hostTokens > 0 {
		p.HostTier = &HostTier{Device: "cpu_dram", Bytes: int64(h.hostTokens) * cellBytes, Ranks: 1}
	}
	return p, err
}

// hicacheRun is what a closed-loop sequence of requests did: per request, the prefix tokens its first
// pass found cached; the engine's tier counters; and the time it all took.
type hicacheRun struct {
	cached  []int
	tokens  map[string]float64
	end     engine.Time
	latency []engine.Duration
}

const (
	poolTokens = 2000
	promptLen  = 800
	outLen     = 4
)

// runSequence sends the prompts one after another, each arriving gap after the last finished, to an
// engine whose device pool holds poolTokens tokens and whose host tier holds hostTokens (none when
// zero), and drives the engine through the contract.
func runSequence(t *testing.T, hostTokens int, prompts [][]int32, gap engine.Duration) hicacheRun {
	t.Helper()
	return runOn(t, tierHost{fakeHost: newHost(), hostTokens: hostTokens}, "", prompts, gap)
}

// runOn is runSequence on the pool h opens, with args added to the server's arguments.
func runOn(t *testing.T, h Host, args string, prompts [][]int32, gap engine.Duration) hicacheRun {
	t.Helper()
	e, err := FactoryFor(h).New(specOf(t, "model_path: m\npage_size: 1\nmax_running_requests: 8\ndisable_overlap_schedule: true\n"+args))
	if err != nil {
		t.Fatalf("the engine does not start: %v", err)
	}
	var run hicacheRun
	var now engine.Time
	for i, prompt := range prompts {
		id := fmt.Sprintf("r%d", i)
		if err := e.Add(engine.Request{ID: id, Prompt: prompt, Output: make([]int32, outLen)}, now); err != nil {
			t.Fatal(err)
		}
		arrived, first, done := now, true, false
		for step := 0; !done; step++ {
			if step > 1000 {
				t.Fatalf("request %s did not finish", id)
			}
			b, err := e.Schedule(now)
			if err != nil {
				t.Fatal(err)
			}
			if b.Empty() {
				t.Fatalf("request %s is waiting and the engine runs nothing", id)
			}
			if first {
				run.cached = append(run.cached, b.Reqs[0].Computed)
				first = false
			}
			start, end := e.(engine.Fenced).Fences(b)
			now = max(max(now, start)+e.StepTime(b), end)
			res, err := e.Complete(b.ID, engine.Outcome{}, now)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range res.Finished {
				done = done || f.ID == id
			}
		}
		run.latency = append(run.latency, now-arrived)
		now += gap
	}
	run.end = now
	hits := e.(*sglang.Engine).TierHits()
	run.tokens = map[string]float64{"input": float64(hits.Computed), "device_hit": float64(hits.Device), "host_hit": float64(hits.Host)}
	return run
}

// prompts of n tokens, one distinct token range per name, so no two share a prefix.
func promptOf(name, n int) []int32 {
	out := make([]int32, n)
	for i := range out {
		out[i] = int32(1000*(name+1) + i)
	}
	return out
}

// A host tier serves the prefix the device pool evicted. The device pool holds poolTokens tokens, so
// the third distinct prompt pushes the first out of it; the first, asked again, is found on the host
// and loaded back. Without the host tier it is computed again.
func TestAHostTierServesAPrefixTheDeviceEvicted(t *testing.T) {
	a, b, c := promptOf(0, promptLen), promptOf(1, promptLen), promptOf(2, promptLen)
	seq := [][]int32{a, b, c, a}
	const gap = 100_000 // 100 ms: the backups have finished
	without := runSequence(t, 0, seq, gap)
	with := runSequence(t, 10_000, seq, gap)
	if last := without.cached[3]; last != 0 {
		t.Fatalf("without a host tier the evicted prefix cannot be found, yet %d tokens were cached", last)
	}
	if last := with.cached[3]; last < promptLen-1 {
		t.Fatalf("with a host tier the evicted prefix must be loaded back (want about %d cached tokens), got %d", promptLen, last)
	}
	if with.tokens["host_hit"] == 0 {
		t.Errorf("the host tier served a prefix and the engine counted no host hit: %v", with.tokens)
	}
	if without.tokens["host_hit"] != 0 {
		t.Errorf("without a host tier the engine counted %v host-hit tokens", without.tokens["host_hit"])
	}
}

// What the tiers served and what was computed account for every prompt token: device hits, host hits
// and the tokens computed add up to the prompt tokens sent.
func TestTheHitTiersAddUp(t *testing.T) {
	seq := [][]int32{promptOf(0, promptLen), promptOf(1, promptLen), promptOf(2, promptLen), promptOf(0, promptLen), promptOf(1, promptLen)}
	run := runSequence(t, 10_000, seq, 100_000)
	total := run.tokens["input"] + run.tokens["device_hit"] + run.tokens["host_hit"]
	if want := float64(len(seq) * promptLen); total != want {
		t.Errorf("input %v + device hit %v + host hit %v = %v tokens, want the %v prompt tokens sent",
			run.tokens["input"], run.tokens["device_hit"], run.tokens["host_hit"], total, want)
	}
	var cached int
	for _, c := range run.cached {
		cached += c
	}
	if got := run.tokens["device_hit"] + run.tokens["host_hit"]; got != float64(cached) {
		t.Errorf("the tiers counted %v hit tokens, the passes report %d cached", got, cached)
	}
}

// More host memory never lowers the hit rate (metamorphic): the same sequence over hosts of growing
// size finds no fewer tokens cached, and computes no more.
func TestMoreHostMemoryNeverLowersTheHitRate(t *testing.T) {
	var seq [][]int32
	for round := 0; round < 3; round++ {
		for n := 0; n < 5; n++ {
			seq = append(seq, promptOf(n, promptLen))
		}
	}
	prevHit, prevInput := -1.0, 1e18
	for _, host := range []int{0, 800, 1600, 3200, 6400} {
		run := runSequence(t, host, seq, 100_000)
		hit := run.tokens["device_hit"] + run.tokens["host_hit"]
		if hit < prevHit {
			t.Errorf("%d host tokens found %v tokens cached, fewer than the smaller host's %v", host, hit, prevHit)
		}
		if run.tokens["input"] > prevInput {
			t.Errorf("%d host tokens computed %v tokens, more than the smaller host's %v", host, run.tokens["input"], prevInput)
		}
		prevHit, prevInput = hit, run.tokens["input"]
	}
	if prevHit == 0 {
		t.Fatal("the largest host found nothing cached: the workload does not exercise the tier")
	}
}

// A load-back takes the time the host link takes: the request that loads a prefix back from the host
// is never faster than the transfer, and a slower link slows it.
func TestALoadBackTakesTheTimeTheHostLinkTakes(t *testing.T) {
	seq := [][]int32{promptOf(0, promptLen), promptOf(1, promptLen), promptOf(2, promptLen), promptOf(0, promptLen)}
	fast := runSequence(t, 10_000, seq, 100_000)
	if fast.cached[3] < promptLen-1 {
		t.Fatalf("no load-back happened (cached %d)", fast.cached[3])
	}
	loadBytes := int64(promptLen-1) * cellBytes
	if got, floor := time.Duration(fast.latency[3])*time.Microsecond, time.Duration(loadBytes/1000)*time.Nanosecond; got < floor {
		t.Errorf("the request that loaded %d bytes back took %v, under the %v the link needs", loadBytes, got, floor)
	}
	if !strings.Contains(fmt.Sprint(fast.tokens), "host_hit") {
		t.Errorf("no host-hit counter: %v", fast.tokens)
	}
}

// hybridTierHost is tierHost for a hybrid model: a state of stateBytes per state slot.
type hybridTierHost struct{ tierHost }

type hybridTierKernel struct{ tierKernel }

func (hybridTierKernel) SequenceFixedBytes() int64 { return 64 << 20 }

func (h hybridTierHost) Open(s engine.Spec) (Pool, error) {
	p, err := h.tierHost.Open(s)
	p.Kernel = hybridTierKernel{tierKernel{fakeKernel: h.k}}
	return p, err
}

// A hybrid model's prefix is reusable only where a recurrent state is kept. With a host tier the states
// outlive the device's few slots: a prompt asked again after others took them is served from cache, the
// part up to its last state; without one it is computed again. The tiers account for every prompt token.
func TestAHostTierKeepsAHybridModelsStates(t *testing.T) {
	var seq [][]int32
	for n := 0; n < 12; n++ {
		seq = append(seq, promptOf(n, promptLen))
	}
	seq = append(seq, seq[0])
	const args = "max_mamba_cache_size: 24\nmamba_radix_cache_strategy: extra_buffer\n"
	host := func(tokens int) hybridTierHost {
		f := newHost()
		f.arch = "Qwen3_5MoeForConditionalGeneration"
		return hybridTierHost{tierHost{fakeHost: f, hostTokens: tokens}}
	}
	without := runOn(t, host(0), args, seq, 100_000)
	with := runOn(t, host(60_000), args, seq, 100_000)
	last := len(seq) - 1
	if without.cached[last] != 0 {
		t.Fatalf("without a host tier the evicted prefix cannot be found, yet %d tokens were cached", without.cached[last])
	}
	if got := with.cached[last]; got < promptLen/2 || got >= promptLen {
		t.Errorf("with a host tier %d of the repeated prompt's %d tokens were cached; want most of them, up to its last state", got, promptLen)
	}
	if with.tokens["host_hit"] == 0 {
		t.Errorf("the prefix came from host and no host hit was counted: %v", with.tokens)
	}
	if total := with.tokens["input"] + with.tokens["device_hit"] + with.tokens["host_hit"]; total != float64(len(seq)*promptLen) {
		t.Errorf("the tiers and the computed tokens add up to %v, want the %d prompt tokens sent", total, len(seq)*promptLen)
	}
}

// Each write policy serves the prefix the device evicted, and so does each layout and IO backend: they
// change when and how KV is copied, not whether it is found.
func TestEveryWritePolicyServesAnEvictedPrefix(t *testing.T) {
	seq := [][]int32{promptOf(0, promptLen), promptOf(0, promptLen), promptOf(1, promptLen), promptOf(1, promptLen),
		promptOf(2, promptLen), promptOf(2, promptLen), promptOf(0, promptLen)}
	for _, args := range []string{"hicache_write_policy: write_through\n", "hicache_write_policy: write_through_selective\n",
		"hicache_write_policy: write_back\n", "hicache_write_policy: write_back\nhicache_io_backend: direct\n",
		"hicache_mem_layout: page_first_direct\nhicache_io_backend: direct\n"} {
		run := runOn(t, tierHost{fakeHost: newHost(), hostTokens: 10_000}, args, seq, 100_000)
		if got := run.cached[len(seq)-1]; got < promptLen-1 {
			t.Errorf("%q: the evicted prefix was served %d tokens from cache, want %d", args, got, promptLen-1)
		}
		if run.tokens["host_hit"] == 0 {
			t.Errorf("%q: no host hit was counted", args)
		}
	}
}

// A stated host size or ratio sizes the pool, and a tier beside a ratio caps it.
func TestTheHostPoolTakesItsStatedSize(t *testing.T) {
	var seq [][]int32
	for n := 0; n < 5; n++ {
		seq = append(seq, promptOf(n, promptLen))
	}
	seq = append(seq, seq[0])
	hit := func(tier int, args string) bool {
		run := runOn(t, tierHost{fakeHost: newHost(), hostTokens: tier}, "enable_hierarchical_cache: true\n"+args, seq, 100_000)
		return run.cached[len(seq)-1] >= promptLen-1
	}
	if !hit(0, "hicache_ratio: 4.0\n") || hit(0, "hicache_ratio: 0.5\n") {
		t.Error("the ratio does not size the host pool")
	}
	if !hit(0, "hicache_size: 200\n") || hit(0, "hicache_size: 20\n") {
		t.Error("the stated gigabytes do not size the host pool")
	}
	if hit(1_000, "hicache_ratio: 4.0\n") {
		t.Error("a ratio took more than the tier holds")
	}
	if hit(60_000, "hicache_ratio: 0.5\n") {
		t.Error("a small ratio took the whole tier")
	}
}
