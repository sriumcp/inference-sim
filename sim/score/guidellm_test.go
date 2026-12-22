package score

import (
	"math"
	"testing"
)

func req(arrival, ttft, e2e int64, out int) Request {
	return Request{ArrivalUs: arrival, TTFTUs: &ttft, E2EUs: e2e, OutputTokens: out}
}

func val(t *testing.T, v Values, k string) float64 {
	t.Helper()
	if v[k] == nil {
		t.Fatalf("%s: no value", k)
	}
	return *v[k]
}

// GuideLLM's definitions (ConfigIQ's client): tpot is the whole request over its output tokens,
// so it includes the first token; itl is the decode part over the tokens after the first, one
// value per request; both are medians over requests, and throughput is tokens over the window.
func TestGuideLLMServing_Definitions(t *testing.T) {
	// one request: 100 ms to the first token, 1.1 s in all, 11 output tokens.
	p := GuideLLMServing([]Request{req(0, 100_000, 1_100_000, 11)}, 2)
	if got := val(t, p.Values, MedianTPOTms); math.Abs(got-100) > 1e-9 { // 1100 ms / 11 tokens
		t.Errorf("tpot %v ms, want 100 (first token included)", got)
	}
	if got := val(t, p.Values, MedianITLms); math.Abs(got-100) > 1e-9 { // 1000 ms / 10 gaps
		t.Errorf("itl %v ms, want 100", got)
	}
	if got := val(t, p.Values, OutputTputPerGPU); math.Abs(got-11/1.1/2) > 1e-9 {
		t.Errorf("tput/GPU %v, want %v", got, 11/1.1/2)
	}
	// vllm bench serve's tpot excludes the first token: the two clients differ on the same request.
	if vb := Serving([]Request{{ArrivalUs: 0, E2EUs: 1_100_000, OutputTokens: 11, TTFTUs: ptrI(100_000), TPOTUs: ptr(100_000.0)}}, 2); val(t, vb.Values, MedianTPOTms) != 100 {
		t.Errorf("vllm bench tpot %v", vb.Values[MedianTPOTms])
	}
	short := GuideLLMServing([]Request{req(0, 500_000, 1_000_000, 2)}, 1) // tpot 500, itl 500
	long := GuideLLMServing([]Request{req(0, 100_000, 1_000_000, 10)}, 1)
	if val(t, short.Values, MedianTPOTms) != 500 || math.Abs(val(t, long.Values, MedianITLms)-100) > 1e-9 {
		t.Errorf("short %v long %v", short.Values, long.Values)
	}
}

func ptrI(x int64) *int64 { return &x }

// A request with one output token has no inter-token latency, and one with none has no tpot: they
// are left out of those medians, not counted as zero.
func TestGuideLLMServing_SingleTokenHasNoITL(t *testing.T) {
	p := GuideLLMServing([]Request{req(0, 100_000, 100_000, 1), req(0, 100_000, 1_100_000, 11)}, 1)
	if got := val(t, p.Values, MedianITLms); math.Abs(got-100) > 1e-9 {
		t.Errorf("itl %v, want 100 (the one-token request has none)", got)
	}
	if p.ITLGaps != 1 {
		t.Errorf("itl values %d, want 1", p.ITLGaps)
	}
	if q := GuideLLMServing([]Request{req(0, 100_000, 100_000, 0)}, 1); q.Values[MedianTPOTms] != nil {
		t.Errorf("a request with no output has tpot %v", *q.Values[MedianTPOTms])
	}
}

// The latency medians are shift-invariant in time, scale with the clock, and the throughput per GPU
// is inversely proportional to the GPU count; the order of the requests does not matter.
func TestGuideLLMServing_Laws(t *testing.T) {
	base := []Request{req(0, 80_000, 900_000, 9), req(50_000, 120_000, 1_300_000, 12), req(70_000, 200_000, 2_000_000, 10)}
	a := GuideLLMServing(base, 4)
	var shifted, scaled, reversed []Request
	for _, r := range base {
		s := r
		s.ArrivalUs += 5_000_000
		shifted = append(shifted, s)
		x := *r.TTFTUs * 3
		scaled = append(scaled, Request{ArrivalUs: r.ArrivalUs * 3, TTFTUs: &x, E2EUs: r.E2EUs * 3, OutputTokens: r.OutputTokens})
	}
	for i := len(base) - 1; i >= 0; i-- {
		reversed = append(reversed, base[i])
	}
	for _, k := range []string{MedianTTFTms, MedianTPOTms, MedianITLms, OutputTputPerGPU} {
		if val(t, GuideLLMServing(shifted, 4).Values, k) != val(t, a.Values, k) || val(t, GuideLLMServing(reversed, 4).Values, k) != val(t, a.Values, k) {
			t.Errorf("%s changes under a time shift or a reordering", k)
		}
		want := 3 * val(t, a.Values, k)
		if k == OutputTputPerGPU {
			want = val(t, a.Values, k) / 3
		}
		if got := val(t, GuideLLMServing(scaled, 4).Values, k); math.Abs(got-want) > 1e-9*want {
			t.Errorf("%s under a 3x clock: %v, want %v", k, got, want)
		}
	}
	if got, want := val(t, GuideLLMServing(base, 8).Values, OutputTputPerGPU), val(t, a.Values, OutputTputPerGPU)/2; math.Abs(got-want) > 1e-12 {
		t.Errorf("tput per GPU with twice the GPUs: %v, want %v", got, want)
	}
}

// ConfigIQ reports the four serving metrics of the other vLLM sources, and its hardware-suffixed
// names resolve like theirs.
func TestMetricsOf_ConfigIQ(t *testing.T) {
	m, err := MetricsOf(SourceConfigIQ)
	if err != nil || len(m) != len(ServingMetrics) {
		t.Fatalf("configiq metrics %v, err %v", m, err)
	}
	if _, err := MetricsOf("configiq-unknown"); err == nil {
		t.Error("an unknown source was accepted")
	}
}
