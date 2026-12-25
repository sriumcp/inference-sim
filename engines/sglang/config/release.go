// Original to blis-sglang. EXPERIMENTAL (DESIGN_R4 §2, Layer 6: a run of an older release).

package config

import (
	"fmt"
	"sort"
	"strings"
)

// BuildKey is the engine block's key that names the SGLang release whose layers a pool runs, for a comparison with a run
// of that release. Without it the pool runs the pin. It selects kernels of the layered forward alone: the settings are
// resolved, and the requests scheduled, as the pin does. It is not a ServerArgs field and never reaches their resolution.
const BuildKey = "sglang_build"

// Release is what a named release runs where the pin runs something else. The zero value is the pin.
type Release struct {
	// SplitDeltaNet: Qwen3.5's gated delta net projects query-key-value, z, b and a one by one, with no fused split,
	// and its attention gates the output with a chunk, a sigmoid and a product; the pin projects them in two and fuses
	// the rest (models/qwen3_5.py:252-299, 606-640@v0.5.9; _forward_input_proj@v0.5.10).
	SplitDeltaNet bool
	// NoGemmaFusion: GemmaRMSNorm has no forward_with_allreduce_fusion, so every all-reduce of a model normalized with
	// it stands apart from the norm (layers/layernorm.py:402@v0.5.9, :584@v0.5.10).
	NoGemmaFusion bool
	// SlowMaskedVerify: a speculative verify passes its whole mask to FlashInfer (custom_mask, model_runner's EAGLE verify),
	// whose kernel for it reads one mask byte a score; FlashInfer 0.6.16 (SGLang v0.5.18) rewrote that kernel.
	SlowMaskedVerify bool
}

var releases = map[string]Release{
	"v0.5.9":  {SplitDeltaNet: true, NoGemmaFusion: true, SlowMaskedVerify: true},
	"v0.5.10": {SlowMaskedVerify: true},
	"v0.5.11": {SlowMaskedVerify: true},
	"v0.5.12": {SlowMaskedVerify: true},
	"v0.5.13": {SlowMaskedVerify: true},
	"v0.5.14": {SlowMaskedVerify: true},
	"v0.5.15": {SlowMaskedVerify: true},
	"v0.5.16": {SlowMaskedVerify: true},
	"v0.5.17": {SlowMaskedVerify: true},
}

// ReleaseOf is the named release's differences.
func ReleaseOf(name string) (Release, error) {
	if name == "" {
		return Release{}, nil
	}
	r, ok := releases[name]
	if !ok {
		known := make([]string, 0, len(releases))
		for k := range releases {
			known = append(known, k)
		}
		sort.Strings(known)
		return r, fmt.Errorf("%s %q is not a release this build models beside its pin; known: %s (unset runs the pin)", BuildKey, name, strings.Join(known, ", "))
	}
	return r, nil
}
