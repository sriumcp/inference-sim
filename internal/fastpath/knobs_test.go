package fastpath

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// knobBase is a scenario a knob sweep starts from: the engine or feature it brings.
type knobBase struct {
	name, path string
}

// knob is one setting the sweep turns on: edits to the scenario's text (each old text must be
// present, or the knob does not apply to the base) and command-line arguments.
type knob struct {
	name  string
	edits [][2]string
	args  []string
}

// TestKnobCombinationsStateTheirPath is the fast-path property over configuration knobs. GIVEN
// every engine and feature base -- vLLM dense, SGLang, data-parallel expert-parallel, speculative
// (MTP, DSpark with KV offload, EAGLE), P/D over a KV connector (vLLM and SGLang), SGLang DP attention -- and every subset of the knobs
// pipeline stages, data parallelism, a hybrid Mamba model, LoRA adapters and a multi-instance
// cluster, WHEN each combination that the engine accepts runs short, THEN it takes the fast path
// or names why not, and every reason is one the exemption list tracks: an uncovered common path
// surfaces here as an unlisted reason. A run with full steps and no reason is a silent fallback.
// The table of reasons by combination is logged.
func TestKnobCombinationsStateTheirPath(t *testing.T) {
	if testing.Short() {
		t.Skip("runs every knob combination")
	}
	root := repoRoot(t)
	list, err := Parse(mustRead(t, filepath.Join(root, "testdata", "fastpath", "exemptions.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	bases := []knobBase{
		{"vllm", "examplescenarios/gpt-oss-120b-h100-fp4-vllm-tp2.yaml"},
		{"sglang", "testdata/kernel/sglang/gpt-oss-120b-h200-sglang-tp8.yaml"},
		{"sglang-dpa", "testdata/kernel/sglang/glm-5.2-fp8-h200-sglang-dpa.yaml"},
		{"sglang-pd", "testdata/bytegate/scenarios/sglang-llama-pd.yaml"},
		{"vllm-dp-ep", "testdata/kernel/aisimulate/minimax-m2.5-b200-fp4-vllm-tp2-ep4-dp2.yaml"},
		{"vllm-mtp", "examplescenarios/deepseek-v4-pro-b300-fp4-vllm-tp4-mtp2.yaml"},
		{"vllm-dspark-offload", "examplescenarios/deepseek-v4.1-flash-h100-tp8-dspark5.yaml"},
		{"vllm-pd-connector", "examplescenarios/glm-5-h200-3p1d-ib.yaml"},
		{"sglang-eagle", "testdata/bytegate/scenarios/sglang-glm-eagle.yaml"},
	}
	work := t.TempDir()
	lora := filepath.Join(work, "lora.yaml")
	if err := os.WriteFile(lora, []byte("lora:\n  adapter_capacity: 2\n  adapters:\n    - id: a0\n      rank: 8\n    - id: a1\n      rank: 16\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	knobs := []knob{
		{name: "pp2", edits: [][2]string{{"      pp: 1", "      pp: 2"}}},
		{name: "dp2", edits: [][2]string{{"      dp: 1", "      dp: 2"}}},
		{name: "mamba", edits: [][2]string{{"model: gpt-oss-120b", "model: granite-4.2-30b"}, {"      quantization: nvfp4\n", ""}, {"      tp: 2", "      tp: 1"}}},
		{name: "lora", args: []string{"--lora-config", lora}},
		{name: "cluster", args: []string{"--num-instances", "2"}},
	}
	bin := filepath.Join(work, "blis")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = root
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	type combo struct {
		name string
		dir  string
		file string
		args []string
	}
	var combos []combo
	for _, b := range bases {
		raw := string(mustRead(t, filepath.Join(root, b.path)))
		for mask := 0; mask < 1<<len(knobs); mask++ {
			text, names, args, applies := raw, []string{b.name}, []string(nil), true
			for i, k := range knobs {
				if mask&(1<<i) == 0 {
					continue
				}
				for _, e := range k.edits {
					if !strings.Contains(text, e[0]) {
						applies = false
					}
					text = strings.ReplaceAll(text, e[0], e[1])
				}
				names = append(names, k.name)
				args = append(args, k.args...)
			}
			if !applies {
				continue
			}
			name := strings.Join(names, "+")
			dir := filepath.Join(work, name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			src := filepath.Dir(filepath.Join(root, b.path))
			sibs, err := os.ReadDir(src)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range sibs { // the scenario's siblings (router configs and the like), linked
				if e.Name() != filepath.Base(b.path) {
					if err := os.Symlink(filepath.Join(src, e.Name()), filepath.Join(dir, e.Name())); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := os.WriteFile(filepath.Join(dir, filepath.Base(b.path)), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			combos = append(combos, combo{name, dir, filepath.Base(b.path), args})
		}
	}
	type row struct {
		name string
		o    Outcome
	}
	rows := make([]row, len(combos))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 12)
	for i, c := range combos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			o := runArgs(t, bin, c.name, append(append([]string{"run", "--scenario", c.file, "--scenarios", c.dir}, gateLoad...), c.args...))
			rows[i] = row{name: c.name, o: o}
		}()
	}
	wg.Wait()
	ran := 0
	byReason := map[string][]string{}
	for _, r := range rows {
		o := r.o
		switch {
		case o.StartErr != "":
			byReason["(engine refuses the combination at startup)"] = append(byReason["(engine refuses the combination at startup)"], r.name)
			continue
		case len(o.Refusals) == 0 && o.FullSteps == 0:
			byReason["(fast)"] = append(byReason["(fast)"], r.name)
		case len(o.Refusals) == 0:
			t.Errorf("%s: silent fallback: %d full steps and no stated reason", r.name, o.FullSteps)
		}
		ran++
		for why := range o.Refusals {
			byReason[why] = append(byReason[why], r.name)
		}
		for _, why := range list.Unlisted(o.Refusals) {
			t.Errorf("%s: an uncovered path the exemption list does not track: %q", r.name, why)
		}
	}
	if ran < len(bases) {
		t.Fatalf("only %d of %d combinations ran", ran, len(combos))
	}
	if len(byReason["(fast)"]) == 0 {
		t.Fatal("no combination took the fast path")
	}
	keys := make([]string, 0, len(byReason))
	for k := range byReason {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "\n%d knob combinations, %d run:\n", len(combos), ran)
	for _, k := range keys {
		sort.Strings(byReason[k])
		fmt.Fprintf(&b, "  %3d  %s\n       %s\n", len(byReason[k]), k, strings.Join(byReason[k], " "))
	}
	t.Log(b.String())
}
