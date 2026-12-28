package csa_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// clocks is the SM clocks and the HBM bytes a block-sparse kernel's launches take on an accelerator of sms SMs.
func clocks(t *testing.T, k facts.KernelID, s motif.Shape, sms int) (sum, hbm float64) {
	t.Helper()
	ws, err := motifs.Coster{}.CostAll(facts.Instance{Kernel: k}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: sms}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		sum, hbm = sum+w.Clocks, hbm+w.HBM
	}
	return sum, hbm
}

// prompt is one prompt of n tokens, whole blocks of it, on 64 query and 4 key-value heads.
func prompt(n int64) motif.Shape {
	b := n / 128
	blocks := int64(0)
	for i := int64(1); i <= b; i++ {
		blocks += 128 * min(i, 16)
	}
	return motif.Shape{M: n, N: 4, Groups: 64, K: blocks, Wide: [3]int64{b, n}}
}

func TestLongerPromptsNeverCostLess(t *testing.T) {
	for _, sms := range []int{148, 152} {
		last := 0.0
		for n := int64(128); n <= 65536; n *= 2 {
			c, _ := clocks(t, csa.KernelBlockAttend, prompt(n), sms)
			if c < last {
				t.Errorf("%d SMs: a prompt of %d tokens takes %.0f clocks, one of half its length %.0f", sms, n, c, last)
			}
			last = c
		}
	}
}

// Past 2048 tokens every token reads 16 blocks, so the attention of a long prompt is linear in its tokens.
func TestLongPromptsAreLinearInTokens(t *testing.T) {
	a, ha := clocks(t, csa.KernelBlockAttend, prompt(32768), 148)
	b, hb := clocks(t, csa.KernelBlockAttend, prompt(65536), 148)
	if r := b / a; r < 1.8 || r > 2.2 {
		t.Errorf("twice the tokens take %.2f times the clocks", r)
	}
	if r := hb / ha; r < 1.95 || r > 2.1 {
		t.Errorf("twice the tokens move %.2f times the bytes", r)
	}
}

func TestMoreSMsNeverSlowAPrompt(t *testing.T) {
	for _, n := range []int64{128, 1024, 4096, 32768} {
		for _, k := range []facts.KernelID{csa.KernelBlockAttend, csa.KernelBlockScore, csa.KernelBlockTopK} {
			s := prompt(n)
			switch k {
			case csa.KernelBlockScore:
				s.K, s.Wide = n*(n+1)/2, [3]int64{n}
			case csa.KernelBlockTopK:
				s.K = max(n-2048, 0)
			}
			one, _ := clocks(t, k, s, 148)
			two, _ := clocks(t, k, s, 296)
			if two > one {
				t.Errorf("kernel %d, %d tokens: %.0f clocks on 148 SMs, %.0f on 296", k, n, one, two)
			}
		}
	}
}

// Every selected block leaves a partial output that the attention writes and the merge reads: 260 bytes a query head.
func TestPartialOutputsAreWrittenAndRead(t *testing.T) {
	s := prompt(4096)
	_, with := clocks(t, csa.KernelBlockAttend, s, 148)
	s.K *= 2
	_, twice := clocks(t, csa.KernelBlockAttend, s, 148)
	if want := float64(2 * 260 * 64 * s.K / 2); twice-with != want {
		t.Errorf("doubling the selected blocks moves %.0f more bytes, want %.0f", twice-with, want)
	}
}

// Tokens with no more blocks than they may read skip the selection.
func TestShortTokensSkipTheSelection(t *testing.T) {
	short, _ := clocks(t, csa.KernelBlockTopK, motif.Shape{M: 8192, N: 4}, 148)
	long, _ := clocks(t, csa.KernelBlockTopK, motif.Shape{M: 8192, N: 4, K: 8192}, 148)
	if long < 2*short {
		t.Errorf("a full selection takes %.0f clocks, a copy %.0f", long, short)
	}
}
