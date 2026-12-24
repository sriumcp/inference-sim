package kernelmodel

import (
	"testing"

	motifmoe "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// Round3MarlinIssue restores round 3's Marlin for the checks against its frozen prices: the hand count of
// dequantisation work, before the compiled instruction counts of PREREG4 amendment Q, and that hand count's rows of
// a block-size-8 kernel.
func Round3MarlinIssue(t *testing.T) {
	m, b := motifmoe.MarlinIssue, motifmoe.MarlinBlock8Rows
	motifmoe.MarlinIssue, motifmoe.MarlinBlock8Rows = false, false
	t.Cleanup(func() { motifmoe.MarlinIssue, motifmoe.MarlinBlock8Rows = m, b })
}
