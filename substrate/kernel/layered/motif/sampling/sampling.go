// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports round 3's FlashInfer fused top-k/top-p sampler launch (step/recipes/vllm-0.35.0.py head_ops
// :1079-1084, 88021c79a). Kernel source: FlashInfer 0.7.6.post1 include/flashinfer/sampling.cuh
// (TopKTopPSamplingFromLogits: one CTA per row, rejection rounds over the row), the version vLLM
// 3b3ffc97 pins (requirements/cuda.txt:13).

// Package sampling is the sampler motif family (KernelID 60). Counts only, no θ, no time.
package sampling

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelTopKTopP is FlashInfer's top_k_top_p_sampling_from_logits.
const KernelTopKTopP facts.KernelID = 60

// The rejection rounds over a row and the operations per logit per round are round 3's guess
// (rounds 4); each round reads the row's fp32 logits once and is one dependent round trip pair.
const (
	rounds      int64 = 4
	opsPerLogit int64 = 4
	fp32        int64 = 4
	depPerRound int64 = 2
)

// TopKTopP (KernelTopKTopP). Shape: M rows (requests), N the vocabulary; never in a graph (the
// sampler runs eagerly). One CTA per row.
func TopKTopP(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	rows, v := max(s.M, 1), s.N
	w := motif.NewWork()
	w.Grid, w.Units = float64(rows), float64(rows)
	w.Occ = 1
	w.CC = float64(v * opsPerLogit * rounds)
	w.HBM = float64(rows * v * fp32 * rounds)
	w.L2 = w.HBM
	w.Dep = float64(depPerRound * rounds)
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

func init() { motifs.Register(KernelTopKTopP, TopKTopP) }
