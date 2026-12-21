package kernelmodel

import (
	"testing"

	vmoe "github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	motifmoe "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// round3Attributions sets, for one test, what round 3 priced: Marlin's round-3 schedule (A9b off)
// and the Humming row as Marlin (round 3's stand-in). A round-3 parity test states round 3's
// pricing; the defaults since DECODE_GAP §12 are the kernels' own schedules.
func round3Attributions(t *testing.T) {
	t.Helper()
	s, m := motifmoe.MarlinStripes, vmoe.HummingAsMarlin
	motifmoe.MarlinStripes, vmoe.HummingAsMarlin = false, true
	t.Cleanup(func() { motifmoe.MarlinStripes, vmoe.HummingAsMarlin = s, m })
}
