// Original to blis-vllm.

// Package refpath holds the switch that runs the engine's reference path: the per-step form each
// performance lever replaced (fresh buffers each step), kept so a differential test can run the
// reference and the optimized form side by side on the same workload and compare every step.
// Production code never sets it.
package refpath

// On selects the reference path. Tests only; a test that sets it restores it.
var On bool
