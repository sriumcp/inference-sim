package speedguard

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Case is one representative run: a scenario, the core that prices it, and its load.
type Case struct {
	Name     string
	Scenario string // path from the repository root
	Layered  bool   // price with the layered core (Tripod), and not as the scenario states
	Requests int
	Load     []string
}

// The loads. Mixed prompt and answer lengths make most steps mix prefill with decoding, which is
// where the two cores have differed most; the steady one is long decoding, which event windows cover.
var (
	mixedLoad = []string{"--concurrency", "64", "--prompt-tokens", "2048", "--prompt-tokens-min", "256", "--prompt-tokens-max", "6000",
		"--prompt-tokens-stdev", "900", "--output-tokens", "400", "--output-tokens-min", "50", "--output-tokens-max", "900", "--output-tokens-stdev", "150"}
	steadyLoad = []string{"--concurrency", "32", "--prompt-tokens", "512", "--prompt-tokens-min", "512", "--prompt-tokens-max", "512",
		"--prompt-tokens-stdev", "0", "--output-tokens", "2048", "--output-tokens-min", "2048", "--output-tokens-max", "2048", "--output-tokens-stdev", "0"}
	arrivalLoad = []string{"--rate", "20"}
	draftLoad   = []string{"--speculative-thinking", "on", "--speculative-category", "coding"}
)

// Cases are the runs held to limits. A family that both cores price is run on both.
func Cases() []Case {
	const ais, ex, sg, sgl, by = "testdata/kernel/aisimulate/", "examplescenarios/", "testdata/kernel/sglang/", "testdata/kernel/sglang-layered/", "testdata/bytegate/scenarios/"
	var out []Case
	both := func(name, scenario string, n int, load ...string) {
		out = append(out, Case{name + "/blis", scenario, false, n, load}, Case{name + "/tripod", scenario, true, n, load})
	}
	blis := func(name, scenario string, n int, load ...string) {
		out = append(out, Case{name + "/blis", scenario, false, n, load})
	}
	tripod := func(name, scenario string, n int, load ...string) {
		out = append(out, Case{name + "/tripod", scenario, true, n, load})
	}
	both("gpt-oss-vllm-mixed", ais+"gpt-oss-120b-h200-fp4-vllm-tp2.yaml", 300, mixedLoad...)
	both("gpt-oss-vllm-steady", ais+"gpt-oss-120b-h200-fp4-vllm-tp2.yaml", 100, steadyLoad...)
	both("gpt-oss-vllm-4-servers", ais+"gpt-oss-120b-h200-fp4-vllm-tp2.yaml", 400, "--num-instances", "4", "--rate", "40")
	both("kimi-k2.5-vllm-mixed", ais+"kimi-k2.5-b200-fp4-vllm-tp8.yaml", 300, mixedLoad...)
	both("deepseek-v4-pro-vllm-mixed", ais+"deepseek-v4-pro-b200-fp4-vllm-tp8.yaml", 300, mixedLoad...)
	both("minimax-vllm-mixed", "testdata/kernel/minimax-m25-gb300-tp4.yaml", 300, mixedLoad...)
	blis("minimax-vllm-data-parallel", ais+"minimax-m2.5-b200-fp4-vllm-tp2-ep4-dp2.yaml", 300, mixedLoad...)
	blis("deepseek-v4.1-flash-vllm-drafts-offload", ex+"deepseek-v4.1-flash-h100-tp8-dspark5.yaml", 200, slices.Concat(arrivalLoad, draftLoad)...)
	both("deepseek-v4.1-flash-vllm-drafts-mixed", "testdata/kernel/deepseek-v41-flash-h200-tp8.yaml", 300, slices.Concat(mixedLoad, []string{"--speculative-acceptance-length", "3"})...)
	blis("glm-5-vllm-split-prefill", ex+"glm-5-h200-3p1d-ib.yaml", 200, arrivalLoad...)
	blis("glm-5-sglang-mixed", sg+"glm-5-h200-fp8-sglang-tp8.yaml", 300, mixedLoad...)
	tripod("glm-5-sglang-mixed", sgl+"glm-5-fp8-h200-tp8-sglang.yaml", 300, mixedLoad...)
	tripod("deepseek-r1-sglang-mixed", sgl+"deepseek-r1-fp8-h200-tp8-sglang.yaml", 300, mixedLoad...)
	tripod("minimax-m3.1-sglang-drafts", sgl+"minimax-m3.1-flash-b300-tp4-sglang-dspark.yaml", 200, slices.Concat(arrivalLoad, draftLoad)...)
	tripod("qwen3.8-sglang-mixed", sgl+"qwen3.8-fp8-h200-tp2-ep2-sglang.yaml", 300, mixedLoad...)
	blis("glm-sglang-drafts", by+"sglang-glm-eagle.yaml", 200, slices.Concat(arrivalLoad, draftLoad)...)
	both("muse-spark-sglang-block-drafts", sg+"muse-spark-b200-sglang-dflash.yaml", 200, slices.Concat(arrivalLoad, []string{"--speculative-acceptance-length", "4.05"})...)
	blis("llama-sglang-offload", by+"sglang-llama-offload.yaml", 200, arrivalLoad...)
	return out
}

// pricing is the deployment block that selects the layered core.
const pricing = "pricing:\n  core: layered\n"

// Args are the case's command line with n requests. A layered case whose scenario does not state
// the core gets a copy of its scenario directory, under scratch, that does.
func (c Case) Args(root, scratch string, n int) ([]string, error) {
	file := filepath.Join(root, filepath.FromSlash(c.Scenario))
	dir, base := filepath.Dir(file), filepath.Base(file)
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if c.Layered && !strings.Contains(string(b), "\npricing:") {
		tmp := filepath.Join(scratch, strings.ReplaceAll(c.Name, "/", "-"))
		if err := os.CopyFS(tmp, os.DirFS(dir)); err != nil && !os.IsExist(err) {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(tmp, base), []byte(strings.TrimRight(string(b), "\n")+"\n"+pricing), 0o644); err != nil {
			return nil, err
		}
		dir = tmp
	}
	return slices.Concat([]string{"run", "--scenario", base, "--scenarios", dir, "--num-requests", strconv.Itoa(n)}, c.Load), nil
}

// Build builds the counting binary of the checkout at root into out: the blis command with
// coverage counters on every package of the module, and the allocator's counts written at exit.
func Build(root, out string, flags ...string) error {
	args := slices.Concat([]string{"build"}, flags, []string{"-cover", "-covermode=atomic", "-coverpkg=./...", "-o", out, "./internal/speedguard/meter"})
	c := exec.Command("go", args...)
	c.Dir = root
	if b, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("go %s: %w\n%s", strings.Join(args, " "), err, b)
	}
	return nil
}

// Profile is the statements a run executed, by source file from the module's root.
type Profile map[string]int64

// Count runs a counting binary with args and returns the work it did, and where. Scratch is a
// directory the run may write under.
func Count(bin, scratch string, args []string) (Work, Profile, error) {
	fail := func(err error) (Work, Profile, error) { return Work{}, nil, err }
	dir, err := os.MkdirTemp(scratch, "count")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	counters, meter, text := filepath.Join(dir, "counters"), filepath.Join(dir, "meter"), filepath.Join(dir, "text")
	if err := os.Mkdir(counters, 0o755); err != nil {
		return fail(err)
	}
	c := exec.Command(bin, args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GOCOVERDIR="+counters, "BLIS_METER="+meter)
	var stderr strings.Builder
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		return fail(fmt.Errorf("blis %s: %w\n%s", strings.Join(args, " "), err, stderr.String()))
	}
	var w Work
	b, err := os.ReadFile(meter)
	if err != nil {
		return fail(err)
	}
	if _, err := fmt.Sscan(string(b), &w.Objects, &w.Bytes); err != nil {
		return fail(err)
	}
	if b, err := exec.Command("go", "tool", "covdata", "textfmt", "-i="+counters, "-o="+text).CombinedOutput(); err != nil {
		return fail(fmt.Errorf("go tool covdata: %w\n%s", err, b))
	}
	p, err := readProfile(text)
	if err != nil {
		return fail(err)
	}
	for _, n := range p {
		w.Statements += n
	}
	if w.Statements == 0 {
		return fail(fmt.Errorf("the run of %s counted no statement: build it with Build", bin))
	}
	return w, p, nil
}

// readProfile reads Go's coverage text format: a mode line, then "file:block statements count".
func readProfile(path string) (Profile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	const module = "github.com/inference-sim/inference-sim/"
	p := Profile{}
	s := bufio.NewScanner(f)
	s.Scan() // mode
	for s.Scan() {
		where, rest, ok := strings.Cut(s.Text(), " ")
		i := strings.LastIndex(where, ":")
		var statements, count int64
		if _, err := fmt.Sscan(rest, &statements, &count); !ok || i < 0 || err != nil {
			return nil, fmt.Errorf("coverage line %q is not file:block statements count", s.Text())
		}
		if count > 0 {
			p[strings.TrimPrefix(where[:i], module)] += statements * count
		}
	}
	return p, s.Err()
}

// Top is the n files that executed the most statements, one per line with their share.
func (p Profile) Top(n int) string {
	var total int64
	files := make([]string, 0, len(p))
	for f, c := range p {
		total += c
		files = append(files, f)
	}
	slices.SortFunc(files, func(a, b string) int { return cmp.Or(cmp.Compare(p[b], p[a]), cmp.Compare(a, b)) })
	var b strings.Builder
	for _, f := range files[:min(n, len(files))] {
		fmt.Fprintf(&b, "    %5.1f%%  %s\n", 100*float64(p[f])/float64(total), f)
	}
	return b.String()
}

// Measure is a case's work: its start, and serving its load.
func (c Case) Measure(bin, root, scratch string) (Limit, Profile, error) {
	var l Limit
	one, err := c.Args(root, scratch, 1)
	if err != nil {
		return l, nil, err
	}
	all, err := c.Args(root, scratch, c.Requests)
	if err != nil {
		return l, nil, err
	}
	start, _, err := Count(bin, scratch, one)
	if err != nil {
		return l, nil, fmt.Errorf("%s: %w", c.Name, err)
	}
	full, p, err := Count(bin, scratch, all)
	if err != nil {
		return l, nil, fmt.Errorf("%s: %w", c.Name, err)
	}
	return Limit{Start: start, Serve: full.Sub(start)}, p, nil
}
