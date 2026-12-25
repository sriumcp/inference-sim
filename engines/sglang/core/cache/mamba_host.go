// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/mem_cache/unified_cache/components/mamba.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Also derived from, at the same release: python/sglang/srt/mem_cache/unified_cache/unified_tree_core.py.

package cache

import (
	"container/list"
	"fmt"
)

// This file is the state component's host tier: a node's recurrent state, one slot, is copied to host
// with the node's KV (or by itself, when the node gains a state after its KV was backed up), outlives
// the device copy there, and is brought back when a match ends on it.

// hostStateOnly is has_host_value_only: the node's state is on host and not on the device.
func (n *node) hostStateOnly() bool { return n.mamba == nil && n.mambaHost != nil }

// stateNeedsBackup is needs_incremental_backup (components/mamba.py:127-129).
func (n *node) stateNeedsBackup() bool { return n.mamba != nil && n.mambaHost == nil }

// setDeviceState is set_component_device_value (unified_tree_core.py:3331-3351): a state materialized
// under a lock is protected, and the last release makes it evictable.
func (m *mambaTree) setDeviceState(n *node, slot []int64) {
	n.mamba = append([]int64{}, slot...)
	m.hostRemove(n)
	m.insertMRU(n)
	if n.mambaLock > 0 {
		m.protected += len(n.mamba)
	} else {
		m.evictable += len(n.mamba)
	}
}

func (m *mambaTree) hostInsertMRU(n *node) {
	if m.hostPos[n] == nil {
		m.hostPos[n] = m.hostLRU.PushFront(n)
	}
}

func (m *mambaTree) hostRemove(n *node) {
	if e := m.hostPos[n]; e != nil {
		m.hostLRU.Remove(e)
		delete(m.hostPos, n)
	}
}

// acquireHostLock is acquire_component_lock with lock_host (components/mamba.py:778-804): a locked host
// state leaves the host LRU list.
func (m *mambaTree) acquireHostLock(n *node) {
	if n == m.tree.root {
		return
	}
	if n.mambaHostLock == 0 && n.mambaHost != nil {
		m.hostRemove(n)
	}
	n.mambaHostLock++
}

// releaseHostLock is release_component_lock with lock_host (:806-835).
func (m *mambaTree) releaseHostLock(n *node) {
	if n == m.tree.root {
		return
	}
	if n.mambaHostLock <= 0 {
		panic(fmt.Sprintf("cache: Mamba release hit host_lock_ref=0 on node %d", n.id))
	}
	n.mambaHostLock--
	if n.mambaHostLock == 0 {
		if n.hostStateOnly() {
			m.hostInsertMRU(n)
		}
		m.tree.updateLeaves(n)
	}
}

// evictHostState is evict_component on the host layer (:519-550): the host slot is freed to the
// caller, and the count returned is what the host pool gets back.
func (m *mambaTree) evictHostState(n *node, step *EvictionStep) int {
	m.hostRemove(n)
	if n.mambaHost == nil {
		return 0
	}
	freed := len(n.mambaHost)
	step.HostFrees[MambaComponentType] = append(step.HostFrees[MambaComponentType], n.mambaHost)
	n.mambaHost = nil
	return freed
}

// driveHostEviction is drive_host_eviction (:1421-1478): from the least recent host-only state toward
// the most recent, a host leaf goes whole and any other node gives up its host state, until num host
// slots are free.
func (m *mambaTree) driveHostEviction(num int, step *EvictionStep) {
	prev := func(e *list.Element) *list.Element {
		for ; e != nil && e.Value.(*node).mambaHostLock > 0; e = e.Prev() {
		}
		return e
	}
	for e := prev(m.hostLRU.Back()); e != nil && step.Tracker[MambaComponentType] < num; {
		x := e.Value.(*node)
		next := prev(e.Prev())
		if m.tree.host.leaves[x] {
			m.tree.evictHostLeaf(x, step)
		} else {
			step.Tracker[MambaComponentType] += m.evictHostState(x, step)
			m.tree.updateLeaves(x)
		}
		if next != nil && m.hostPos[next.Value.(*node)] != next {
			break // the leaf's eviction took the next node with it: SGLang's walk ends there
		}
		e = next
	}
}

// StateToBackUp is the state part of build_backup_spec (unified_tree_core.py:2857-2873): the device
// slot a node's backup copies to host, nil when it holds none or its state is there already.
func (c *RadixCache) StateToBackUp(id NodeID) []int64 {
	if n := c.tree.node(id); n.stateNeedsBackup() {
		return n.mamba
	}
	return nil
}

// CommitStateBackup is commit_hicache_transfer at BACKUP_HOST (components/mamba.py:1365-1370).
func (c *RadixCache) CommitStateBackup(id NodeID, host []int64) {
	if n := c.tree.node(id); n.mambaHost == nil {
		n.mambaHost = append([]int64{}, host...)
	}
}

// HostOnlyState is the state a load-back anchored at the node copies from host
// (build_hicache_transfers at LOAD_BACK, :1289-1322): its host slot, or nil when the node's state is on
// the device or nowhere.
func (c *RadixCache) HostOnlyState(id NodeID) []int64 {
	if n := c.tree.node(id); n.hostStateOnly() {
		return n.mambaHost
	}
	return nil
}

// CommitStateLoadBack is commit_hicache_transfer at LOAD_BACK (:1372-1386): the restored state is the
// node's again, its host copy kept.
func (c *RadixCache) CommitStateLoadBack(id NodeID, device []int64) {
	c.tree.mamba.setDeviceState(c.tree.node(id), device)
	c.tree.updateLeaves(c.tree.node(id))
}

// TakeStateSlot is _alloc_request_state_slot's allocation and the state pool's device_alloc_fn with its
// device_evict_fn: a slot of the state pool, a cached state evicted for it when the pool is empty.
func (c *RadixCache) TakeStateSlot() ([]int64, bool) {
	slots := c.tree.mamba.cfg.Pool.Mamba
	if s, ok := slots.Alloc(1); ok {
		return s, true
	}
	c.EvictForAlloc(KVDemand{StateSlots: 1})
	return slots.Alloc(1)
}

// FreeStateSlot returns a slot TakeStateSlot took.
func (c *RadixCache) FreeStateSlot(s []int64) { c.tree.mamba.cfg.Pool.Mamba.Free(s) }
