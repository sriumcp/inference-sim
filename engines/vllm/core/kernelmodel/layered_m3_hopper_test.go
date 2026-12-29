// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

const m3v024 = ", vllm_build: minimax-m3-v0.24"

func m3On(t *testing.T, chip string, tp int, engine string) func(kernel.Batch) time.Duration {
	t.Helper()
	m := openEP(t, fmt.Sprintf(m3BreakDoc, chip, tp, "FULL_AND_PIECEWISE", m3v024+engine))
	return func(b kernel.Batch) time.Duration { return m.Kernel().StepTime(b).NoOverlap }
}

// GIVEN MiniMax-M3 at v0.24.0 on H100, H200 and B200
// WHEN steps of decodes, prompts and both are priced
// THEN H200, which has H100's cores and more memory bandwidth, is never slower than H100; B200 is faster than both; and a
// step costs no less than any part of it, nor than the same step on shorter contexts.
func TestMiniMaxM3OnHopperIsOrdered(t *testing.T) {
	h100, h200, b200 := m3On(t, "h100", 8, ""), m3On(t, "h200", 8, ""), m3On(t, "b200", 8, "")
	for _, b := range []kernel.Batch{m3Step(1), m3Step(16), m3Step(64), m3Step(0, 8192), m3Step(0, 16384), m3Step(16, 8192), m3Step(16, 300, 9000)} {
		slow, mid, fast := h100(b), h200(b), b200(b)
		if mid > slow || fast >= mid {
			t.Errorf("%d requests: H100 %v, H200 %v, B200 %v", len(b.Reqs), slow, mid, fast)
		}
		for i := range b.Reqs {
			part := kernel.Batch{DecodeThreshold: b.DecodeThreshold, Reqs: b.Reqs[i:]}
			if p := h200(part); p > mid {
				t.Errorf("%d of %d requests: %v, all of them %v", len(part.Reqs), len(b.Reqs), p, mid)
			}
		}
		short := kernel.Batch{DecodeThreshold: b.DecodeThreshold, Reqs: append([]ReqShape(nil), b.Reqs...)}
		for i := range short.Reqs {
			short.Reqs[i].Computed /= 4
			if short.Reqs[i].Computed > 0 { // a decode, not a prompt's chunk
				short.Reqs[i].PromptLen = short.Reqs[i].Computed
			}
		}
		if s := h200(short); s > mid {
			t.Errorf("%d requests: %v at a quarter of the context, %v at all of it", len(b.Reqs), s, mid)
		}
	}
}

// GIVEN MiniMax-M3 on H200, whose decodes attend at most 16 blocks of 128 keys
// WHEN a decode step's context grows eightfold past them
// THEN the step grows by much less than the context: only the index scores and their top-k do.
func TestMiniMaxM3OnHopperDecodesSparsely(t *testing.T) {
	price := m3On(t, "h200", 4, "")
	at := func(ctx int) time.Duration {
		b := m3Step(32)
		for i := range b.Reqs {
			b.Reqs[i].Computed, b.Reqs[i].PromptLen = ctx, ctx
		}
		return price(b)
	}
	if a, b := at(4000), at(32000); b <= a || b > 2*a {
		t.Errorf("32 decodes: %v at 4,000 tokens, %v at 32,000", a, b)
	}
}

// GIVEN MiniMax-M3 on H200
// WHEN its MoE backend is unstated, auto or marlin
// THEN the prices agree: auto takes Marlin on compute capability 9.0.
func TestMiniMaxM3OnHopperRunsMarlinByDefault(t *testing.T) {
	want := m3On(t, "h200", 4, "")
	for _, b := range []string{"auto", "marlin"} {
		got := m3On(t, "h200", 4, ", moe_backend: "+b)
		for _, s := range []kernel.Batch{m3Step(8), m3Step(0, 4096)} {
			if g, w := got(s), want(s); g != w {
				t.Errorf("moe_backend %s: %v, unstated %v", b, g, w)
			}
		}
	}
}

// GIVEN MiniMax-M3 on compute capability 9.0 in what was not read from its source
// WHEN the layered core opens it
// THEN it is refused, naming what is lowered.
func TestMiniMaxM3OnHopperRefusesWhatWasNotRead(t *testing.T) {
	for name, c := range map[string]struct{ model, engine, want string }{
		"another build":       {"minimax-m3-mxfp8", ", vllm_build: minimax-m3-0618", "minimax-m3-v0.24"},
		"NVFP4 experts":       {"minimax-m3-nvfp4", m3v024, "NVFP4"},
		"the TRT-LLM kernels": {"minimax-m3-mxfp8", m3v024 + ", moe_backend: flashinfer_trtllm", "flashinfer_trtllm"},
	} {
		doc := strings.Replace(fmt.Sprintf(m3BreakDoc, "h200", 4, "FULL_AND_PIECEWISE", c.engine), "minimax-m3-mxfp8", c.model, 1)
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		r := DefaultRepos()
		r.Scenarios = dir
		if _, err := Open("s.yaml", r); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want a refusal naming %q", name, err, c.want)
		}
	}
}
