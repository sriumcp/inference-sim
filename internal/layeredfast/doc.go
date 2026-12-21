// Package layeredfast holds the layered pricing core's fast-by-construction laws (DESIGN_R4 §2.9)
// on every family the vLLM engine lowers onto it; it has tests only. The laws on the core itself
// are substrate/kernel/layered/fast_test.go; these need the engine's lowering, which the
// substrate's tests may not import.
package layeredfast
