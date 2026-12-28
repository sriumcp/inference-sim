// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The library kernels of MiniMax-M3's block-sparse attention: MiniMax's MSA library as vLLM vendors it (C++ and CuTe DSL). Each
// has N index heads (one a key-value head). A block is 128 keys, and a token reads at most 16 of them.
const (
	KernelBlockScoreDecode  facts.KernelID = 122 // Batch bytes of cached index keys read by M requests
	KernelBlockTopK         facts.KernelID = 123 // M tokens, K of them past 16 blocks, over one buffer of 8192 scores a token, which Wide[0] launches fill before it
	KernelBlockAttendDecode facts.KernelID = 124 // M requests, K blocks each reads, Batch bytes read
	KernelBlockScore        facts.KernelID = 125 // M tokens, K index scores of a head, Wide[0] the longest request's keys, Batch bytes read
	KernelBlockLists        facts.KernelID = 126 // M tokens: the lists of the queries that read a block, and the attention's work list
	KernelBlockAttend       facts.KernelID = 127 // and the merge of its partial outputs: M tokens, Groups query heads, K blocks a head's tokens read together, Wide[0] the blocks of all prompts, Wide[1] a prompt's new tokens, Batch bytes read
)

func blockKernel(name string, w func(s *motif.Shape, sms float64, w *motif.Work)) motifs.Func {
	return func(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
		if s.N <= 0 || s.M < 0 || s.K < 0 || env == nil || env.SMs <= 0 {
			return dst, fmt.Errorf("%s: rows %d, index heads %d, keys %d", name, s.M, s.N, s.K)
		}
		k, sms := motif.NewWork(), float64(env.SMs)
		k.Grid, k.Units, k.Occ, k.Graph = sms, sms, 1, motifs.Graph(&s)
		k.HBM = float64(s.Batch)
		w(&s, sms, &k)
		return append(dst, k), nil
	}
}

// split is the clocks of the SM that finishes last where programs of at most most clocks, load of them an SM on average,
// start as SMs free up: whole rounds of the largest, or where the programs differ more, half a program past the mean.
func split(load, most float64) float64 {
	n := load / most
	return most * max(min(math.Ceil(n), n+lastRound), 1)
}

// held is the clocks of an SM that runs each programs, two or four at a time: their issue slots, or the chains of the rounds.
func held(each, issue, chain float64, atOnce int64) float64 {
	return max(each*issue, math.Ceil(each/float64(atOnce))*chain)
}

func init() {
	motifs.Register(KernelBlockScoreDecode, blockKernel("block scores", func(s *motif.Shape, sms float64, w *motif.Work) {
		w.Clocks, w.Linked = scoreStart, true // the CuTe launcher's use_pdl
	}))
	motifs.Register(KernelBlockTopK, func(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
		if s.N <= 0 || s.M <= 0 || s.K < 0 || s.K > s.M || env == nil || env.SMs <= 0 {
			return dst, fmt.Errorf("block top-k: %d tokens, %d of them long, %d index heads", s.M, s.K, s.N)
		}
		sms, rows, long := float64(env.SMs), float64(s.M*s.N), float64(s.K)/float64(s.M)
		fill, sel := motif.NewWork(), motif.NewWork()
		fill.Grid, fill.Units, fill.Occ, fill.Graph, fill.HBM = sms, sms, 1, motifs.Graph(&s), rows*bufferBytes
		sel.Grid, sel.Units, sel.Occ, sel.Graph, sel.Linked = sms, sms, 1, fill.Graph, true // sparse_topk_select.cu, enable_pdl
		chain := topkShortChain
		if s.K > 0 {
			chain = topkChain
		}
		sel.Clocks = held(math.Ceil(rows/sms), long*topkRow+(1-long)*topkShort, chain, 4)
		if s.Wide[0] > 0 {
			dst = append(dst, fill)
		}
		return append(dst, sel), nil
	})
	motifs.Register(KernelBlockAttendDecode, blockKernel("block-sparse decode", func(s *motif.Shape, sms float64, w *motif.Work) {
		// MSA's split-key attention: a request's blocks for one key-value head, two a pass, over as many programs as are free
		passes := float64(motifs.Cdiv(s.K, 2))
		w.Clocks = attendStart + decodePass*max(1, float64(s.M*s.N)*passes/sms)
	}))
	motifs.Register(KernelBlockScore, blockKernel("prefill block scores", func(s *motif.Shape, sms float64, w *motif.Work) {
		tiles := float64(s.N) * float64(s.K+s.M*scoreRows/2) / (scoreRows * scoreKeys)
		w.Clocks = scoreStart + scorePass*max(tiles/sms, math.Ceil(float64(s.Wide[0])/scoreKeys))
	}))
	motifs.Register(KernelBlockAttend, blockAttend)
	motifs.Register(KernelBlockLists, blockLists)
}

// blockAttend is the attention of the prompts, a program a list of tokens that read one block, and the merge of each row's
// partial outputs, a dependent launch.
func blockAttend(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.N <= 0 || s.M <= 0 || s.K <= 0 || s.Groups < s.N || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("block-sparse prefill: %d tokens, %d query and %d index heads, %d blocks", s.M, s.Groups, s.N, s.K)
	}
	sms, partials := float64(env.SMs), float64(s.K*s.Groups*partialBytes)
	attend := motif.NewWork()
	attend.Grid, attend.Units, attend.Occ, attend.Graph, attend.HBM = sms, sms, 1, motifs.Graph(&s), float64(s.Batch)+partials
	merge := attend

	pass := attendPass + attendExp/motifs.ExpRate(env)
	hk, tokens := float64(s.N), float64(groupRows*s.N)/float64(s.Groups) // tokens of a pass
	target := min(max(math.Ceil(math.Ceil(float64(s.M)*16*hk/tokens)/float64(2*env.SMs)), 1), maxGroups)
	rows, passes := hk*float64(s.Wide[0]), hk*float64(s.K)/tokens
	programs := max(rows, passes/target+motifs.Ratio(s.N*s.Wide[0], 2))
	most := min(target, math.Ceil(float64(s.Wide[1])/tokens))*pass + attendStart
	attend.Clocks = split((passes*pass+programs*attendStart)/sms, most)

	parts := float64(s.K) / float64(s.M)
	each := math.Ceil(float64(2*motifs.Cdiv(s.M*s.Groups, mergeRows)) / sms) // 64 of the 128 dimensions a program
	merge.Clocks = held(each, mergeBase+mergeSplit*parts, mergeChain+mergeChainSplit*parts, 2)
	merge.HBM, merge.Linked = partials, true
	return append(dst, attend, merge), nil
}

func blockLists(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.N <= 0 || s.M <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("block lists: %d tokens, %d index heads", s.M, s.N)
	}
	programs := min(3*int64(env.SMs), (s.M+listTokens-1)/listTokens)
	warp := ((s.M+programs-1)/programs + listWarps - 1) / listWarps
	hk := float64(s.N)
	for _, chain := range [...]float64{
		mapChain,
		hk * (countHead + countStep*float64((warp+31)/32)),
		rowsChain,
		tilesChain,
		hk * (scatterHead + scatterStep*float64(warp/32) + scatterTwo*float64((warp%32+1)/2)),
	} {
		k := motif.NewWork()
		k.Grid, k.Units, k.Occ, k.Clocks, k.Graph = 1, 1, 1, chain, motifs.Graph(&s)
		dst = append(dst, k)
	}
	return dst, nil
}
