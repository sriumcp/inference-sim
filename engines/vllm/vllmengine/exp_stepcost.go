// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/e2e): step pricing
// from a step IR (Experiment.StepIR, `--exp-step-ir`) or an external step-cost hook (off unless
// BLIS_EXP_STEPCOST_CMD is set). Not a supported surface.

package vllmengine

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"sync"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllm"
	"github.com/inference-sim/inference-sim/engines/vllm/vllmengine/expstep"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// ExpStepCostEnv names the command that prices steps in place of the kernel. Unset (or empty),
// nothing in this file runs and every pricing path is the kernel's, byte for byte.
//
// When set, each pricer (one per engine instance) starts the command once through "sh -c", writes
// one init line {"init": {"model", "tp", "version", "settings"}} and then, for every step it
// prices, one line {"batch": [[new_tokens, context_tokens], ...]} -- new_tokens is the tokens the
// step runs for the request (Scheduled), context_tokens the tokens already in its KV before the
// step (Computed) -- and reads one line {"t": seconds}, the step's duration. Memory, KV and every
// transfer stay the kernel's. BLIS_EXP_STEPCOST_CMD_HOST_CPU and _HOST_KEY, when set, are passed
// through as settings.host_cpu and settings.host_key.
const ExpStepCostEnv = "BLIS_EXP_STEPCOST_CMD"

// stepHook is one running step-cost process.
type stepHook struct {
	mu  sync.Mutex
	cmd string
	in  io.WriteCloser
	out *bufio.Reader
}

type stepHookInit struct {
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
func expInit(k kernelPricer, p pool, version string, exp Experiment, what string) (stepHookInit, error) {
	d := k.m.Deployment()
	if d.DP > 1 || p.pp > 1 {
		return stepHookInit{}, fmt.Errorf("vllmengine: %s prices single-rank steps only (dp=%d, pp=%d)", what, d.DP, p.pp)
	}
	settings := map[string]any{}
	if p.engine.Kind != 0 {
		if err := p.engine.Decode(&settings); err != nil {
			return stepHookInit{}, fmt.Errorf("vllmengine: %s: engine block: %w", what, err)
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
	for env, key := range map[string]string{ExpStepCostEnv + "_HOST_CPU": "host_cpu", ExpStepCostEnv + "_HOST_KEY": "host_key"} {
		if v := os.Getenv(env); v != "" {
			settings[key] = v
		}
	}
	return stepHookInit{Model: d.Model, TP: d.TP, Version: version, Settings: settings}, nil
}

// withExpStepCost returns pr unchanged when no experiment is set; otherwise the kernel pricer with
// its step time taken from the step IR (exp.StepIR) or the hook command (ExpStepCostEnv).
func withExpStepCost(pr vllm.Pricer, p pool, version string, exp Experiment) (vllm.Pricer, error) {
	cmd := os.Getenv(ExpStepCostEnv)
	if cmd == "" && exp.StepIR == "" && exp.StepIRInit == "" {
		return pr, nil
	}
	k, ok := pr.(kernelPricer)
	if !ok {
		return nil, fmt.Errorf("vllmengine: experimental step pricing: pricer is %T, not the kernel pricer", pr)
	}
	what := "--exp-step-ir"
	if exp.StepIR == "" && exp.StepIRInit == "" {
		what = ExpStepCostEnv
	}
	init, err := expInit(k, p, version, exp, what)
	if err != nil {
		return nil, err
	}
	if exp.StepIRInit != "" {
		if err := appendInit(exp.StepIRInit, init); err != nil {
			return nil, err
		}
	}
	if exp.StepIR != "" {
		if cmd != "" {
			return nil, fmt.Errorf("vllmengine: --exp-step-ir and %s are both set", ExpStepCostEnv)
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
	if cmd == "" {
		return pr, nil
	}
	h, err := startStepHook(cmd, init)
	if err != nil {
		return nil, err
	}
	k.hook = h
	return k, nil
}

func appendInit(path string, init stepHookInit) error {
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

func startStepHook(command string, init stepHookInit) (*stepHook, error) {
	c := exec.Command("sh", "-c", command)
	c.Stderr = os.Stderr
	in, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("vllmengine: %s: start %q: %w", ExpStepCostEnv, command, err)
	}
	h := &stepHook{cmd: command, in: in, out: bufio.NewReaderSize(out, 1<<16)}
	if err := h.writeLine(map[string]any{"init": init}); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *stepHook) writeLine(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := h.in.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("vllmengine: %s: write to %q: %w", ExpStepCostEnv, h.cmd, err)
	}
	return nil
}

// stepTime asks the hook for the batch's duration, in microseconds, at least one. A hook that
// fails or answers malformed panics: an experiment must not run on a silent fallback.
func (h *stepHook) stepTime(b engine.Batch) engine.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	rows := make([][2]int, len(b.Reqs))
	for i, r := range b.Reqs {
		rows[i] = [2]int{r.Tokens, r.Computed}
	}
	if err := h.writeLine(map[string]any{"batch": rows}); err != nil {
		panic(err)
	}
	line, err := h.out.ReadBytes('\n')
	if err != nil {
		panic(fmt.Errorf("vllmengine: %s: read from %q: %w", ExpStepCostEnv, h.cmd, err))
	}
	var resp struct {
		T *float64 `json:"t"`
	}
	if err := json.Unmarshal(line, &resp); err != nil || resp.T == nil || math.IsNaN(*resp.T) || *resp.T < 0 {
		panic(fmt.Errorf("vllmengine: %s: bad reply %q from %q", ExpStepCostEnv, line, h.cmd))
	}
	return max(engine.Duration(math.Round(*resp.T*1e6)), 1)
}
