// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/e2e): step pricing
// from a step IR (Experiment.StepIR, `--exp-step-ir`). Not a supported surface.

package vllmengine

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllm"
	"github.com/inference-sim/inference-sim/engines/vllm/vllmengine/expstep"
)

// expInitDoc is a deployment's init document: the input step/stepir.py lowers an IR from, and the
// identity an IR is checked against (expstep.Model.CheckInit).
type expInitDoc struct {
	Model    string         `json:"model"`
	TP       int            `json:"tp"`
	Version  string         `json:"version"`
	Settings map[string]any `json:"settings"`
}

// Experiment are the experiment-only step-pricing options a host passes (cmd: --exp-step-ir,
// --exp-step-ir-init). The zero value changes nothing.
type Experiment struct {
	// StepIR names a step IR file (substrate/registry/experiments/invariance/step/IR.md): every step
	// of every pricer is priced from it, in place of the kernel. Memory, KV and every transfer stay
	// the kernel's. The IR must have been lowered for this deployment (expstep.Model.CheckInit).
	StepIR string
	// StepIRInit names a file each pricer appends its deployment's init document to, one JSON line
	// {"init": {"model", "tp", "version", "settings"}}: the input step/stepir.py lowers an IR from.
	// Pricing is unchanged.
	StepIRInit string
	// HostCPU and HostKey, when set, are stated in the init document as settings.host_cpu and
	// settings.host_key (the serving host a reproduced run ran on; e2e/hardware_map.json).
	HostCPU, HostKey string
}

var expIRs struct {
	mu    sync.Mutex
	byKey map[string]*expstep.Model
	initW sync.Mutex
}

// ExpStepIRIdentity reads a step IR's identity for a Result: its sha256 and format version.
func ExpStepIRIdentity(path string) (sha256 string, version int, err error) {
	m, err := loadExpIR(path)
	if err != nil {
		return "", 0, err
	}
	return m.SHA256(), expstep.Version, nil
}

func loadExpIR(path string) (*expstep.Model, error) {
	expIRs.mu.Lock()
	defer expIRs.mu.Unlock()
	if m, ok := expIRs.byKey[path]; ok {
		return m, nil
	}
	m, err := expstep.Load(path)
	if err != nil {
		return nil, err
	}
	if expIRs.byKey == nil {
		expIRs.byKey = map[string]*expstep.Model{}
	}
	expIRs.byKey[path] = m
	return m, nil
}

// expInit is the init document of the pool's deployment: the model, TP, release and the engine
// block plus the deployment facts a step model reads.
func expInit(k kernelPricer, p pool, version string, exp Experiment, what string) (expInitDoc, error) {
	d := k.m.Deployment()
	if d.DP > 1 || p.pp > 1 {
		return expInitDoc{}, fmt.Errorf("vllmengine: %s prices single-rank steps only (dp=%d, pp=%d)", what, d.DP, p.pp)
	}
	settings := map[string]any{}
	if p.engine.Kind != 0 {
		if err := p.engine.Decode(&settings); err != nil {
			return expInitDoc{}, fmt.Errorf("vllmengine: %s: engine block: %w", what, err)
		}
	}
	settings["hardware"] = d.Hardware
	settings["quantization"] = d.Quantization
	settings["cache_dtype"] = d.CacheDType
	settings["moe"] = d.MoE
	settings["experts"] = d.Experts
	settings["experts_per_tok"] = d.ExpertsPerTok
	// The serving host the run being reproduced ran on, when the harness states it (e2e/run_e2e.py
	// from e2e/hardware_map.json): a step model whose host-side cost depends on the CPU reads it.
	if exp.HostCPU != "" {
		settings["host_cpu"] = exp.HostCPU
	}
	if exp.HostKey != "" {
		settings["host_key"] = exp.HostKey
	}
	return expInitDoc{Model: d.Model, TP: d.TP, Version: version, Settings: settings}, nil
}

// withExpStepCost returns pr unchanged when no experiment is set; otherwise the kernel pricer with
// its step time taken from the step IR (exp.StepIR), after appending the init document to
// exp.StepIRInit when set.
func withExpStepCost(pr vllm.Pricer, p pool, version string, exp Experiment) (vllm.Pricer, error) {
	if exp.StepIR == "" && exp.StepIRInit == "" {
		return pr, nil
	}
	k, ok := pr.(kernelPricer)
	if !ok {
		return nil, fmt.Errorf("vllmengine: experimental step pricing: pricer is %T, not the kernel pricer", pr)
	}
	init, err := expInit(k, p, version, exp, "--exp-step-ir")
	if err != nil {
		return nil, err
	}
	if exp.StepIRInit != "" {
		if err := appendInit(exp.StepIRInit, init); err != nil {
			return nil, err
		}
	}
	if exp.StepIR == "" {
		return pr, nil
	}
	m, err := loadExpIR(exp.StepIR)
	if err != nil {
		return nil, fmt.Errorf("--exp-step-ir %s: %w", exp.StepIR, err)
	}
	if err := m.CheckInit(init); err != nil {
		return nil, fmt.Errorf("--exp-step-ir: %w", err)
	}
	k.ir = m.Clone()
	return k, nil
}

func appendInit(path string, init expInitDoc) error {
	b, err := json.Marshal(map[string]any{"init": init})
	if err != nil {
		return err
	}
	expIRs.initW.Lock()
	defer expIRs.initW.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("vllmengine: --exp-step-ir-init: %w", err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("vllmengine: --exp-step-ir-init: %w", err)
	}
	return f.Close()
}
