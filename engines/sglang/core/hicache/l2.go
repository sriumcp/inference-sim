// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/mem_cache/unified_radix_cache.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Also derived from, at the same release: python/sglang/srt/mem_cache/unified_cache/components/full.py
// (free_host_values) and python/sglang/srt/arg_groups/hicache_hook.py (the layout and IO checks).

package hicache

import (
	"fmt"
	"slices"

	"github.com/inference-sim/inference-sim/engines/sglang/core/cache"
)

// StorageRefusalIssue is the open issue HiCache's L3 storage is refused with until it is
// modelled (X28).
const StorageRefusalIssue = "https://github.com/inference-sim/inference-sim/issues/2342"

// L2RefusalIssue is the open issue the host tier's other unmodelled parts are refused with: the
// buffer_only host memory mode, the kernel_ascend IO backend and the NPU layout (X28).
const L2RefusalIssue = "https://github.com/inference-sim/inference-sim/issues/2532"

// IOBackends are the --hicache-io-backend values SGLang accepts (server_args.py@297e54fd); the
// port models direct and kernel.
var IOBackends = []string{"direct", "kernel", "kernel_ascend"}

// L2Config is what init_hicache (unified_radix_cache.py:455-592@297e54fd) reads of the server
// arguments on the KV-only path, after SGLang's resolution (ResolveLayoutIO).
type L2Config struct {
	WritePolicy string
	IOBackend   string
	Layout      string
	// HostMemoryMode is --hicache-host-memory-mode: "cache" (or empty, its default).
	HostMemoryMode string
	// StorageBackend is --hicache-storage-backend, empty for none.
	StorageBackend string
}

// Check refuses, by name, what the port does not model, and what SGLang rejects.
func (c L2Config) Check() error {
	if c.HostMemoryMode != "" && c.HostMemoryMode != "cache" {
		if c.HostMemoryMode == "buffer_only" {
			return fmt.Errorf("hicache: --hicache-host-memory-mode buffer_only is not modelled (%s)", L2RefusalIssue)
		}
		return fmt.Errorf("hicache_host_memory_mode must be 'cache' or 'buffer_only', got %q", c.HostMemoryMode)
	}
	if c.StorageBackend != "" {
		return fmt.Errorf("hicache: --hicache-storage-backend %s is not modelled until HiCache L3 storage (%s)",
			c.StorageBackend, StorageRefusalIssue)
	}
	if !slices.Contains(WritePolicies, c.WritePolicy) {
		return fmt.Errorf("hicache: invalid write policy: %s", c.WritePolicy)
	}
	switch c.IOBackend {
	case "direct", "kernel":
	case "kernel_ascend":
		return fmt.Errorf("hicache: --hicache-io-backend kernel_ascend is not modelled (%s)", L2RefusalIssue)
	default:
		return fmt.Errorf("hicache: unsupported io backend %q", c.IOBackend)
	}
	if c.Layout == "page_first_kv_split" {
		return fmt.Errorf("hicache: --hicache-mem-layout page_first_kv_split is not modelled (%s)", L2RefusalIssue)
	}
	if !slices.Contains(Layouts, c.Layout) {
		return fmt.Errorf("hicache: unsupported layout: %s", c.Layout)
	}
	// The direct backend copies layer_first and page_first_direct only
	// (cache_controller.py:944-984); ResolveLayoutIO has already turned page_first into
	// page_first_direct.
	if c.IOBackend == "direct" && c.Layout != "layer_first" && c.Layout != "page_first_direct" {
		return fmt.Errorf("hicache: unsupported layout %q for io backend 'direct'", c.Layout)
	}
	return nil
}

// Substitution names a setting the host tier accepts although its oracle runs trace only the
// direct IO backend with the layer_first layout (the CPU oracle has no CUDA kernels): the
// decisions are traced with those two, and the setting changes only what a copy costs. Reason
// says why it changes no decision, with the SGLang source (python/sglang/srt/..., v0.5.23)
// that shows it (X19).
type Substitution struct {
	Setting string
	Traced  string
	Reason  string
}

// transportReason is why the IO backend and the host layout cannot change a cache decision: they
// appear only where a copy is issued, and the queues, acks, host free list and tree never read
// them.
//   - managers/cache_controller.py:946-966 (move_indices) moves or sorts the index pairs for the
//     backend and layout; the pairs and their count are the same.
//   - mem_cache/l2_transfer.py:132-183 issues the same per-layer loop and acks whatever the backend.
//   - mem_cache/pool_host/base.py:543-563 (alloc, free) allocate whole pages from one free list
//     for every layout, so host indices are page-aligned under every layout, not only page_first.
//   - mem_cache/unified_radix_cache.py never reads the layout or the backend.
const transportReason = "the backend and the layout are read only where a copy is issued " +
	"(managers/cache_controller.py:946-966, mem_cache/l2_transfer.py:132-183); host indices are whole pages " +
	"under every layout (mem_cache/pool_host/base.py:543-563) and mem_cache/unified_radix_cache.py never reads either, " +
	"so they change a copy's price (HostShape.Backup, LoadLayer) and no decision"

// Substitutions lists, for a resolved config that passed Check, each setting that is accepted
// but not traced, so a result can name it. The direct backend with layer_first has none.
func (c L2Config) Substitutions() []Substitution {
	var out []Substitution
	if c.IOBackend == "kernel" {
		reason := transportReason + "; the kernel's write-back with page_first stages device memory before KV sizing " +
			"(mem_cache/kv_cache_builder.py:71-110, mem_cache/pool_host/mha.py:96-132), which lowers the device pool's " +
			"token capacity, and the port takes that capacity as an input from the run, not from a memory profile"
		out = append(out, Substitution{Setting: "--hicache-io-backend kernel", Traced: "direct", Reason: reason})
	}
	switch c.Layout {
	case "page_first", "page_first_direct", "page_head", "page_unified":
		out = append(out, Substitution{Setting: "--hicache-mem-layout " + c.Layout, Traced: "layer_first", Reason: transportReason})
	}
	return out
}

// ongoingWriteThrough is _OngoingWriteThrough: the node a backup's ack is keyed on, the lock it
// holds while the copy is in flight (none under write-back), and the nodes the ack publishes.
type ongoingWriteThrough struct {
	node    cache.NodeID
	lock    *cache.LockReceipt
	publish []cache.NodeID
}

// ongoingLoadBack is _OngoingLoadBack: the anchor, its device lock and its host lock.
type ongoingLoadBack struct {
	node       cache.NodeID
	lock, host cache.LockReceipt
}

// L2 is the HiCache half of UnifiedRadixCache on the KV-only path, in its cache host-memory
// mode with no storage backend: the radix cache with a host tier attached. Insert, match, lock
// and evict are the radix cache's; L2 adds what init_hicache attaches (the write policy, the
// backups and their acks, the load-backs and theirs, host eviction) and the scheduler's HiCache
// entries (check_hicache_events, ready_to_load_host_cache, init_load_back).
type L2 struct {
	*cache.RadixCache
	cfg    L2Config
	ctrl   ControllerPort
	queues *Controller
	host   HostPoolPort

	ongoingWT map[cache.NodeID]*ongoingWriteThrough
	ongoingLB map[cache.NodeID]ongoingLoadBack
	// loadBackThreshold is load_back_threshold (unified_radix_cache.py:575): a load-back of
	// fewer tokens is not worth the copy.
	loadBackThreshold int
	// states is the host pool of a hybrid model's recurrent states (MambaPoolHost), one slot a
	// state; nil for a model with none.
	states *HostPool
	// writeFence is when the last write-back copies land, in simulated seconds: the forward pass
	// launched after them waits for it (_fence_write_back_on_streams, :4394-4419@c4af57ff).
	writeFence float64
}

var _ cache.HostTier = (*L2)(nil)

// NewL2 is init_hicache (unified_radix_cache.py:455-592@297e54fd) on rc, with the controller
// attach_hybrid_pool_to_unified_cache built over host: the tree core is told HiCache is on, and
// the write policy sets the write-through threshold (1 for write_through, 2 otherwise) and the
// write-back flag. What the port does not model is refused by name.
func NewL2(rc *cache.RadixCache, cfg L2Config, ctrl *Controller, host HostPoolPort) (*L2, error) {
	if err := cfg.Check(); err != nil {
		return nil, err
	}
	if ctrl.cfg.WritePolicy != cfg.WritePolicy {
		return nil, fmt.Errorf("hicache: the controller's write policy %s is not the cache's %s", ctrl.cfg.WritePolicy, cfg.WritePolicy)
	}
	l := &L2{RadixCache: rc, cfg: cfg, ctrl: ctrl, queues: ctrl, host: host, loadBackThreshold: 10,
		ongoingWT: map[cache.NodeID]*ongoingWriteThrough{}, ongoingLB: map[cache.NodeID]ongoingLoadBack{}}
	threshold := 2
	if cfg.WritePolicy == "write_through" {
		threshold = 1
	}
	rc.AttachHostTier(l, cfg.WritePolicy == "write_back", threshold)
	return l, nil
}

// WrapController puts wrap(controller) between the cache and its controller, and WrapHost the
// same for the host pool, so a replay can see each call the cache makes there.
func (l *L2) WrapController(wrap func(ControllerPort) ControllerPort) { l.ctrl = wrap(l.ctrl) }

// WrapHost puts wrap(host pool) between the cache and its host pool.
func (l *L2) WrapHost(wrap func(HostPoolPort) HostPoolPort) { l.host = wrap(l.host) }

// Controller is the cache's controller.
func (l *L2) Controller() *Controller { return l.queues }

// Reset is reset and _reset_full (unified_radix_cache.py:416-453): a new tree, and the
// controller's queues and the host pool emptied.
func (l *L2) Reset() {
	l.RadixCache.Reset()
	l.ongoingWT = map[cache.NodeID]*ongoingWriteThrough{}
	l.ongoingLB = map[cache.NodeID]ongoingLoadBack{}
	q := l.queues
	q.WriteQueue, q.LoadQueue, q.AckWriteQueue, q.AckLoadQueue = nil, nil, nil, nil
	q.counter.Reset()
	l.host.Clear()
	if l.states != nil {
		l.states.Clear()
	}
}

// receipt is IncLockRefResult.to_dec_params: the anchor and the host boundary, no delta.
func receipt(r cache.LockReceipt) cache.LockReceipt {
	return cache.LockReceipt{Node: r.Node, HostUUID: r.HostUUID}
}

// IncHostLockRef and DecHostLockRef are inc_host_lock_ref and dec_host_lock_ref (:1126-1136).
func (l *L2) IncHostLockRef(n cache.NodeID) cache.LockReceipt { return l.Core().IncHostLockRef(n) }

// DecHostLockRef releases a host lock.
func (l *L2) DecHostLockRef(n cache.NodeID, r cache.LockReceipt) { l.Core().DecHostLockRef(n, r) }

// ExecuteKVBackup is _execute_and_commit_kv_backup and _execute_kv_backup (:1681-1762): each
// node's device slots are queued for a copy to host slots the controller reserves (host leaves
// evicted first when the host pool is short), committed to the node, locked under write-through
// until the ack, and marked pending under the node's ack.
func (l *L2) ExecuteKVBackup(nodes []cache.NodeID, writeBack bool) (int, bool) {
	core := l.Core()
	written := 0
	for _, id := range nodes {
		device := core.BuildBackupSpec(id)
		var state []int64
		if l.states != nil {
			state = l.StateToBackUp(id)
		}
		if len(device) == 0 && len(state) == 0 {
			continue
		}
		if avail := l.host.AvailableSize(); avail < len(device) {
			need := len(device) - avail
			if l.EvictHost(need) < need {
				return 0, false
			}
		}
		core.RotationPhaseOf(id)
		host, stateHost, ok := l.write(id, device, state)
		if !ok {
			return 0, false
		}
		core.CommitBackup(id, host)
		if len(stateHost) > 0 {
			l.CommitStateBackup(id, stateHost)
		}
		var lock *cache.LockReceipt
		if !writeBack {
			r := receipt(l.IncLockRef(id))
			lock = &r
		}
		publish := core.MarkWriteThroughPending([]cache.NodeID{id}, id)
		l.ongoingWT[id] = &ongoingWriteThrough{node: id, lock: lock, publish: publish}
		written = len(host)
	}
	return written, true
}

// write queues the copy of a node's KV and state to the host slots it reserves
// (allocate_host_transfers, hybrid_cache_controller.py:709-755@c4af57ff): the state's slot evicts a
// host state when the pool is empty, and gives the KV's back when there is still none.
func (l *L2) write(id cache.NodeID, device, state []int64) (host, stateHost []int64, ok bool) {
	if len(state) == 0 {
		host, ok = l.ctrl.Write(device, nil, int64(id), false)
		return host, nil, ok
	}
	if host, ok = l.host.Alloc(len(device)); !ok {
		return nil, nil, false
	}
	if stateHost, ok = l.states.Alloc(len(state)); !ok {
		l.evictHost(cache.MambaComponentType, len(state))
		if stateHost, ok = l.states.Alloc(len(state)); !ok {
			l.FreeHostValues([][]int64{host})
			return nil, nil, false
		}
	}
	l.queues.queueWrite(host, device, stateHost, state, int64(id))
	return host, stateHost, true
}

// ReplacePendingWriteThroughNode is _replace_pending_write_through_node (:1777-1801): a split
// node's ack publishes both halves.
func (l *L2) ReplacePendingWriteThroughNode(ack, old cache.NodeID, replacement []cache.NodeID) {
	p := l.ongoingWT[ack]
	if p == nil || !slices.Contains(p.publish, old) {
		return
	}
	var out []cache.NodeID
	for _, id := range p.publish {
		if id == old {
			out = append(out, replacement...)
		} else {
			out = append(out, id)
		}
	}
	p.publish = out
}

// finishWriteThroughAck is _finish_write_through_ack (:1803-1818).
func (l *L2) finishWriteThroughAck(ack cache.NodeID) {
	p := l.ongoingWT[ack]
	delete(l.ongoingWT, ack)
	l.Core().FinishWriteThrough(p.publish, ack)
	if p.lock != nil {
		l.DecLockRef(p.node, *p.lock)
	}
}

// FreeHostValues is FullComponent.free_host_values (components/full.py:519-523): each value
// back to the host pool.
func (l *L2) FreeHostValues(values [][]int64) {
	for _, v := range values {
		if _, err := l.host.Free(v); err != nil {
			panic(err)
		}
	}
}

// EvictHost is evict_host (:1433-1445): host leaves evicted until num host slots are free.
func (l *L2) EvictHost(num int) int { return l.evictHost(cache.FullComponentType, num) }

func (l *L2) evictHost(c cache.ComponentType, num int) int {
	s := l.Core().DriveHostEviction(c, num)
	l.ApplyEvictionStep(s)
	return s.Tracker[c]
}

// FreeHostStates is MambaComponent.free_host_values (components/mamba.py:1480-1484@c4af57ff).
func (l *L2) FreeHostStates(values [][]int64) {
	for _, v := range values {
		if _, err := l.states.Free(v); err != nil {
			panic(err)
		}
	}
}

func readyAcks(q []*Ack) int {
	n := 0
	for _, a := range q {
		if !a.Finish.Query() {
			break
		}
		n++
	}
	return n
}

// WritingCheck is writing_check (:3472-3513). Under write-back it blocks: it submits what is
// queued and waits for every ack. The host does not stop for the copies: what the device runs next is
// ordered behind them (WriteFence). Otherwise it reaps the acks whose copies are done, in order.
func (l *L2) WritingCheck(writeBack bool) {
	q := l.queues
	if writeBack {
		l.ctrl.StartWriting()
		for len(l.ongoingWT) > 0 {
			for _, ack := range q.AckWriteQueue {
				l.writeFence = max(l.writeFence, ack.Finish.ReadyAt())
				ack.Finish.Synchronize()
				for _, id := range ack.NodeIDs {
					if _, ok := l.ongoingWT[cache.NodeID(id)]; ok {
						l.finishWriteThroughAck(cache.NodeID(id))
					}
				}
			}
			q.AckWriteQueue = nil
			q.holdLoadsUntil(l.writeFence)
			if len(l.ongoingWT) != 0 {
				panic("hicache: a write-back backup has no ack")
			}
		}
		return
	}
	l.writingCheck(readyAcks(q.AckWriteQueue))
}

// WriteFence is the simulated time, in seconds, before which no pass launched from now on starts: the
// device slots the write-back copies read must not be rewritten first.
func (l *L2) WriteFence() float64 { return l.writeFence }

func (l *L2) writingCheck(n int) {
	q := l.queues
	for ; n > 0; n-- {
		ack := q.AckWriteQueue[0]
		q.AckWriteQueue = q.AckWriteQueue[1:]
		ack.Finish.Synchronize()
		for _, id := range ack.NodeIDs {
			l.finishWriteThroughAck(cache.NodeID(id))
		}
	}
}

// LoadingCheck is loading_check (:3530-3584): the load-backs whose copies are done release
// their locks, and their nodes' host copies stay as duplicates.
func (l *L2) LoadingCheck() { l.loadingCheck(readyAcks(l.queues.AckLoadQueue)) }

func (l *L2) loadingCheck(n int) {
	q := l.queues
	for ; n > 0; n-- {
		ack := q.AckLoadQueue[0]
		q.AckLoadQueue = q.AckLoadQueue[1:]
		ack.Finish.Synchronize()
		for _, id := range ack.NodeIDs {
			lb := l.ongoingLB[cache.NodeID(id)]
			delete(l.ongoingLB, cache.NodeID(id))
			l.DecLockRef(lb.node, lb.lock)
			l.DecHostLockRef(lb.node, lb.host)
			l.Core().FinishLoadBack(lb.node)
		}
	}
}

// CheckHicacheEvents is check_hicache_events (:3651-3707), once per scheduler step: the pending
// backups are submitted, then the backups and load-backs whose copies are done are reaped. One
// rank is modelled, so the counts need no reduction.
func (l *L2) CheckHicacheEvents() {
	l.FlushPendingBackups()
	w, ld := readyAcks(l.queues.AckWriteQueue), readyAcks(l.queues.AckLoadQueue)
	l.writingCheck(w)
	l.loadingCheck(ld)
}

// FlushPendingBackups is flush_pending_backups (:3709-3713): the queued backups as one copy.
func (l *L2) FlushPendingBackups() { l.ctrl.StartWriting() }

// ReadyToLoadHostCache is ready_to_load_host_cache (:3715-3721): the queued load-backs start, on
// the layer counter's next event, whose index it returns (-1 when none is queued).
func (l *L2) ReadyToLoadHostCache() (int, error) { return l.ctrl.StartLoading() }

// LoadBackIsCacheOwned is load_back_is_cache_owned (:3626-3629): with no external linker, a
// load-back's slots belong to the tree.
func (l *L2) LoadBackIsCacheOwned() bool { return true }

// ReleaseHostResources is release_host_resources (:603-607): the host pool is destroyed.
func (l *L2) ReleaseHostResources() { l.host.Destroy() }

// LoadBack is load_back and _load_back_transfers (:1820-1937): the evicted path from node up is
// copied back to device slots the controller reserves, the device evicted first when it is
// short. The path stays locked on both tiers until loading_check reaps its ack. False when the
// path is too short to be worth it, does not fit memQuota, or finds no device room.
//
// A state on host alone comes back too, twice: onto the node, and into req's own state slot, which
// is taken here (MambaComponent.prepare_load_back and finalize_load_back,
// components/mamba.py:1191-1226@c4af57ff). A state to load is worth a copy whatever the KV's length.
func (l *L2) LoadBack(node cache.NodeID, memQuota *int, req *cache.Req) bool {
	core := l.Core()
	hostLock := receipt(l.IncHostLockRef(node))
	res := l.IncLockRef(node)
	lock := receipt(res)
	reqSlot := l.prepareStateLoadBack(node, req)
	fail := func() bool {
		l.DecLockRef(node, lock)
		l.DecHostLockRef(node, hostLock)
		if reqSlot != nil {
			l.FreeStateSlot(reqSlot)
			req.KV.Mamba.PoolIdx = nil
		}
		return false
	}
	spec := core.BuildLoadBackSpec(node)
	var state []int64
	if l.states != nil {
		state = l.HostOnlyState(node)
	}
	kv := len(spec.Host)
	delta := 0
	if res.Delta != nil {
		delta = *res.Delta
	}
	if (kv < max(1, l.loadBackThreshold) && len(state) == 0) || (memQuota != nil && kv+delta > *memQuota) {
		return fail()
	}
	alloc := l.Allocator()
	if alloc.OwnerAvailableSize() < kv {
		l.EvictForAlloc(cache.KVDemand{FullTokens: kv})
		if alloc.OwnerAvailableSize() < kv {
			return fail()
		}
	}
	device, nodeSlot, ok := l.load(node, spec.Host, state, req)
	if !ok {
		return fail()
	}
	l.DecLockRef(node, lock)
	l.ApplyActions(core.CommitLoadBack(node, device, spec))
	if nodeSlot != nil {
		l.CommitStateLoadBack(node, nodeSlot)
	}
	l.ongoingLB[node] = ongoingLoadBack{node: node, lock: receipt(l.IncLockRef(node)), host: hostLock}
	return true
}

// prepareStateLoadBack is prepare_load_back: the state slot req loads its copy into, taken unless it
// holds one already or the node's state is not on host alone.
func (l *L2) prepareStateLoadBack(node cache.NodeID, req *cache.Req) []int64 {
	if l.states == nil || req == nil || req.KV.Mamba.HoldsMamba() || l.HostOnlyState(node) == nil {
		return nil
	}
	slot, ok := l.TakeStateSlot()
	if !ok {
		panic("hicache: Cannot alloc mamba for load_back")
	}
	if req.KV.Mamba == nil {
		req.KV.Mamba = &cache.MambaKV{}
	}
	req.KV.Mamba.PoolIdx = &slot[0]
	return slot
}

// load queues the copy of the KV at host slots host, and of the state at state, to the device
// (hybrid_cache_controller.py:1246-1319@c4af57ff): the KV takes device slots of its own, and the state
// one for the node besides req's.
func (l *L2) load(node cache.NodeID, host, state []int64, req *cache.Req) (device, nodeSlot []int64, ok bool) {
	if len(state) == 0 {
		device, ok = l.ctrl.Load(host, nil, int64(node))
		return device, nil, ok
	}
	device = []int64{}
	if len(host) > 0 {
		if device, ok = l.Allocator().Alloc(len(host)); !ok {
			return nil, nil, false
		}
	}
	if nodeSlot, ok = l.TakeStateSlot(); !ok {
		if len(device) > 0 {
			l.Allocator().Free(device)
		}
		return nil, nil, false
	}
	from, to := append([]int64{}, state...), append([]int64{}, nodeSlot...)
	if req != nil && req.KV.Mamba.HoldsMamba() {
		from, to = append(from, state...), append(to, *req.KV.Mamba.PoolIdx)
	}
	l.queues.queueLoad(host, device, from, to, int64(node))
	return device, nodeSlot, true
}

// InitLoadBackParams is InitLoadBackParams (base_prefix_cache.py@297e54fd).
type InitLoadBackParams struct {
	BestMatchNode cache.NodeID
	HostHitLength int
	// StateHitLength is mamba_host_hit_length: the match's state is on host alone.
	StateHitLength int
	MemQuota       *int
	Req            *cache.Req
}

// InitLoadBack is init_load_back (:3586-3624): when the best match is on host, it is loaded
// back, and the tokens loaded and the new device anchor are returned; otherwise none, and the
// request's own anchor.
func (l *L2) InitLoadBack(p InitLoadBackParams) (int, cache.NodeID) {
	last := *p.Req.LastNode
	core := l.Core()
	if core.IsFullDeviceEvicted(p.BestMatchNode) || p.HostHitLength > 0 || p.StateHitLength > 0 {
		if l.LoadBack(p.BestMatchNode, p.MemQuota, p.Req) {
			idx := core.CollectFullDeviceIndices(p.BestMatchNode, last)
			if len(idx) == 0 {
				return 0, last
			}
			return len(idx), p.BestMatchNode
		}
	}
	return 0, last
}

// InitLoadBackFor is InitLoadBack as the scheduler calls it (sched.HostCache): the match's anchor
// and host hit, and the request whose device anchor the load-back moves.
func (l *L2) InitLoadBackFor(best cache.NodeID, hostHit, stateHit int, req *cache.Req) (int, cache.NodeID) {
	return l.InitLoadBack(InitLoadBackParams{BestMatchNode: best, HostHitLength: hostHit, StateHitLength: stateHit, Req: req})
}
