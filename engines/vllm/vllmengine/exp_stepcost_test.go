// Original to blis-vllm. EXPERIMENTAL: tests the BLIS_EXP_STEPCOST_CMD hook (exp_stepcost.go).

package vllmengine

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

func driveExpScenario(t *testing.T, name string) enginetest.Trace {
	t.Helper()
	spec := engine.Spec{Kind: "vllm", UpstreamVersion: "0.35.0+3b3ffc977c2a", Config: poolEngine(t, name),
		Roots: roots(t, name), Pool: 0}
	tr, err := enginetest.Drive(func() (engine.Engine, error) { return engine.New(spec) },
		[]enginetest.Arrival{{At: 0, Req: req("a", 512, 16)}, {At: 5000, Req: req("b", 1024, 8)}}, enginetest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Finished) != 2 {
		t.Fatalf("finished %d of 2 requests", len(tr.Finished))
	}
	return tr
}

// Unset, the hook does nothing: the pricer is the kernel's own value, and every step of a driven
// engine lasts exactly the kernel's price of its batch. Set, a fake command that answers a
// constant prices every step at that constant, receives one init line naming the model and TP, and
// one batch line per priced step whose rows are each request's (Tokens, Computed).
func TestExpStepCostHook(t *testing.T) {
	Register()
	const name = "d071-032.yaml" // minimax-m2.5, b200, tp2
	t.Setenv(ExpStepCostEnv, "")
	kernel := pricerOf(openPool(t, name))
	if got, err := withExpStepCost(kernel, openPool(t, name), "v", Experiment{}); err != nil || !reflect.DeepEqual(got, kernel) {
		t.Fatalf("unset: withExpStepCost changed the pricer (%v)", err)
	}
	base := driveExpScenario(t, name)
	for i, st := range base.Steps {
		if want := max(kernel.StepTime(st.Batch), 1); st.End-st.Start != want {
			t.Errorf("unset: step %d lasted %d us, the kernel prices %d", i, st.End-st.Start, want)
		}
	}
	if base.Steps[0].End-base.Steps[0].Start == 12300 {
		t.Fatal("kernel price coincides with the fake's constant; pick another constant")
	}

	dir := t.TempDir()
	log := filepath.Join(dir, "in.jsonl")
	script := filepath.Join(dir, "fake.sh")
	body := "#!/bin/sh\nwhile IFS= read -r line; do\n  printf '%s\\n' \"$line\" >> '" + log + "'\n" +
		"  case \"$line\" in '{\"batch\"'*) echo '{\"t\": 0.0123}';; esac\ndone\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ExpStepCostEnv, script)
	t.Setenv(ExpStepCostEnv+"_HOST_CPU", "test-cpu")
	hooked := driveExpScenario(t, name)
	for i, st := range hooked.Steps {
		if d := st.End - st.Start; d != 12300 {
			t.Errorf("hook: step %d lasted %d us, the fake answers 12300", i, d)
		}
	}
	f, err := os.Open(log)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var inits, batches int
	var firstBatch [][2]int
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		var m struct {
			Init  *stepHookInit `json:"init"`
			Batch [][2]int      `json:"batch"`
		}
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		switch {
		case m.Init != nil:
			inits++
			if m.Init.Settings["host_cpu"] != "test-cpu" {
				t.Errorf("init settings.host_cpu = %v, want the stated test-cpu", m.Init.Settings["host_cpu"])
			}
			if m.Init.Model == "" || m.Init.TP != 2 || m.Init.Version == "" || len(m.Init.Settings) == 0 {
				t.Errorf("init line %+v: want model, tp 2, version and settings", *m.Init)
			}
		case m.Batch != nil:
			if batches == 0 {
				firstBatch = m.Batch
			}
			batches++
		}
	}
	if inits == 0 {
		t.Error("no init line")
	}
	if batches < len(hooked.Steps) {
		t.Errorf("%d batch lines for %d steps", batches, len(hooked.Steps))
	}
	if len(firstBatch) == 0 {
		t.Fatal("no batch line had rows")
	}
	if b := hooked.Steps[0].Batch; len(b.Reqs) > 0 && (firstBatch[0] != [2]int{b.Reqs[0].Tokens, b.Reqs[0].Computed}) {
		// The engine may price probe batches before its first step; only check when they agree in size.
		if len(firstBatch) == len(b.Reqs) {
			t.Errorf("first batch line %v, first step's request (%d, %d)", firstBatch, b.Reqs[0].Tokens, b.Reqs[0].Computed)
		}
	}
}
