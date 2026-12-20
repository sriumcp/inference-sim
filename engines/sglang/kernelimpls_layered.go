// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.5.2).

package blissglang

import (
	_ "embed"
	"fmt"
	"sync"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/kernelimpls"
)

// KernelImplsLayeredJSON is the per-launch kernel_impls table the layered pricing core reads for
// SGLang c4af57ff: every primitive the release launches, by row (kernels/gen_kernel_impls.py writes
// it from kernels/coverage.json).
//
//go:embed kernel_impls_layered.json
var KernelImplsLayeredJSON []byte

var layeredImpls = sync.OnceValues(func() (*kernelimpls.Table, error) {
	return kernelimpls.Parse("kernel_impls_layered.json", KernelImplsLayeredJSON)
})

// LayeredImplementation is the layered table's row of library and variant for primitive on arch,
// with its full identity: the row a layered-core launch resolves to. A launch with no row is
// refused (DESIGN_R4 §2.5.2: every launch resolves to a kernel row).
func LayeredImplementation(primitive, library, variant, arch string) (plan.KernelImpl, error) {
	t, err := layeredImpls()
	if err != nil {
		return plan.KernelImpl{}, err
	}
	for _, r := range t.Implementations {
		if r.Primitive == primitive && r.Library == library && r.Variant == variant && r.TargetArch == arch {
			return plan.KernelImpl{Library: r.Library, Version: r.LibraryVersion, Variant: r.Variant, Arch: r.TargetArch,
				CodeHash: r.CodeHash, Toolkit: r.Toolkit}, nil
		}
	}
	return plan.KernelImpl{}, fmt.Errorf("SGLang %s: kernel_impls_layered.json has no %s row %s %s on %s",
		Upstream.Commit, primitive, library, variant, arch)
}
