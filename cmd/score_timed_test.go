package cmd

import (
	"math"
	"strconv"
	"testing"

	"github.com/inference-sim/inference-sim/sim/score"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"
)

// GIVEN a GuideLLM cell that stops after 20 s, starts 4 streams over 8 s and draws normal lengths
// WHEN its trace is written
// THEN stream k starts at 2k s, every stream has rounds for the whole run in order, and the lengths have the stated
// mean and spread and stay within five deviations and above zero.
func TestTimedTraceStaggersStreamsAndDrawsLengths(t *testing.T) {
	c := &scoreCell{ISL: 512, OSL: 200, ISLStdev: 128, Concurrency: 4, DurationS: 20, RampUpS: 8, Seed: 1}
	scored := map[int]scoredReq{}
	rows, flags := c.timedTrace(scored)
	if len(rows) != len(scored) || len(rows)%4 != 0 || flags[1] != "closed-loop" {
		t.Fatalf("%d rows, %d scored, flags %v", len(rows), len(scored), flags)
	}
	per, sum, sq := len(rows)/4, 0.0, 0.0
	for i, r := range rows {
		k := i / per
		if r[4] != "stream-"+strconv.Itoa(k) || r[5] != strconv.Itoa(i%per) || r[18] != strconv.Itoa(k*2_000_000) {
			t.Fatalf("row %d: session %s round %s arrival %s", i, r[4], r[5], r[18])
		}
		in, _ := strconv.Atoi(r[9])
		if in < 1 || in > 512+5*128 || r[10] != "200" {
			t.Fatalf("row %d: lengths %s/%s", i, r[9], r[10])
		}
		sum, sq = sum+float64(in), sq+float64(in*in)
	}
	n := float64(len(rows))
	mean, sd := sum/n, math.Sqrt(sq/n-sum*sum/n/n)
	if math.Abs(mean-512) > 40 || math.Abs(sd-128) > 30 {
		t.Errorf("lengths: mean %.0f, deviation %.0f; want 512 and 128", mean, sd)
	}
}

// GIVEN a run of 10 s in which two requests finished and one was in flight
// WHEN its metrics are read as GuideLLM reads them
// THEN only the finished two count, and the throughput is their tokens over the whole 10 s.
func TestTimedMetricsCountFinishedRequestsOverTheWholeRun(t *testing.T) {
	u := func(v int64) *int64 { return &v }
	res := &result.Result{RequestRows: []result.RequestRow{
		{ID: "a", Fate: result.FateCompleted, TTFTUs: u(100_000), E2EUs: u(1_099_000), PromptTokens: 10, OutputTokens: 1000},
		{ID: "b", Fate: result.FateCompleted, TTFTUs: u(100_000), E2EUs: u(1_099_000), PromptTokens: 10, OutputTokens: 1000},
		{ID: "c", TTFTUs: u(5_000_000), PromptTokens: 10, OutputTokens: 7},
	}}
	m := (&scoreCell{DurationS: 10, GPUs: 2}).timedMetrics(res).Values
	for name, want := range map[string]float64{score.OutputTputPerGPU: 100, score.MedianTTFTms: 100, score.MedianITLms: 1} {
		if v := m[name]; v == nil || math.Abs(*v-want) > 1e-9 {
			t.Errorf("%s = %v, want %v", name, v, want)
		}
	}
}
