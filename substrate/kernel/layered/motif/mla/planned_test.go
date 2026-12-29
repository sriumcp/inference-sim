package mla

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
)

// planBusiest walks MLAPlan's heap (include/flashinfer/attention/scheduler.cuh:1621-1777@v0.7.4) for requests alike and
// returns the 64-key steps of its busiest cluster and the works it hands out: every tile of query rows from the last, cut at
// the limit, to the cluster with the least cost so far (2 x rows + keys).
func planBusiest(requests, q, keys, heads, sms int64) (steps, works int64) {
	cluster := int64(1)
	if q*heads > 64 {
		cluster = 2
	}
	tile, n := cluster*64, sms/cluster
	tiles := (q*heads + tile - 1) / tile
	end := func(t int64) int64 { return min(keys, keys-q+((t+1)*tile+heads-1)/heads) }
	var total int64
	for t := range tiles {
		total += requests * end(t)
	}
	limit := csa.PlannedLimit((total + n - 1) / n)
	cost, load := make([]int64, n), make([]int64, n)
	for range requests {
		for t := tiles - 1; t >= 0; t-- {
			for left := end(t); left > 0; left -= limit {
				least := 0
				for c := range cost {
					if cost[c] < cost[least] {
						least = c
					}
				}
				part := min(left, limit)
				cost[least] += 2*tile + part
				load[least] += (part + 63) / 64
				works++
			}
		}
	}
	for _, l := range load {
		steps = max(steps, l)
	}
	return steps, works
}

// GIVEN captured prefills and chunks of the sizes SGLang captures, for 8 and 64 query heads a rank on 148 SMs
// WHEN FlashInfer's planned FA2 kernel is counted
// THEN the busiest program's tensor work is the busiest cluster's in the host's own schedule to 3%.
func TestPlannedFA2CountsTheHostsSchedule(t *testing.T) {
	const perStep = 2 * 64 * 64 * (512 + 64 + 512)
	for _, c := range []struct{ requests, q, keys, heads int64 }{
		{1, 8192, 8192, 8}, {4, 2048, 2048, 8}, {1, 2048, 2048, 64}, {1, 2048, 8192, 64}, {1, 512, 8192, 64}, {2, 1024, 4096, 8}, {1, 64, 8192, 8},
	} {
		s := motif.Shape{Batch: c.requests, M: c.q, K: c.keys, N: 512, Groups: c.heads<<16 | 1, In: plan.DtypeBF16, Flags: 64 << DimShift}
		ws, err := PlannedFA2(facts.Instance{}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
		if err != nil || len(ws) != 1 {
			t.Fatalf("%+v: %d works, %v", c, len(ws), err)
		}
		steps, works := planBusiest(c.requests, c.q, c.keys, c.heads, 148)
		if got := ws[0].TCBF16 / perStep; got < 0.97*float64(steps) || got > 1.03*float64(steps) {
			t.Errorf("%+v: %.0f steps on the busiest program, the plan's heap gives %d (%d works)", c, got, steps, works)
		}
	}
}

// An fp8 cache takes the kernel's other tiles and its repack to bf16, which are not counted.
func TestPlannedFA2RefusesAnFP8Cache(t *testing.T) {
	s := motif.Shape{Batch: 1, M: 64, K: 64, N: 512, Groups: 8<<16 | 1, In: plan.DtypeFP8, Flags: 64 << DimShift}
	if _, err := PlannedFA2(facts.Instance{}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil); err == nil {
		t.Error("an fp8 cache was counted")
	}
}
