// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package allmotifs_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// launch is the device seconds and the HBM bytes of an operation's launches on a chip.
type launch func(in facts.Instance, s motif.Shape) (seconds, bytes float64)

// on prices launches on a chip of the catalog. A compute capability that is not empty replaces the chip's own.
func on(t *testing.T, chip, capability string) launch {
	t.Helper()
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	c, err := d.Chip(chip)
	if err != nil {
		t.Fatal(err)
	}
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: c})
	if err != nil {
		t.Fatal(err)
	}
	if capability != "" {
		other := *c
		other.ComputeCapability, c = capability, &other
	}
	env, v := &motif.Env{Chip: c, SMs: c.SMCount}, th.Read()
	return func(in facts.Instance, s motif.Shape) (seconds, bytes float64) {
		t.Helper()
		ws, err := motifs.Coster{}.CostAll(in, s, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil || len(ws) == 0 {
			t.Fatalf("%+v: %d launches, %v", s, len(ws), err)
		}
		for _, w := range ws {
			seconds += waves.Pricer{}.Price(w, env, &v).Device
			bytes += w.HBM
		}
		return seconds, bytes
	}
}

var blackwell = []string{"b200", "b300", "gb200-nvl72", "gb300"}

// format is a weight and an activation type the generated experts are compiled for.
type format struct {
	in, out plan.Dtype
	flags   uint32
}

var expertFormats = map[string]format{
	"mxfp4":        {plan.DtypeMXFP4, plan.DtypeBF16, 0},
	"mxfp4, 8 bit": {plan.DtypeMXFP4, plan.DtypeFP8, 0},
	"nvfp4":        {plan.DtypeNVFP4, plan.DtypeNVFP4, 0},
	"int4":         {plan.DtypeINT4, plan.DtypeBF16, 0},
	"bf16":         {plan.DtypeBF16, plan.DtypeBF16, 0},
	"mxfp8":        {plan.DtypeFP8, plan.DtypeFP8, moe.FlagMicroscaled},
	"block fp8":    {plan.DtypeFP8, plan.DtypeFP8, 0},
}

func experts(f format, tokens, inter, hidden int64) motif.Shape {
	return motif.Shape{M: tokens, N: inter, K: hidden, Batch: 8, Groups: 128, In: f.in, Out: f.out, Flags: f.flags}
}

func expertTile(rows uint16) facts.Instance {
	return facts.Instance{Kernel: moe.KernelTRTLLM, Tile: [3]uint16{128, rows, 256}, Split: 1}
}

// GIVEN FlashInfer's generated experts in every weight format, tile and Blackwell GPU
// WHEN the tokens, the hidden size or the intermediate size double
// THEN the time never falls, and one launch of twice the tokens never takes longer than two launches.
func TestGeneratedExpertsGrowWithTheirWorkAndShareALaunch(t *testing.T) {
	for _, chip := range blackwell {
		price := on(t, chip, "")
		for name, f := range expertFormats {
			for _, rows := range []uint16{8, 16, 32, 64, 128} {
				for tokens := int64(1); tokens <= 16384; tokens *= 4 {
					base, _ := price(expertTile(rows), experts(f, tokens, 1536, 3072))
					for what, s := range map[string]motif.Shape{
						"tokens": experts(f, 2*tokens, 1536, 3072), "intermediate size": experts(f, tokens, 3072, 3072), "hidden size": experts(f, tokens, 1536, 6144),
					} {
						if p, _ := price(expertTile(rows), s); p < base*(1-1e-9) {
							t.Errorf("%s %s, tile %d, %d tokens: doubling the %s takes %g s, was %g", chip, name, rows, tokens, what, p, base)
						} else if what == "tokens" && p > 2*base*(1+1e-9) {
							t.Errorf("%s %s, tile %d: %d tokens take %g s, two launches of half %g", chip, name, rows, 2*tokens, p, 2*base)
						}
					}
				}
			}
		}
	}
}

// GIVEN enough tokens that every expert is busy
// WHEN the bytes that do not depend on the tokens are read off two token counts
// THEN they are the weights as stored: 9/16 of a byte a number in NVFP4, 33/32 in MXFP8, 2 in bf16, and a byte in block FP8.
func TestGeneratedExpertsReadTheirWeightsAsStored(t *testing.T) {
	price := on(t, "b200", "")
	for name, want := range map[string]float64{"nvfp4": 9.0 / 16, "mxfp8": 33.0 / 32, "bf16": 2, "block fp8": 1} {
		f := expertFormats[name]
		_, one := price(expertTile(64), experts(f, 65536, 1536, 3072))
		_, two := price(expertTile(64), experts(f, 131072, 1536, 3072))
		if got := (2*one - two) / (128 * 3 * 1536 * 3072); math.Abs(got/want-1) > 1e-3 {
			t.Errorf("%s: %g bytes a weight, want %g", name, got, want)
		}
	}
}

// GIVEN the same batch in three formats whose numbers grow from 4 to 8 bits, the last with a scale the kernel applies itself
// WHEN each runs its experts
// THEN each takes at least as long as the one before.
func TestGeneratedExpertsPayForWiderNumbersAndForScales(t *testing.T) {
	for _, chip := range blackwell {
		price := on(t, chip, "")
		for _, tokens := range []int64{16, 256, 8192} {
			last := 0.0
			for _, name := range []string{"nvfp4", "mxfp8", "block fp8"} {
				p, _ := price(expertTile(64), experts(expertFormats[name], tokens, 768, 6144))
				if p < last {
					t.Errorf("%s, %d tokens: %s takes %g s, the format before it %g", chip, tokens, name, p, last)
				}
				last = p
			}
		}
	}
}

// GIVEN a tile or a pair of types no kernel was compiled for WHEN the experts are costed THEN they are refused.
func TestGeneratedExpertsRefuseWhatWasNotCompiled(t *testing.T) {
	bad := experts(expertFormats["bf16"], 16, 1536, 3072)
	bad.Out = plan.DtypeNVFP4
	for _, c := range []struct {
		in facts.Instance
		s  motif.Shape
	}{{expertTile(24), experts(expertFormats["bf16"], 16, 1536, 3072)}, {expertTile(8), bad}} {
		if _, err := (motifs.Coster{}).CostAll(c.in, c.s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil); err == nil {
			t.Errorf("tile %d, %s by %s: costed", c.in.Tile[1], c.s.In, c.s.Out)
		}
	}
}

var attention = facts.Instance{Kernel: motifs.KernelTRTAttention}

func heads(q, kv int64) int64 { return q<<16 | kv }

// GIVEN a decode with generated attention
// WHEN the cache is twice as long, twice as many requests come or the cache holds 8 bits
// THEN the cache bytes read follow exactly, a longer cache never runs faster, and a fuller batch takes from as long to twice
// as long, within a tenth: the launcher splits a request over whole numbers of free SMs and joins the parts, so a
// second request that ends a split can save its joins.
func TestGeneratedDecodeFollowsItsCache(t *testing.T) {
	const slack = 0.9
	for _, chip := range blackwell {
		price := on(t, chip, "")
		for _, h := range []int64{heads(48, 8), heads(32, 32), heads(64, 1)} {
			for keys := int64(256); keys <= 65536; keys *= 4 {
				for batch := int64(1); batch <= 256; batch *= 4 {
					s := motif.Shape{Batch: batch, M: 1, K: keys, N: 128, Groups: h, In: plan.DtypeBF16}
					long, full, narrow := s, s, s
					long.K, full.Batch, narrow.In = 2*keys, 2*batch, plan.DtypeFP8
					p, b := price(attention, s)
					pl, bl := price(attention, long)
					pf, bf := price(attention, full)
					pn, bn := price(attention, narrow)
					if cache := float64(batch * (h & 0xffff) * keys * 128 * 4); bl-b != cache || b-bn != cache/2 || bf != 2*b {
						t.Errorf("%s %+v: %g bytes; longer %g, 8 bits %g, fuller %g", chip, s, b, bl, bn, bf)
					}
					if pl < p || pf < slack*p || pn > p || pf > 2*p/slack {
						t.Errorf("%s %+v: %g s; longer %g, 8 bits %g, fuller %g", chip, s, p, pl, pn, pf)
					}
				}
			}
		}
	}
}

// GIVEN a prefill with generated attention, long enough that its scores bind it
// WHEN the prompt doubles, a window slides over it, or a cached prefix as long comes before it
// THEN its time grows about four times, falls to a small part, and grows about three times.
func TestGeneratedPrefillIsBoundByItsScores(t *testing.T) {
	for _, chip := range blackwell {
		price := on(t, chip, "")
		s := motif.Shape{Batch: 4, M: 16384, K: 16384, N: 128, Groups: heads(64, 8), In: plan.DtypeBF16}
		half, window, cached := s, s, s
		half.M, half.K, window.Flags, cached.K = 8192, 8192, 128<<motifs.WindowShift, 32768
		p, _ := price(attention, s)
		h, _ := price(attention, half)
		w, _ := price(attention, window)
		c, _ := price(attention, cached)
		if p/h < 3.4 || p/h > 4 || w > p/5 || c/p < 2.7 || c/p > 3.1 {
			t.Errorf("%s: doubled %.2f, window %.3f, cached %.2f times", chip, p/h, w/p, c/p)
		}
	}
}

// GIVEN one chip as compute capability 10.0 and as 10.3, whose exponential unit is twice as fast
// WHEN each runs a long prefill and a decode
// THEN the prefill runs faster on 10.3, by less than twice, and the decode never runs slower.
func TestGeneratedPrefillUsesTheFasterExponentialUnit(t *testing.T) {
	base, ultra := on(t, "b200", "10.0"), on(t, "b200", "10.3")
	s := motif.Shape{Batch: 1, M: 16384, K: 16384, N: 128, Groups: heads(64, 8), In: plan.DtypeBF16}
	a, _ := base(attention, s)
	b, _ := ultra(attention, s)
	if b >= a || b < a/2 {
		t.Errorf("prefill: %g s on 10.0, %g on 10.3", a, b)
	}
	s.M = 1
	a, _ = base(attention, s)
	if b, _ = ultra(attention, s); b > a {
		t.Errorf("decode: %g s on 10.0, %g on 10.3", a, b)
	}
}

// GIVEN FlashInfer's generated FP8 linear, whose 32-token tile is a persistent kernel from 20000 outputs up and starts a block
// for every tile below that
// WHEN a prefill of many tiles crosses that size by one tile
// THEN it gets faster, though it has more outputs; with one tile an SM the two cost about the same; and time never falls as
// tokens grow.
func TestGeneratedLinearPaysForEveryBlockItStarts(t *testing.T) {
	tile := facts.Instance{Kernel: gemm.KernelTRTLinear, Tile: [3]uint16{128, 32}}
	for _, chip := range blackwell {
		price := on(t, chip, "")
		at := func(m, n int64) float64 {
			p, _ := price(tile, motif.Shape{M: m, N: n, K: 2048, In: plan.DtypeFP8, Out: plan.DtypeBF16})
			return p
		}
		if below, above := at(4096, 19968), at(4096, 20096); above >= below {
			t.Errorf("%s: %g s started a tile, %g persistent", chip, below, above)
		}
		last := 0.0
		for m := int64(1); m <= 16384; m *= 2 {
			p := at(m, 6144)
			if p < last {
				t.Errorf("%s: %d tokens take %g s, half %g", chip, m, p, last)
			}
			last = p
		}
	}
}
