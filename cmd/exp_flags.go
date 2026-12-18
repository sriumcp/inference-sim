package cmd

// EXPERIMENTAL options of `blis run` and `blis replay` (substrate/registry/experiments/invariance):
//
//	--exp-step-ir <file>       price every vLLM step from a step IR (step/IR.md) in place of the
//	                           kernel; recorded in input.resolved (exp.step_ir.*), source the flag
//	--exp-step-ir-init <file>  append each vLLM pricer's init document (the input step/stepir.py
//	                           lowers an IR from) to <file>; prices nothing differently
//	--exp-gaps-file <file>     append completed requests' client chunk gaps to <file> (diagnostic)
//	--exp-host-cpu, --exp-host-key  the serving host a reproduced run ran on, stated in the init
//	                           document (e2e/hardware_map.json); change no price by themselves
//
// Absent, nothing here runs and every byte of output is as before.

import (
	"path/filepath"
	"strconv"

	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"

	coreengine "github.com/inference-sim/inference-sim/engines/vllm/vllmengine"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"

	sim "github.com/inference-sim/inference-sim/sim"
)

var (
	expStepIR, expStepIRInit, expGapsFile string
	expHostCPU, expHostKey                string
	// expStepIRResolved are the input.resolved rows of --exp-step-ir, set when the command starts.
	expStepIRResolved []result.ResolvedInput
)

func registerExpFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&expStepIR, "exp-step-ir", "", "EXPERIMENTAL: price every vLLM step from this step IR file (substrate/registry/experiments/invariance/step/IR.md) instead of the kernel")
	cmd.Flags().StringVar(&expStepIRInit, "exp-step-ir-init", "", "EXPERIMENTAL: append each vLLM pricer's deployment init document (step/stepir.py's input) to this file")
	cmd.Flags().StringVar(&expGapsFile, "exp-gaps-file", "", "EXPERIMENTAL: append every completed request's client chunk gaps to this file, one JSON line per request")
	cmd.Flags().StringVar(&expHostCPU, "exp-host-cpu", "", "EXPERIMENTAL: the serving host CPU stated in the step-IR init document")
	cmd.Flags().StringVar(&expHostKey, "exp-host-key", "", "EXPERIMENTAL: the serving host key stated in the step-IR init document")
}

// expFlagHomes: where each experimental option's effect is recorded, or why it has none.
var expFlagHomes = map[string]string{
	"exp-step-ir":      "input.resolved exp.step_ir.* (file name, sha256, IR version)",
	"exp-step-ir-init": "output path only",
	"exp-gaps-file":    "output path only (a diagnostic file; no Result byte)",
	"exp-host-cpu":     "the IR's init document (generator input); input.resolved exp.host_cpu when set",
	"exp-host-key":     "the IR's init document (generator input); input.resolved exp.host_key when set",
}

func init() {
	for name, home := range expFlagHomes {
		resultFlagsExempt["run"][name] = home
		resultFlagsExempt["replay"][name] = home
		optionsExcluded[name] = home
		flagHomes[name] = flagHome{"", "", flagStays}
	}
}

// expEngineOptions are the experiment options the vLLM engine build receives.
func expEngineOptions() coreengine.Experiment {
	return coreengine.Experiment{StepIR: expStepIR, StepIRInit: expStepIRInit, HostCPU: expHostCPU, HostKey: expHostKey}
}

// applyExpFlags acts on the experimental options when a command starts: the gaps file, and the
// step IR's identity for the Result (an unreadable IR is fatal here, naming the flag).
func applyExpFlags() {
	sim.SetExpGapsFile(expGapsFile)
	expStepIRResolved = nil
	if expStepIR == "" {
		return
	}
	sha, ver, err := coreengine.ExpStepIRIdentity(expStepIR)
	if err != nil {
		logrus.Fatalf("--exp-step-ir %s: %v", expStepIR, err)
	}
	src := result.InputSource{Kind: result.SourceCommandLine, Flag: "exp-step-ir"}
	expStepIRResolved = []result.ResolvedInput{
		{Field: "exp.step_ir.file", Value: filepath.Base(expStepIR), Source: src},
		{Field: "exp.step_ir.sha256", Value: sha, Source: src},
		{Field: "exp.step_ir.version", Value: strconv.Itoa(ver), Source: src},
	}
	for _, h := range []struct{ field, flag, v string }{{"exp.host_cpu", "exp-host-cpu", expHostCPU}, {"exp.host_key", "exp-host-key", expHostKey}} {
		if h.v != "" {
			expStepIRResolved = append(expStepIRResolved, result.ResolvedInput{Field: h.field, Value: h.v,
				Source: result.InputSource{Kind: result.SourceCommandLine, Flag: h.flag}})
		}
	}
}
