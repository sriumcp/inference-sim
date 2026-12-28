package config

import "testing"

// GIVEN a latent-attention server that states no size for its prefill graphs
// WHEN it is resolved as a release up to v0.5.22, as a later one, and as the pin
// THEN the graphs capture 2,048 tokens and then 8,192, never more than the chunk, and a stated size stands
func TestLatentPrefillGraphsFollowTheRelease(t *testing.T) {
	for _, c := range []struct {
		release string
		more    map[string]any
		want    int
	}{
		{"v0.5.12", map[string]any{"chunked_prefill_size": 32768}, 2048},
		{"v0.5.22", map[string]any{"chunked_prefill_size": 32768}, 2048},
		{"v0.5.22", map[string]any{"chunked_prefill_size": 1024}, 1024},
		{"v0.5.22", map[string]any{"chunked_prefill_size": 32768, "cuda_graph_max_bs_prefill": 512}, 512},
		{"v0.5.23", map[string]any{"chunked_prefill_size": 32768}, 8192},
		{"", map[string]any{"chunked_prefill_size": 32768}, 8192},
	} {
		in := caseInput(t, "dsv3-h200-tp8-fa3-explicit", c.more, func(*Chip, *ModelFacts) {})
		rel, err := ReleaseOf(c.release)
		if err != nil {
			t.Fatal(err)
		}
		in.Release = &rel
		if got := *resolveOK(t, in).Args.CudaGraphConfig.Prefill.MaxBs; got != c.want {
			t.Errorf("%q with %v captures %d tokens, want %d", c.release, c.more, got, c.want)
		}
	}
}

// GIVEN a server that does not say whether its prefills are captured
// WHEN it is resolved as v0.5.9, as v0.5.10 with and without a drafter, as the last release whose graphs hold no
// hidden states and the first whose do, and as the pin
// THEN only the releases that capture that prefill by default do, and a stated backend always stands
func TestPrefillGraphsAreOffByDefaultInEarlyReleases(t *testing.T) {
	draft := map[string]any{"speculative_algorithm": "EAGLE", "speculative_num_steps": 2, "speculative_eagle_topk": 1, "speculative_num_draft_tokens": 3}
	stated := map[string]any{"cuda_graph_backend_prefill": "breakable"}
	for _, c := range []struct {
		release string
		more    map[string]any
		want    bool
	}{
		{"v0.5.5", nil, false}, {"v0.5.9", nil, false}, {"v0.5.9", stated, true},
		{"v0.5.10", nil, true}, {"v0.5.10", draft, false}, {"v0.5.12", nil, true}, {"", nil, true},
		{"v0.5.12", draft, false}, {"v0.5.14", draft, false}, {"v0.5.15", draft, true}, {"", draft, true},
	} {
		in := caseInput(t, "dsv3-h200-tp8-fa3-explicit", c.more, func(*Chip, *ModelFacts) {})
		rel, err := ReleaseOf(c.release)
		if err != nil {
			t.Fatal(err)
		}
		in.Release = &rel
		if got := resolveOK(t, in).Args.CudaGraphConfig.Prefill.Backend != backendDisabled; got != c.want {
			t.Errorf("%q with %v captures prefills: %v, want %v", c.release, c.more, got, c.want)
		}
	}
}
