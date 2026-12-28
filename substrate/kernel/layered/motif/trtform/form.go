// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, §2.7.2, Layer 3).

// Package trtform holds what the motifs of generated and compiled kernels read: the SM's shared speeds (speeds.go), the counts
// of each kernel's code (counted.go), and, here, the forms still fitted to a kernel's own timings. These two kernels have public
// source, so they are open work and not exceptions (motif/exceptions): no recorded run uses either, and a price that does is
// marked (exceptions.Open).
package trtform

// LatentPrefillForm is a causal attention launch at query and key head dimension 192 and value dimension 128 (a latent
// model's prefill).
type LatentPrefillForm struct {
	// Round trips per launch and per doubling of the queries above 64, SM clocks per score outside and inside the
	// exponential unit (the second divided by ExpRate), the key rows the triangle's edge is widened by, SM clocks per head of a request.
	Trips, QueryTrips, ScoreClocks, ExpClocks, Edge, Head float64
	// Causal is the factor of scores evaluated over the causal triangle.
	Causal float64
}

// LatentPrefillFA4 is FlashAttention 4 on the same problem. No table times it alone: it is the difference of vLLM
// 0.25.0's mla_context_module_perf rows on its two prefill backends, FLASH_ATTN and TRTLLM_RAGGED, at the same shapes on
// B200 (4068 pairs; residual 1.5% of the module). The exponential unit's share is LatentPrefill's.
var LatentPrefillFA4 = LatentPrefillForm{Trips: 52.97, QueryTrips: 18.88, ScoreClocks: 0.0635, ExpClocks: 0.0367, Edge: 10.9, Head: 11740, Causal: 1.048}

// CuteChunkForm is FlashInfer's chunk_gated_delta_rule at compute capability 10 (flashinfer 0.6.18 gdn_prefill.py, its two
// CuTe DSL paths). SM clocks. Fused: Start once and Step a 64-token chunk of the longest request, in as many waves as the
// (request, value head) programs take over the SMs. Context-parallel: CPStart once, CPStep a chunk of one piece of the
// prompt, Fix a piece in the walk that joins them, Share a (request, value head, chunk) on one SM.
type CuteChunkForm struct{ Start, Step, CPStart, CPStep, Fix, Share float64 }

// CuteChunk is fitted on AISimulate's B200 rows (vllm 0.30.0 gdn_perf, kernel source chunk_gated_delta_rule_flashinfer,
// commit 8ae6b658: 4704 rows, median error 5.6%; theta/family_bw/fit/fi_gdn.py, which predicts B300 at 5.8%, GB200 5.4%,
// GB300 6.5%).
var CuteChunk = CuteChunkForm{Start: 33220, Step: 3749, CPStart: 59650, CPStep: 8040, Fix: 5760, Share: 3687}
