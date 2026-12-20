// Original to blis-vllm.

package lowering

import (
	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	capture "github.com/inference-sim/inference-sim/engines/vllm/core/lower"
	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// compileMode resolves compilation_config.mode and whether breakable CUDA graphs run, as VllmConfig
// does at 3b3ffc97 (inference-sim/inference-sim#2617):
//   - _maybe_enable_breakable_cudagraph (vllm/config/vllm.py:936-960): a stated
//     VLLM_USE_BREAKABLE_CUDAGRAPH decides (envs.py parses it as an int flag); unstated, the
//     architecture's default on CUDA (default_breakable_cudagraph_architectures, :146-182, lower.Breakable).
//     Breakable graphs set the mode to NONE whatever was stated (:959);
//   - otherwise a stated mode stands (validate_mode_before, compilation.py:1052-1068), and an unstated one is
//     VLLM_COMPILE at the default optimization level O2 (vllm.py:2010-2014).
//
// The lowering prices the kernels the forward launches; the torch.compile fusions a mode other than
// VLLM_COMPILE gives up are not priced (fields.json compilation_config.mode, estimation.approximates).
func compileMode(eng vllmsettings.Settings, arch string) (mode string, breakable bool, why string) {
	switch v := eng.BreakableCUDAGraph; {
	case v != "":
		breakable = v != "0"
		why = "VLLM_USE_BREAKABLE_CUDAGRAPH=" + v + " is stated (vllm/config/vllm.py:937-938@3b3ffc97)"
	case capture.Breakable(arch):
		breakable = true
		why = arch + " runs breakable CUDA graphs by default on CUDA (vllm/config/vllm.py:99-143, 939-944@3b3ffc97)"
	default:
		why = arch + " does not run breakable CUDA graphs by default (vllm/config/vllm.py:99-143@3b3ffc97)"
	}
	if breakable {
		return "NONE", true, why + ", which sets the mode NONE (vllm/config/vllm.py:957-959@3b3ffc97)"
	}
	if m, _ := engineconfig.CompilationModeName(eng.CompilationMode); m != "" {
		return m, false, why + "; the mode is stated"
	}
	return "VLLM_COMPILE", false, why + "; the mode is unstated, so VLLM_COMPILE at the default level O2 (vllm/config/vllm.py:2010-2014@3b3ffc97)"
}

// withoutPiecewise is CUDAGraphMode.without_piecewise (vllm/config/compilation.py:190-195@3b3ffc97).
func withoutPiecewise(m string) string {
	switch m {
	case "PIECEWISE":
		return "NONE"
	case "FULL_AND_PIECEWISE":
		return "FULL_DECODE_ONLY"
	}
	return m
}
