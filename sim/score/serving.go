package score

// The client-side metric definitions of the benchmarks the e2e cells reproduce, applied to
// BLIS's per-request rows. Each is pinned to the benchmark tool's own code:
//
//   - Serving benchmarks. InferenceX runs its own benchmark_serving.py at
//     https://github.com/SemiAnalysisAI/InferenceX/tree/29a0b9577fd79bc7cd6cb2b9eeaabe603d32e1a3:
//     utils/bench_serving/benchmark_serving.py calculate_metrics (L352-L447), the duration from
//     benchmark_start_time (L574, after the 2*concurrency warm-ups of L508-L574, launched by
//     benchmarks/benchmark_lib.sh L360) to L617, and backend_request_func.py L74-L106 (ttft from
//     the time before the POST; itl = chunk gaps). Its definitions are the ones below, checked
//     line by line. `vllm bench serve` (vLLM CI's perf-eval): vLLM at the pin,
//     vllm/benchmarks/serve.py calculate_metrics,
//     https://github.com/vllm-project/vllm/blob/3b3ffc977c2acdaebfd3b02ac61ad88584266408/vllm/benchmarks/serve.py#L626-L830
//     ttft = send to first token; tpot = (latency - ttft) / (output_len - 1) over requests with
//     output_len > 1; itl = every chunk-to-chunk gap, pooled over the requests; output
//     throughput = sum(output tokens) / benchmark duration.
//   - vLLM CI repetitions: perf-eval lib/run_vllm_bench.sh at
//     https://github.com/vllm-project/perf-eval/tree/a685abb587da83c01640e06256ac1c67a8054cc7
//     runs the benchmark R times on one server and aggregate_perf.py reports each field's
//     median over the repetitions (PREREG2 section 2).
//   - SGLang static batch: sglang.benchmark.one_batch_server at the pin,
//     https://github.com/sgl-project/sglang/blob/c4af57ff93f301846fa1da4c31f8523c08c7510d/python/sglang/benchmark/one_batch_server.py#L1050-L1140
//     last_ttft = when every request of the batch has its first token; latency = when the
//     batch's stream ends; output_throughput = bs*osl / (latency - last_ttft) (ignore_eos on a
//     random dataset); input_throughput = bs*isl / last_ttft.

import "sort"

// Request is one completed request as a benchmark client saw it, in microseconds.
type Request struct {
	ID           string
	Phase        string
	ArrivalUs    int64
	TTFTUs       *int64
	TPOTUs       *float64
	E2EUs        int64
	PromptTokens int
	OutputTokens int
	CachedTokens int
	// GapsUs are the client's chunk-to-chunk gaps.
	GapsUs []int64
}

// Serving metric keys (PREREG2 section 3; PREREG3 section 4.1).
const (
	MedianTTFTms     = "median_ttft_ms"
	MedianITLms      = "median_itl_ms"
	MedianTPOTms     = "median_tpot_ms"
	OutputTputPerGPU = "output_tput_per_gpu"
)

// Static-batch metric keys (PREREG3 section 2.2), in the tool's units (seconds, tokens/s).
const (
	LastTTFTs        = "last_ttft_s"
	LatencyS         = "latency_s"
	OutputThroughput = "output_throughput"
	InputThroughput  = "input_throughput"
)

// Metric names a scored quantity and its short label.
type Metric struct {
	Key, Name string
	// Gated: the metric enters the gates; otherwise it is reported only.
	Gated bool
}

// ServingMetrics are the serving benchmarks' metrics, in score_dev.py's order.
var ServingMetrics = []Metric{
	{MedianTTFTms, "TTFT", true}, {MedianITLms, "ITL", true}, {MedianTPOTms, "TPOT", true},
	{OutputTputPerGPU, "tput/GPU", true},
}

// StaticBatchMetrics are the static-batch metrics; input_throughput is a function of last_ttft
// and is reported, not gated (PREREG3 section 4.1).
var StaticBatchMetrics = []Metric{
	{LastTTFTs, "TTFT", true}, {LatencyS, "latency", true}, {OutputThroughput, "output tput", true},
	{InputThroughput, "input tput", false},
}

// Values are metric values by key; nil is a value the source did not report.
type Values map[string]*float64

// PhaseServing is one benchmark phase's serving metrics (run_e2e.py phase_metrics).
type PhaseServing struct {
	Values       Values
	Requests     int
	OutputTokens int
	ITLGaps      int
	DurationS    float64
	CachedTokens int
	PromptTokens int
}

// Serving computes one phase's serving metrics over its completed requests; gpus divides the
// throughput (per GPU, as vLLM CI reports it).
func Serving(rows []Request, gpus int) PhaseServing {
	var ttft, tpot, itl []float64
	t0, t1 := int64(0), int64(0)
	out := PhaseServing{Requests: len(rows)}
	for i, r := range rows {
		if r.TTFTUs != nil {
			ttft = append(ttft, float64(*r.TTFTUs)/1e3)
		}
		if r.OutputTokens > 1 && r.TPOTUs != nil {
			tpot = append(tpot, *r.TPOTUs/1e3)
		}
		end := r.ArrivalUs + r.E2EUs
		if i == 0 || r.ArrivalUs < t0 {
			t0 = r.ArrivalUs
		}
		if i == 0 || end > t1 {
			t1 = end
		}
		out.OutputTokens += r.OutputTokens
		out.CachedTokens += r.CachedTokens
		out.PromptTokens += r.PromptTokens
		for _, g := range r.GapsUs {
			itl = append(itl, float64(g)/1e3)
		}
	}
	out.ITLGaps = len(itl)
	out.DurationS = float64(t1-t0) / 1e6
	med := func(xs []float64) *float64 {
		if m, ok := Median(xs); ok {
			return &m
		}
		return nil
	}
	out.Values = Values{MedianTTFTms: med(ttft), MedianTPOTms: med(tpot), MedianITLms: med(itl)}
	if len(rows) > 0 {
		out.Values[OutputTputPerGPU] = ptr(float64(out.OutputTokens) / out.DurationS / float64(gpus))
	}
	return out
}

// GuideLLMServing computes ConfigIQ's client metrics over one phase's completed requests. GuideLLM
// (the client of the configiq dataset, 0.5 to 0.8) defines, per request: ttft from send to first
// token; tpot = request latency / output tokens, so it includes the first token; itl = (last token
// - first token) / (output tokens - 1), one value per request with more than one output token (the
// ingest tool's reading of the dataset's columns, substrate/ledger/configiq MeasuredColumns). Each
// metric is the median over requests; the output throughput is the output tokens over the window
// from the first request's start to the last one's end, per GPU. It differs from Serving in tpot
// (first token included) and in itl (a per-request mean, not the pooled chunk gaps).
func GuideLLMServing(rows []Request, gpus int) PhaseServing {
	var ttft, tpot, itl []float64
	t0, t1 := int64(0), int64(0)
	out := PhaseServing{Requests: len(rows)}
	for i, r := range rows {
		if r.TTFTUs != nil {
			ttft = append(ttft, float64(*r.TTFTUs)/1e3)
		}
		if r.OutputTokens > 0 {
			tpot = append(tpot, float64(r.E2EUs)/float64(r.OutputTokens)/1e3)
		}
		if r.OutputTokens > 1 && r.TTFTUs != nil {
			itl = append(itl, float64(r.E2EUs-*r.TTFTUs)/float64(r.OutputTokens-1)/1e3)
		}
		end := r.ArrivalUs + r.E2EUs
		if i == 0 || r.ArrivalUs < t0 {
			t0 = r.ArrivalUs
		}
		if i == 0 || end > t1 {
			t1 = end
		}
		out.OutputTokens += r.OutputTokens
		out.CachedTokens += r.CachedTokens
		out.PromptTokens += r.PromptTokens
	}
	out.ITLGaps = len(itl)
	out.DurationS = float64(t1-t0) / 1e6
	med := func(xs []float64) *float64 {
		if m, ok := Median(xs); ok {
			return &m
		}
		return nil
	}
	out.Values = Values{MedianTTFTms: med(ttft), MedianTPOTms: med(tpot), MedianITLms: med(itl)}
	if len(rows) > 0 && out.DurationS > 0 {
		out.Values[OutputTputPerGPU] = ptr(float64(out.OutputTokens) / out.DurationS / float64(gpus))
	}
	return out
}

// OverPhases is each metric's median over the phases (vLLM CI's repetitions: aggregate_perf.py
// takes the median of each field), skipping a phase that has no value for it.
func OverPhases(phases map[string]PhaseServing, metrics []Metric) Values {
	names := make([]string, 0, len(phases))
	for n := range phases {
		names = append(names, n)
	}
	sort.Strings(names)
	out := Values{}
	for _, m := range metrics {
		var xs []*float64
		for _, n := range names {
			xs = append(xs, phases[n].Values[m.Key])
		}
		out[m.Key] = MedianOpt(xs)
	}
	return out
}

// StaticBatch computes one_batch_server's metrics for a batch sent at startUs, every request
// asking for exactly isl prompt and osl output tokens.
func StaticBatch(rows []Request, startUs int64, isl, osl int) Values {
	if len(rows) == 0 {
		return Values{}
	}
	var first, last int64
	for i, r := range rows {
		ft := r.ArrivalUs
		if r.TTFTUs != nil {
			ft += *r.TTFTUs
		}
		end := r.ArrivalUs + r.E2EUs
		if i == 0 || ft > first {
			first = ft
		}
		if i == 0 || end > last {
			last = end
		}
	}
	bs := float64(len(rows))
	lastTTFT := float64(first-startUs) / 1e6
	latency := float64(last-startUs) / 1e6
	return Values{
		LastTTFTs:        ptr(lastTTFT),
		LatencyS:         ptr(latency),
		OutputThroughput: ptr(bs * float64(osl) / (latency - lastTTFT)),
		InputThroughput:  ptr(bs * float64(isl) / lastTTFT),
	}
}
