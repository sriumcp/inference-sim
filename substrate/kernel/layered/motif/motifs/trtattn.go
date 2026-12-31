// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). FlashInfer's TRT-LLM generated attention on compute
// capability 10, counted from its compiled kernels and its launcher.

package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// KernelTRTAttention is one TRT-LLM generated attention launch (csrc/trtllm_fmha_kernel_launcher.cu, flashinfer
// v0.7.6.post1).
const KernelTRTAttention facts.KernelID = 116

// generationRows is the most queries a request brings to a generation kernel: a speculative verify's rows run there
// (trtllm_mha_backend.py forward_extend under target verify, spec_dec_params), sharing one read of the cache.
const generationRows = 16

// TRTAttention is KernelTRTAttention. Shape {Batch requests, M queries, K keys per request, N head dim, Groups
// Hq<<16|Hkv, In the cache type, Flags FlagGraph and the window}.
func TRTAttention(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hkv := Heads(&s)
	if s.Batch <= 0 || s.M <= 0 || s.K < s.M || s.N <= 0 || hkv <= 0 || hq%hkv != 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("trt attention: requests %d, queries %d, keys %d, head dim %d, heads %d/%d", s.Batch, s.M, s.K, s.N, hq, hkv)
	}
	if s.M == 1 || s.M <= generationRows && s.K > s.M {
		return append(dst, trtDecode(&s, hq, hkv, int64(env.SMs))), nil
	}
	p := PrefillLaunch{Units: s.Batch * hq * max(s.N/prefillDim, 1), Queries: s.M, Cached: s.K - s.M, Window: Window(&s), Causal: true}
	dim := min(s.N, prefillDim)
	p.Scores = ProductClocks(trtform.KeyTile * trtform.KeyTile * dim * int64(s.In.Bits()) / 16) // fp8 products are twice as fast
	p.Sums = p.Scores
	p.TileBytes = float64(trtform.KeyTile*dim*bf16Bytes) + float64(trtform.KeyTile*dim*2*int64(s.In.Bits())/8)*float64(hkv)/float64(hq)
	w := p.Work(dim, env)
	w.Graph = Graph(&s)
	return append(dst, w), nil
}

const (
	bf16Bytes  int64 = 2
	prefillDim int64 = 256 // a wider head runs as several of this width
)

// ProductClocks is the SM clocks of a 16-bit matrix product of macs multiply-adds.
func ProductClocks(macs int64) float64 { return float64(2*macs) / trtform.ProductFlops }

// trtDecode is the generated decode: a block per (request, key head), over which the launcher splits the keys while SMs
// are free. A block streams its keys, a tile of values and one of keys a step, against one query tile; the longest of the
// reads, the two products and the softmax sets the step.
func trtDecode(s *motif.Shape, hq, hkv, sms int64) motif.Work {
	rows := hq / hkv * s.M
	t := &trtform.DecodeTiles[len(trtform.DecodeTiles)-1]
	for i := range trtform.DecodeTiles {
		if rows <= trtform.DecodeTiles[i].Rows {
			t = &trtform.DecodeTiles[i]
			break
		}
	}
	k := s.K
	if win := Window(s); win > 0 {
		k = min(k, win+trtform.KeyTile-1)
	}
	units := s.Batch * hkv * Cdiv(rows, t.Rows)
	longest := Longest(s)
	if win := Window(s); win > 0 {
		longest = min(longest, win+trtform.KeyTile-1)
	}
	split := SplitKeys(longest, t.KeyStep, units, sms)
	tiles := Cdiv(units*split, sms)
	most := Busiest(k, longest, units*split, hkv*Cdiv(rows, t.Rows)*split, sms)
	steps := float64(t.KeyStep / trtform.KeyTile * Cdiv(Cdiv(most, t.KeyStep), split))
	pair := 2 * s.N * int64(s.In.Bits()) / 8 // a token's key and value bytes in a head
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = float64(sms), float64(sms), 1, Graph(s)
	w.Tiles = float64(tiles)
	w.Clocks = steps * max(t.Score, ProductClocks(2*trtform.KeyTile*t.Rows*s.N*int64(s.In.Bits())/16))
	w.Load = steps * float64(trtform.KeyTile*pair)
	w.Tail, w.TailTrips = t.Final, t.Trips
	w.UGdep = trtform.FrontTrips
	w.HBM = float64(s.Batch*hkv*k*pair + s.Batch*hq*s.M*s.N*2*bf16Bytes)
	Join(&w, split)
	return w
}

// Longest is the most keys any request of an attention problem has: Wide[1] where its operator states it, else K, the mean.
func Longest(s *motif.Shape) int64 { return max(s.K, s.Wide[1]) }

// SplitKeys is the blocks the launcher gives one unit's k keys: at least two steps each, while the units leave SMs free
// (fmhaKernels.cuh, mMaxNumCtasPerSeqKv).
func SplitKeys(k, step, units, sms int64) int64 {
	return max(min((k+2*step-1)/(2*step), sms/units), 1)
}

// Join adds the last block's sum of a split unit's partial results.
func Join(w *motif.Work, split int64) {
	if split > 1 {
		passes := float64(Cdiv(split, trtform.PartialPass))
		w.Dep, w.Once = trtform.JoinTrips+passes, trtform.PartialClocks*passes
	}
}

// PrefillLaunch is a generated prefill: Units (request, head) pairs of Queries new tokens after Cached ones, or, not
// Causal, against Cached keys alone. Scores and Sums are the clocks of a step's two matrix products, queries by keys and
// scores by values, TileBytes the bytes a query tile waits for before its first step.
//
// Group is the heads whose queries of one token follow each other in a unit's rows (0: one), and Split the blocks a unit's
// keys are split over (0: one), counted in Units. Of the key tiles a query tile walks, up to Biased take BiasClocks more in
// the softmax loop and the others FarClocks.
type PrefillLaunch struct {
	Units, Queries, Cached, Window int64
	Causal                         bool
	Scores, Sums, TileBytes        float64
	Group, Split, Biased           int64
	BiasClocks, FarClocks          float64
}

// Work is the launch at head dimension dim. Its blocks go to the SMs in turn, every unit's first block before any second
// one, and a later block has at least as many keys, so the SM of the last full block has the most work.
func (p *PrefillLaunch) Work(dim int64, env *motif.Env) motif.Work {
	t := &trtform.PrefillTiles[len(trtform.PrefillTiles)-1]
	for i := range trtform.PrefillTiles {
		if dim <= trtform.PrefillTiles[i].Dim {
			t = &trtform.PrefillTiles[i]
			break
		}
	}
	rate, score := ExpRate(env), t.Score
	if rate > 1 {
		score = t.ScoreUltra
	}
	// The softmax loop writes the scores that the second product reads, so those take turns; the next step's first product
	// runs beside them. Two query tiles run the loop side by side and share the exponential unit and the tensor cores.
	tiles := Cdiv(p.Queries, trtform.KeyTile)
	exps := Ratio(trtform.KeyTile*trtform.KeyTile, 1) / (trtform.ExpClock * rate)
	products := p.Scores + p.Sums
	one := max(score+exps+p.Sums, products)
	two := max(score+(exps+p.Sums)+(exps+p.Sums), products+products)
	sms := int64(env.SMs)
	blocks := Cdiv(tiles, t.Tiles)
	last := p.Units*blocks - 1
	clocks, n := p.busiest(last, blocks, tiles, t.Tiles, sms, one, two)
	if tiles%t.Tiles != 0 && blocks > 1 {
		if c, m := p.busiest(last-p.Units, blocks, tiles, t.Tiles, sms, one, two); c > clocks {
			clocks, n = c, m
		}
	}
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ = float64(sms), float64(sms), 1
	w.Clocks = clocks + n*(trtform.PrefillFinal+trtform.PrefillRestart+float64(trtform.KeyTile*dim)*trtform.TileElement)
	w.UGdep = trtform.FrontTrips + n*trtform.PrefillTrips
	full := float64(p.Queries) / float64(trtform.KeyTile*tiles)
	w.SerialHBM = p.TileBytes * float64(min(p.Units*blocks, sms)) * n * full
	return w
}

// busiest is the step clocks and the query tiles of the SM that runs block at (and every sms-th one before and after it).
func (p *PrefillLaunch) busiest(at, blocks, tiles, perBlock, sms int64, one, two float64) (clocks, n float64) {
	first := at % sms
	seen := int64(0) // the SM's blocks among the first b rows of blocks
	for b := int64(0); b < blocks; b++ {
		upto := int64(0)
		if end := (b + 1) * p.Units; end > first {
			upto = (end-first-1)/sms + 1
		}
		c := float64(upto - seen)
		seen = upto
		if c == 0 {
			continue
		}
		i := b * perBlock
		a := p.keyTiles(i)
		clocks += c * p.bias(a)
		if perBlock == 1 || i+1 >= tiles {
			clocks, n = clocks+c*float64(a)*one, n+c
			continue
		}
		z := p.keyTiles(i + 1)
		clocks += c * p.bias(z)
		both := z
		if g := max(p.Group, 1); p.Window > 0 && z == Cdiv(p.windowTiles(), max(p.Split, 1)) && (i+1)/g > i/g {
			both-- // the window has moved by a tile between the two
		}
		both = min(a, both)
		clocks, n = clocks+c*(float64(both)*two+float64(a+z-2*both)*one), n+c+c
	}
	return clocks, n
}

func (p *PrefillLaunch) windowTiles() int64 {
	return Cdiv(p.Window+trtform.KeyTile-1, trtform.KeyTile)
}

// keyTiles is the key tiles query tile i walks.
func (p *PrefillLaunch) keyTiles(i int64) int64 {
	k := Cdiv(p.Cached, trtform.KeyTile)
	if p.Causal {
		k += i/max(p.Group, 1) + 1
	}
	if p.Window > 0 {
		k = min(k, p.windowTiles())
	}
	return Cdiv(k, max(p.Split, 1))
}

// bias is the clocks a relative bias adds to the softmax loop of a query tile that walks k key tiles.
func (p *PrefillLaunch) bias(k int64) float64 {
	near := min(k, Cdiv(p.Biased, max(p.Split, 1)))
	return float64(near)*p.BiasClocks + float64(k-near)*p.FarClocks
}

// ExpRate is the chip's exponential-unit throughput over compute capability 10.0's (trtform.ExpRate).
func ExpRate(env *motif.Env) float64 {
	if env != nil && env.Chip != nil {
		if r, ok := trtform.ExpRate[env.Chip.ComputeCapability]; ok {
			return r
		}
	}
	return 1
}

func init() { Register(KernelTRTAttention, TRTAttention) }
