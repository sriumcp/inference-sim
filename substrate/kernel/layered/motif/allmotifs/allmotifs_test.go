// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

// Package allmotifs_test loads every motif package together. Kernel ids are assigned by hand in
// each package and motifs.Register panics on a repeat, so two branches that pick the same id
// compile and pass their own package tests but make every blis run panic at init. Loading all
// of them here turns that into a test failure.
package allmotifs_test

import (
	"testing"

	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gdn"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mamba2"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/norm"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/sampling"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
)

// TestEveryMotifPackageLoadsTogether passes iff no two motif packages register the same kernel id.
func TestEveryMotifPackageLoadsTogether(t *testing.T) {}
