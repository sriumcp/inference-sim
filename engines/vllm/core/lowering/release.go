// Original to blis-vllm.

package lowering

import (
	"strconv"
	"strings"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// ReleaseUse is what a release's differences read of a model and a GPU; launch is the launch's part.
func ReleaseUse(g *model.Graph, chip *hardware.Chip, launch engineconfig.ReleaseLaunch) engineconfig.ReleaseUse {
	family, _, _ := strings.Cut(chip.ComputeCapability, ".")
	capability, _ := strconv.Atoi(family) // a GPU with no such family is neither Hopper nor Blackwell
	return engineconfig.ReleaseUse{Architecture: g.Global.Architecture, Experts: routedExpertFormat(g), Capability: capability, ReleaseLaunch: launch}
}
