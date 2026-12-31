// EXPERIMENTAL (DESIGN_R4 §2): the kernels of Qwen3.5's gated delta nets by SGLang release and linear-attention flag.

package cmd

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
)

const (
	bf16State  = "mamba_ssm_dtype: bfloat16, chunked_prefill_size: 16384, "
	decodeFI   = "linear_attn_decode_backend: flashinfer, "
	prefillFI  = "linear_attn_prefill_backend: flashinfer, "
	prefillTri = "linear_attn_prefill_backend: triton, "
	// long is a prefill the GPU bounds: under it the host's launches do, and a kernel's time does not show.
	long   = 65536
	eagle  = "speculative_algorithm: EAGLE, speculative_eagle_topk: 1, "
	chain4 = eagle + "speculative_num_steps: 3, speculative_num_draft_tokens: 4, "
	chain2 = eagle + "speculative_num_steps: 1, speculative_num_draft_tokens: 2, "
)

// deltaNet opens Qwen3.5 on two B200 (or, hopper, eight H100) with settings, as release build runs it ("" the pin).
func deltaNet(t *testing.T, hopper bool, build, settings string) (*latencykernel.Layered, error) {
	t.Helper()
	file := sglLayeredQwen35
	if hopper {
		file = "qwen3.5-fp8-h100-tp8-ep8-sglang.yaml"
	}
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, file))
	if err != nil {
		t.Fatal(err)
	}
	if build != "" {
		settings += sglangBuildKey + ": " + build + ", "
	}
	return sglangLayeredOfDoc(strings.Replace(string(b), "engine: {trust", "engine: {"+settings+"trust", 1))
}

// us prices b under release build and settings, in microseconds.
func us(t *testing.T, hopper bool, build, settings string, b kernel.Batch) float64 {
	t.Helper()
	k, err := deltaNet(t, hopper, build, settings)
	if err != nil {
		t.Fatalf("%s %s: %v", build, settings, err)
	}
	return k.StepTimeInto(b, nil).Overlap.Seconds() * 1e6
}

// near is whether two prices of the same launches agree, to the rounding of a step's sum.
func near(a, b float64) bool { return a-b < 0.01 && b-a < 0.01 }

// GIVEN Qwen3.5 on two B200 under the releases that merged launches of its mixers
// WHEN a decode of 4 requests and a long prefill are priced
// THEN each merge makes its decodes cheaper, v0.5.15 (attention's norms and rotary) and v0.5.19 (the projection's split and
// the convolution), as do v1.0.0's kernels for few tokens, and moves the prefill, whose kernels hide some launches, by no more than the decode; releases
// that merge nothing cost the same.
func TestEachMergedLaunchMakesItsOwnStepsCheaper(t *testing.T) {
	decode, prefill := decodeBatch(4, 2000), prefillBatch(long)
	for _, c := range []struct {
		older, newer, settings string
		merges                 bool
	}{
		{"v0.5.14", "v0.5.15", bf16State, true},
		{"v0.5.16", "v0.5.18", bf16State + "bf16_gemm_backend: cutedsl, ", false}, // v0.5.17 picks these kernels unasked
		{"v0.5.18", "v0.5.19", bf16State, true},
		{"v0.5.19", "v0.5.22", bf16State, false},
		{"v0.5.19", "v0.5.22", bf16State + prefillFI + decodeFI, false},
		{"v0.5.22", "", bf16State, true}, // captured products of few tokens run on FlashInfer's kernels
	} {
		// 15 attentions save two launches or 45 delta nets one, over a microsecond each.
		a, b := us(t, false, c.older, c.settings, decode), us(t, false, c.newer, c.settings, decode)
		saved := a - b
		if c.merges && saved < 30 || !c.merges && !near(a, b) {
			t.Errorf("decode of %s to %q (%s): %.2f us to %.2f, merges launches: %t", c.older, c.newer, c.settings, a, b, c.merges)
		}
		if a, b := us(t, false, c.older, c.settings, prefill), us(t, false, c.newer, c.settings, prefill); math.Abs(a-b) > max(1e-5*a, saved) {
			t.Errorf("prefill of %s to %q (%s): %.2f us to %.2f", c.older, c.newer, c.settings, a, b)
		}
	}
}

// GIVEN Qwen3.5 on two B200 with a bf16 state
// WHEN one mode's linear attention backend is set to FlashInfer
// THEN that mode's steps alone change, and get cheaper, decodes by more the more requests they step.
func TestALinearAttentionFlagChangesItsOwnMode(t *testing.T) {
	gain := func(flag string, b kernel.Batch) float64 {
		return us(t, false, "v0.5.19", bf16State, b) - us(t, false, "v0.5.19", bf16State+flag, b)
	}
	few, many := gain(decodeFI, decodeBatch(4, 2000)), gain(decodeFI, decodeBatch(64, 2000))
	if few <= 0 || many <= few {
		t.Errorf("FlashInfer's decode saves %.1f us at 4 requests and %.1f at 64", few, many)
	}
	if g := gain(prefillFI, prefillBatch(long)); g <= 0 {
		t.Errorf("FlashInfer's prefill saves %.1f us", g)
	}
	if a, b := gain(decodeFI, prefillBatch(long)), gain(prefillFI, decodeBatch(16, 2000)); !near(a, 0) || !near(b, 0) {
		t.Errorf("the decode's flag moves a prefill by %.2f us, the prefill's a decode by %.2f", a, b)
	}
}

// GIVEN Qwen3.5 with no prefill flag
// WHEN a prefill is priced by release, chunk size, state type and GPU
// THEN it costs what FlashInfer's kernel does inside the domain SGLang validated, and what Triton's does outside it: on
// Blackwell from v0.5.16, chunks of at most 8192 tokens over a bf16 state; on Hopper from v0.5.19, at most 32768 over fp32.
func TestAPrefillDefaultsToFlashInferInsideItsDomain(t *testing.T) {
	const small, large = "chunked_prefill_size: 8192, ", "chunked_prefill_size: 16384, "
	const huge, bf16, fp32 = "chunked_prefill_size: 32800, ", "mamba_ssm_dtype: bfloat16, ", "mamba_ssm_dtype: float32, "
	for _, c := range []struct {
		hopper          bool
		build, settings string
		flashinfer      bool
	}{
		{false, "", small + bf16, true}, {false, "v0.5.16", small + bf16, true}, {false, "v0.5.15", small + bf16, false},
		{false, "", large + bf16, false}, {false, "", small + fp32, false},
		{true, "", large + fp32, true}, {true, "v0.5.19", large + fp32, true}, {true, "v0.5.18", large + fp32, false},
		{true, "", huge + fp32, false}, {true, "", small + bf16, false},
	} {
		b := prefillBatch(long)
		got, triton := us(t, c.hopper, c.build, c.settings, b), us(t, c.hopper, c.build, c.settings+prefillTri, b)
		if near(got, triton) == c.flashinfer {
			t.Errorf("hopper %t, %q, %s: %.1f us and Triton's %.1f, want FlashInfer: %t", c.hopper, c.build, c.settings, got, triton, c.flashinfer)
		}
		if c.flashinfer {
			if want := us(t, c.hopper, c.build, c.settings+prefillFI, b); !near(got, want) {
				t.Errorf("hopper %t, %q, %s: %.1f us, %.1f with the flag", c.hopper, c.build, c.settings, got, want)
			}
		}
	}
}

// GIVEN Qwen3.5 on two B200 with its drafter, a bf16 state and FlashInfer's decode
// WHEN verifies of 8 requests are priced
// THEN they run FlashInfer's kernel unless the verify's own flag says Triton or the release is v0.5.12, whose FlashInfer
// verifies on Hopper alone; and a wider verify costs more.
func TestAVerifyFollowsTheDecodeBackend(t *testing.T) {
	const verifyFI, verifyTri = "linear_attn_verify_backend: flashinfer, ", "linear_attn_verify_backend: triton, "
	at := func(build, chain, settings string, width int) float64 {
		return us(t, false, build, bf16State+chain+settings, rowsBatch(8, width, 2000))
	}
	triton, follows := at("v0.5.19", chain4, "", 4), at("v0.5.19", chain4, decodeFI, 4)
	if near(triton, follows) || !near(follows, at("v0.5.19", chain4, verifyFI, 4)) || !near(triton, at("v0.5.19", chain4, decodeFI+verifyTri, 4)) {
		t.Errorf("a verify: %.1f us on Triton, %.1f with FlashInfer's decode, %.1f with its verify, %.1f with Triton's verify set",
			triton, follows, at("v0.5.19", chain4, verifyFI, 4), at("v0.5.19", chain4, decodeFI+verifyTri, 4))
	}
	if a, b := at("v0.5.12", chain4, decodeFI, 4), at("v0.5.12", chain4, "", 4); !near(a, b) {
		t.Errorf("v0.5.12: a verify takes %.1f us with FlashInfer's decode and %.1f without", a, b)
	}
	if a, b := at("v0.5.13", chain4, decodeFI, 4), at("v0.5.13", chain4, "", 4); near(a, b) {
		t.Errorf("v0.5.13: a verify takes %.1f us with and without FlashInfer's decode", a)
	}
	if two := at("v0.5.19", chain2, decodeFI, 2); two >= follows {
		t.Errorf("a verify of 2 tokens a request takes %.1f us, of 4 %.1f", two, follows)
	}
}

// GIVEN linear-attention backends whose kernels no lowering holds, or a model with no delta net
// WHEN the pool is opened THEN it is refused, naming the flag.
func TestALinearAttentionBackendWithNoLoweringIsRefused(t *testing.T) {
	for _, c := range []struct {
		hopper         bool
		settings, want string
	}{
		{false, "linear_attn_prefill_backend: cutedsl, ", "linear_attn_prefill_backend=cutedsl"},
		{false, decodeFI + "mamba_ssm_dtype: float32, ", "decode backend of flashinfer on an fp32 state"},
		{true, decodeFI + "mamba_ssm_dtype: bfloat16, ", "decode backend of flashinfer on a bf16 state on compute capability 9"},
	} {
		if _, err := deltaNet(t, c.hopper, "", c.settings); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("hopper %t, %s: %v, want a refusal with %q", c.hopper, c.settings, err, c.want)
		}
	}
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, "glm-5-fp8-h200-tp8-sglang.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"decode", "prefill", "verify"} {
		flag := "engine: {linear_attn_" + f + "_backend: flashinfer, trust"
		if _, err := sglangLayeredOfDoc(strings.Replace(string(b), "engine: {trust", flag, 1)); err == nil || !strings.Contains(err.Error(), "linear_attn_"+f+"_backend=flashinfer outside") {
			t.Errorf("GLM-5, which has no delta net, with %s on FlashInfer: %v, want a refusal", f, err)
		}
	}
}

// GIVEN Qwen3.5 on eight H100, whose delta nets keep an fp32 state WHEN its decodes and verifies run FlashInfer's kernels
// THEN they take another time than on Triton's, more requests and wider verifies cost more, and a verify on Triton's costs as
// without the decode's flag.
func TestHopperRunsFlashInfersDeltaRuleOnAnFP32State(t *testing.T) {
	const verifyTri = "linear_attn_verify_backend: triton, "
	at := func(settings string, b kernel.Batch) float64 { return us(t, true, "", settings, b) }
	last := 0.0
	for _, n := range []int{1, 8, 64} {
		fi, tri := at(decodeFI, rowsBatch(n, 1, 2000)), at("", rowsBatch(n, 1, 2000))
		if near(fi, tri) || fi <= last {
			t.Errorf("%d requests: %.1f us on FlashInfer, %.1f on Triton; fewer took %.1f", n, fi, tri, last)
		}
		last = fi
	}
	two, four := at(chain2+decodeFI, rowsBatch(8, 2, 2000)), at(chain4+decodeFI, rowsBatch(8, 4, 2000))
	if tri := at(chain4, rowsBatch(8, 4, 2000)); four <= two || near(four, tri) || !near(tri, at(chain4+decodeFI+verifyTri, rowsBatch(8, 4, 2000))) {
		t.Errorf("a verify of 2 tokens takes %.1f us, of 4 %.1f, and %.1f on Triton", two, four, tri)
	}
}

// GIVEN Qwen3.5 with its drafter, whose attention runs on FlashInfer on H100 and on TRT-LLM's kernels on B200
// WHEN verifies are priced
// THEN the host's work shows in the step on H100, where the scheduler reads the verify's lengths on the host, and grows with
// the requests it walks over; and B200's step hides the work of more requests: of what the host's work grows by, next to
// nothing shows (what does is the step's two device streams, which share the SMs).
func TestTheHostWaitsForAVerifyWhoseLengthsItReads(t *testing.T) {
	shown := func(hopper bool, requests int) (beyond, host float64) { // the step's time beyond its device time, and the host's, in microseconds
		k, err := deltaNet(t, hopper, "v0.5.19", chain4)
		if err != nil {
			t.Fatal(err)
		}
		e := k.StepTime(rowsBatch(requests, 4, 2000))
		h := e.PerResource[kernel.ResourceHost]
		return (e.Overlap - (e.NoOverlap - h)).Seconds() * 1e6, h.Seconds() * 1e6
	}
	few, hostFew := shown(true, 1)
	many, hostMany := shown(true, 16)
	if few <= 0 || many-few < (hostMany-hostFew)/10 {
		t.Errorf("H100: a verify shows %.1f us beyond its device time for 1 request, %.1f for 16, of host work of %.1f and %.1f", few, many, hostFew, hostMany)
	}
	few, hostFew = shown(false, 1)
	many, hostMany = shown(false, 16)
	if hostMany <= hostFew || many-few > (hostMany-hostFew)/10 {
		t.Errorf("B200: a verify shows %.1f us beyond its device time for 1 request, %.1f for 16, of host work of %.1f and %.1f", few, many, hostFew, hostMany)
	}
}
