// Original to blis-vllm.

package kernelmodel

import (
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/engines/vllm/core/lowering"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// ReleaseLaunch and ReleaseSetting are the engine's own (engineconfig).
type (
	ReleaseLaunch  = engineconfig.ReleaseLaunch
	ReleaseSetting = engineconfig.ReleaseSetting
)

// ReleaseSettings are the settings that make the pin run as vLLM v0.<minor> does for a model on a GPU, and whether the
// model's layers were read release by release.
func ReleaseSettings(minor int, g *model.Graph, chip *hardware.Chip, launch ReleaseLaunch) (settings []ReleaseSetting, read bool) {
	use := lowering.ReleaseUse(g, chip, launch)
	return engineconfig.Release{Minor: minor}.Settings(use), engineconfig.ReadsLayers(use.Architecture)
}

// ReleaseEngineBlock is the block a pool runs where its vllm_build names an older release: the stated settings, and beside
// them the release's layers and defaults (engineconfig.Release.Settings) that the block does not state. notes say what was
// taken from the release, and what of it this build does not know. Any other block comes back as given, with no notes.
func ReleaseEngineBlock(pool deployment.Pool, g *model.Graph, chip *hardware.Chip) (block deployment.EngineBlock, notes []string, err error) {
	e, err := decodeEngine(pool)
	if err != nil {
		return pool.Engine, nil, err
	}
	release, named, err := engineconfig.ReleaseOf(e.VLLMBuild)
	if err != nil || !named {
		return pool.Engine, nil, err
	}
	launch := ReleaseLaunch{Marlin: e.Env["VLLM_MXFP4_USE_MARLIN"] == "1", MaxNumSeqs: e.MaxNumSeqs,
		MaxNumBatchedTokens: e.MaxNumBatchedTokens, ExpertParallel: pool.Parallel.EnableExpertParallel}
	if e.Speculative != nil {
		launch.DraftTokens = e.Speculative.NumSpecTokens
	}
	settings, read := ReleaseSettings(release.Minor, g, chip, launch)
	stated := engineconfig.ResolveAliases(pool.Engine.Node())
	out := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	has := map[string]bool{}
	for i := 0; i+1 < len(stated.Content); i += 2 {
		if k := stated.Content[i]; k.Value != "vllm_build" {
			has[k.Value] = true
			out.Content = append(out.Content, k, stated.Content[i+1])
		}
	}
	// The recorded sizes state the largest one too.
	has["max_cudagraph_capture_size"] = has["max_cudagraph_capture_size"] || has["cudagraph_capture_sizes"]
	for _, s := range settings {
		if has[s.Key] {
			continue
		}
		var v yaml.Node
		if err := v.Encode(s.Value); err != nil {
			return pool.Engine, nil, err
		}
		out.Content = append(out.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s.Key}, &v)
		notes = append(notes, fmt.Sprintf("%s = %v: vLLM %s's (%s)", s.Key, s.Value, e.VLLMBuild, s.Source))
	}
	notes = append(notes, fmt.Sprintf("renderer_num_workers = %d: vLLM %s's default, where the command line states none", engineconfig.ReleaseRendererWorkers, e.VLLMBuild))
	if !read {
		notes = append(notes, fmt.Sprintf("vllm_build = %s: %s's layers were not read at that release, so they run as the pin's; only the defaults above are the release's",
			e.VLLMBuild, g.Global.Architecture))
	}
	return deployment.NewEngineBlock(out), notes, nil
}

// ReleaseBlock is the engine block the pool runs where its vllm_build names an older release, nil where it names none.
func (m *Model) ReleaseBlock() *yaml.Node { return m.releaseBlock }

// ReleaseRendererWorkers is the renderer_num_workers an older release the pool names runs unstated, 0 where it names none
// and the pin's default holds.
func (m *Model) ReleaseRendererWorkers() int {
	if m.releaseBlock == nil {
		return 0
	}
	return engineconfig.ReleaseRendererWorkers
}
