// Original to blis-sglang.

package hicache

import (
	"math/rand/v2"
	"testing"

	"github.com/inference-sim/inference-sim/engines/sglang/core/cache"
)

// Behavioural tests of the host tier under a hybrid model: each cached prefix carries one recurrent
// state, and a prefix is reusable only where its state is.

type hybridRig struct {
	t     *testing.T
	tier  *Tier
	alloc *cache.TokenAllocator
	pool  *cache.HybridRequestPool
	now   float64
}

const (
	secPerToken = 1e-3
	secPerState = 1.0
)

func newHybridRig(t *testing.T, tokens, hostTokens, states, hostStates int) *hybridRig {
	t.Helper()
	return newPolicyRig(t, "write_through", tokens, hostTokens, states, hostStates)
}

func newPolicyRig(t *testing.T, policy string, tokens, hostTokens, states, hostStates int) *hybridRig {
	t.Helper()
	r := &hybridRig{t: t, alloc: cache.NewTokenAllocator(tokens, nil, false)}
	r.pool = cache.NewHybridRequestPool(8, states, 256, true, false, false)
	rc, err := cache.NewRadixCache(cache.RadixConfig{PageSize: 1,
		Mamba: &cache.MambaTreeConfig{CheckpointInterval: 1, PathStateCap: -1, CheckpointsLevel: 3, Pool: r.pool}}, r.alloc, r.pool.RequestPool)
	if err != nil {
		t.Fatal(err)
	}
	r.tier, err = NewTier(rc, r.alloc, TierConfig{WritePolicy: policy, IOBackend: "kernel", Layout: "layer_first",
		HostTokens: hostTokens, DeviceTokens: tokens, PageSize: 1, BytesPerToken: 1, Layers: 2, DeviceStates: states, HostStates: hostStates,
		Price: func(_ bool, n, s int) float64 { return secPerToken*float64(n) + secPerState*float64(s) }})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// seq is n distinct tokens starting at from.
func seq(from, n int64) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = from + int64(i)
	}
	return out
}

// settle lets every copy in flight finish and reaps it.
func (r *hybridRig) settle() {
	r.tier.CheckHicacheEvents()
	r.now += 1e6
	r.tier.SetNow(r.now)
	r.tier.CheckHicacheEvents()
}

// insert caches toks with a state at their end, evicting for the slots it needs; false when what is
// locked leaves no room.
func (r *hybridRig) insert(toks ...int64) bool {
	r.t.Helper()
	r.tier.EvictForAlloc(cache.KVDemand{FullTokens: len(toks)})
	slots, ok := r.alloc.Alloc(len(toks))
	if !ok {
		return false
	}
	state, ok := r.tier.TakeStateSlot()
	if !ok {
		r.alloc.Free(slots)
		return false
	}
	if res := r.tier.Insert(cache.InsertParams{Key: key(toks...), Value: slots, MambaValue: state}); res.MambaExist {
		r.tier.FreeStateSlot(state)
	}
	return true
}

func (r *hybridRig) match(toks ...int64) cache.MatchResult {
	return r.tier.MatchPrefix(cache.MatchPrefixParams{Key: key(toks...)})
}

// evictDevice pushes everything unlocked off the device.
func (r *hybridRig) evictDevice() {
	r.tier.Evict(cache.EvictParams{NumTokens: 1 << 20, MambaNum: 1 << 20})
}

// loadBack admits a request on m's best match and returns the tokens loaded and the request.
func (r *hybridRig) loadBack(m cache.MatchResult) (int, *cache.Req) {
	last := m.LastDeviceNode
	req := &cache.Req{LastNode: &last}
	n, _ := r.tier.InitLoadBackFor(m.BestMatchNode, m.HostHitLength, m.MambaHostHitLength, req)
	return n, req
}

func (r *hybridRig) release(req *cache.Req) {
	if req.KV.Mamba.HoldsMamba() {
		r.tier.FreeStateSlot([]int64{*req.KV.Mamba.PoolIdx})
		req.KV.Mamba.PoolIdx = nil
	}
}

// A prefix whose KV and state both left the device is found on host, and a load-back brings back both:
// the next match is a device hit of the whole prefix, and the request holds a state of its own.
func TestAHybridPrefixComesBackWithItsState(t *testing.T) {
	r := newHybridRig(t, 64, 256, 8, 16)
	r.insert(seq(1, 20)...)
	r.settle()
	r.evictDevice()
	m := r.match(seq(1, 20)...)
	if m.DevicePrefixLen != 0 || m.HostHitLength != 20 || m.MambaHostHitLength != 1 {
		t.Fatalf("after eviction the match found %d device tokens, %d host tokens and %d host states; want 0, 20, 1", m.DevicePrefixLen, m.HostHitLength, m.MambaHostHitLength)
	}
	n, req := r.loadBack(m)
	if n != 20 || !req.KV.Mamba.HoldsMamba() {
		t.Fatalf("the load-back brought %d tokens and a state for the request: %v; want 20 and true", n, req.KV.Mamba.HoldsMamba())
	}
	if m := r.match(seq(1, 20)...); m.DevicePrefixLen != 20 || m.MambaHostHitLength != 0 {
		t.Errorf("after the load-back %d tokens match on the device with %d states on host; want 20 and 0", m.DevicePrefixLen, m.MambaHostHitLength)
	}
}

// When only the state was evicted, the KV still on the device is no hit by itself, and the load-back
// that restores the state exposes all of it, however short.
func TestAStateEvictedAloneIsLoadedBackAloneAndExposesItsKV(t *testing.T) {
	r := newHybridRig(t, 64, 256, 8, 16)
	r.insert(1, 2, 3)
	r.insert(1, 2, 3, 4, 5)
	r.settle()
	r.tier.Evict(cache.EvictParams{MambaNum: 1}) // the least recent state: the interior one, of (1 2 3)
	m := r.match(1, 2, 3)
	if m.DevicePrefixLen != 0 || m.MambaHostHitLength != 1 {
		t.Fatalf("a prefix with no state on the device matched %d tokens there, %d states on host; want 0 and 1", m.DevicePrefixLen, m.MambaHostHitLength)
	}
	if n, _ := r.loadBack(m); n != 3 {
		t.Fatalf("restoring the state exposed %d tokens, want 3", n)
	}
	if m := r.match(1, 2, 3); m.DevicePrefixLen != 3 {
		t.Errorf("%d tokens match on the device after the state came back, want 3", m.DevicePrefixLen)
	}
}

// A state that arrives on a node whose KV is on host already is backed up by itself.
func TestAStateAddedToABackedUpPrefixReachesTheHost(t *testing.T) {
	r := newHybridRig(t, 64, 256, 8, 16)
	r.insert(1, 2, 3, 4, 5, 6)
	r.settle()
	r.match(1, 2, 3, 9) // splits the node: (1 2 3) holds KV on both tiers and no state
	r.insert(1, 2, 3)
	r.settle()
	r.evictDevice()
	if m := r.match(1, 2, 3); m.HostHitLength != 3 || m.MambaHostHitLength != 1 {
		t.Errorf("the match found %d host tokens and %d host states, want 3 and 1", m.HostHitLength, m.MambaHostHitLength)
	}
}

// A load-back takes the time of what it copies: the KV once, and the state twice (the node's and the
// request's own).
func TestALoadBackIsPricedForItsStates(t *testing.T) {
	r := newHybridRig(t, 64, 256, 8, 16)
	r.insert(seq(1, 20)...)
	r.settle()
	r.evictDevice()
	r.loadBack(r.match(seq(1, 20)...))
	idx, err := r.tier.ReadyToLoadHostCache()
	if err != nil {
		t.Fatal(err)
	}
	got, want := r.tier.Controller().LoadFinishAt(idx)-r.now, 20*secPerToken+2*secPerState
	if d := got - want; d < -1e-6 || d > 1e-6 {
		t.Errorf("the load-back took %v s, want %v", got, want)
	}
}

// Whatever the order of inserts, matches, load-backs and evictions, no slot of any of the four pools is
// lost or freed twice: once nothing is in flight or held, evicting everything returns every slot.
func TestNoSlotOfAnyPoolIsLost(t *testing.T) {
	for seed := uint64(0); seed < 400; seed++ {
		rng := rand.New(rand.NewPCG(seed, 7))
		r := newPolicyRig(t, []string{"write_through", "write_back"}[seed%2], 40+rng.IntN(60), 20+rng.IntN(120), 3+rng.IntN(6), 1+rng.IntN(8))
		tokens, states := r.alloc.AvailableSize(), r.pool.Mamba.AvailableSize()
		for step := 0; step < 120; step++ {
			// Prefixes of a small alphabet share and split nodes.
			toks := make([]int64, 1+rng.IntN(24))
			for i := range toks {
				toks[i] = int64(rng.IntN(1 + i%5/4*2 + 1))
			}
			switch rng.IntN(5) {
			case 0, 1:
				r.insert(toks...)
			case 2:
				m := r.match(toks...)
				// Admission sees to it that a state slot can be had for the request and the node.
				room := r.pool.Mamba.AvailableSize()+r.tier.MambaEvictableSize() >= 3
				if room && (m.HostHitLength > 0 || m.MambaHostHitLength > 0) {
					_, req := r.loadBack(m)
					r.release(req)
					if _, err := r.tier.ReadyToLoadHostCache(); err != nil {
						t.Fatal(err)
					}
				}
			case 3:
				r.tier.Evict(cache.EvictParams{NumTokens: rng.IntN(20), MambaNum: rng.IntN(3)})
			case 4:
				r.settle()
			}
		}
		r.settle()
		r.evictDevice()
		r.tier.EvictHost(1 << 20)
		if got := r.alloc.AvailableSize(); got != tokens {
			t.Fatalf("seed %d: %d device token slots free at the end, %d at the start", seed, got, tokens)
		}
		if got := r.pool.Mamba.AvailableSize(); got != states {
			t.Fatalf("seed %d: %d device state slots free at the end, %d at the start", seed, got, states)
		}
		if got := r.tier.host.AvailableSize(); got != r.tier.HostSize() {
			t.Fatalf("seed %d: %d of %d host token slots free at the end", seed, got, r.tier.HostSize())
		}
		if got := r.tier.states.AvailableSize(); got != r.tier.states.Size() {
			t.Fatalf("seed %d: %d of %d host state slots free at the end", seed, got, r.tier.states.Size())
		}
	}
}

// Write-back copies a prefix to host only when the device gives it up, KV and state both.
func TestWriteBackKeepsWhatTheDeviceGivesUp(t *testing.T) {
	r := newPolicyRig(t, "write_back", 64, 256, 8, 16)
	r.insert(seq(1, 20)...)
	r.settle()
	if free := r.tier.host.AvailableSize(); free != r.tier.HostSize() {
		t.Fatalf("write-back put %d tokens on host before any eviction", r.tier.HostSize()-free)
	}
	r.evictDevice()
	if m := r.match(seq(1, 20)...); m.HostHitLength != 20 || m.MambaHostHitLength != 1 {
		t.Errorf("after eviction the match found %d host tokens and %d host states, want 20 and 1", m.HostHitLength, m.MambaHostHitLength)
	}
}

// A state evicted from the middle of a cached path is copied to host first, so the shorter prefix is
// still served after its state left the device.
func TestWriteBackSavesAnInteriorStateBeforeItIsDropped(t *testing.T) {
	r := newPolicyRig(t, "write_back", 64, 256, 8, 16)
	r.insert(1, 2, 3)
	r.insert(1, 2, 3, 4, 5)
	r.tier.Evict(cache.EvictParams{MambaNum: 1})
	m := r.match(1, 2, 3)
	if m.MambaHostHitLength != 1 {
		t.Fatalf("the dropped state is on host %d times, want once", m.MambaHostHitLength)
	}
	if n, _ := r.loadBack(m); n != 3 {
		t.Errorf("restoring the state exposed %d tokens, want 3", n)
	}
}

// A pass launched after a write-back eviction waits for the copies it queued: they read the slots the
// pass is about to write.
func TestWriteBackHoldsTheNextPassUntilTheCopiesLand(t *testing.T) {
	r := newPolicyRig(t, "write_back", 64, 256, 8, 16)
	r.insert(seq(1, 20)...)
	if f := r.tier.WriteFence(); f != 0 {
		t.Fatalf("a fence at %v s before any eviction", f)
	}
	r.evictDevice()
	if got, want := r.tier.WriteFence()-r.now, 20*secPerToken+secPerState; got < want-1e-9 || got > want+1e-9 {
		t.Errorf("the copies land %v s after the eviction, want %v", got, want)
	}
}

// With no room on host, write-back still frees the device: the prefix is lost, not stuck.
func TestWriteBackDropsAPrefixTheHostCannotHold(t *testing.T) {
	r := newPolicyRig(t, "write_back", 64, 4, 8, 16)
	r.insert(seq(1, 20)...)
	r.evictDevice()
	if got := r.alloc.AvailableSize(); got != 64 {
		t.Errorf("%d of 64 device slots free after evicting a prefix the host cannot hold", got)
	}
	if m := r.match(seq(1, 20)...); m.HostHitLength != 0 {
		t.Errorf("a prefix of 20 tokens is found on a host of 4: %d", m.HostHitLength)
	}
}
