// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/e2e): an
// external step-cost hook, off unless BLIS_EXP_STEPCOST_CMD is set. Not a supported surface.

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

// withExpStepCost returns pr unchanged when ExpStepCostEnv is unset; otherwise the kernel pricer
// with its step time taken from the hook command, which it starts now.
func withExpStepCost(pr vllm.Pricer, p pool, version string) (vllm.Pricer, error) {
	cmd := os.Getenv(ExpStepCostEnv)
	if cmd == "" {
		return pr, nil
	}
	k, ok := pr.(kernelPricer)
	if !ok {
		return nil, fmt.Errorf("vllmengine: %s: pricer is %T, not the kernel pricer", ExpStepCostEnv, pr)
	}
	d := k.m.Deployment()
	if d.DP > 1 || p.pp > 1 {
		return nil, fmt.Errorf("vllmengine: %s prices single-rank steps only (dp=%d, pp=%d)", ExpStepCostEnv, d.DP, p.pp)
	}
	settings := map[string]any{}
	if p.engine.Kind != 0 {
		if err := p.engine.Decode(&settings); err != nil {
			return nil, fmt.Errorf("vllmengine: %s: engine block: %w", ExpStepCostEnv, err)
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
	for env, key := range map[string]string{ExpStepCostEnv + "_HOST_CPU": "host_cpu", ExpStepCostEnv + "_HOST_KEY": "host_key"} {
		if v := os.Getenv(env); v != "" {
			settings[key] = v
		}
	}
	h, err := startStepHook(cmd, stepHookInit{Model: d.Model, TP: d.TP, Version: version, Settings: settings})
	if err != nil {
		return nil, err
	}
	k.hook = h
	return k, nil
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
