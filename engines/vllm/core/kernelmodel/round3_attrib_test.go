package kernelmodel

import (
	"testing"

	vmoe "github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	motifmoe "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// round3Attributions sets, for one test, what round 3 priced: Marlin's round-3 schedule (A9b off)
// and the Humming row as Marlin (round 3's stand-in). A round-3 parity test states round 3's
// pricing; the defaults since DECODE_GAP §12 are the kernels' own schedules.
func round3Attributions(t *testing.T) {
	t.Helper()
	round3Cublas(t)
	s, m := motifmoe.MarlinStripes, vmoe.HummingAsMarlin
	motifmoe.MarlinStripes, vmoe.HummingAsMarlin = false, true
	t.Cleanup(func() { motifmoe.MarlinStripes, vmoe.HummingAsMarlin = s, m })
}

// round3Window turns on round 3's block-aligned FA3 window walk for a parity test (the default walks
// the window from the exact token, motifs.TokenWindow; the FA3 rule's own parity test restates
// round 3's windowed launches at the source's walk instead).
func round3Window(t *testing.T) {
	t.Helper()
	s := motifs.TokenWindow
	motifs.TokenWindow = false
	t.Cleanup(func() { motifs.TokenWindow = s })
}

// round3Cublas sets, for one test, round 3's cuBLAS rule at every M (the argmin over its generic
// space): the default since DECODE_GAP §16 is cuBLAS's recorded nvjet heuristic at small M.
//
// It also sets round 3's Marlin form and θ (PREREG3 amendment M): the lockstep serial path off and
// the θ of record h200-r11a (eps_mma2 0.383) through BLIS_REGISTRY, which DefaultRepos reads.
func round3Cublas(t *testing.T) {
	t.Helper()
	s, l, m := cublas.NvjetSmallM, motifmoe.MarlinLockstep, motifmoe.TritonMeasured
	cublas.NvjetSmallM, motifmoe.MarlinLockstep, motifmoe.TritonMeasured = false, false, false
	t.Cleanup(func() { cublas.NvjetSmallM, motifmoe.MarlinLockstep, motifmoe.TritonMeasured = s, l, m })
	t.Setenv(registryEnv, layeredtest.Round3Registry(t))
	t.Setenv(catalogEnv, layeredtest.UniformCatalog(t))
}
