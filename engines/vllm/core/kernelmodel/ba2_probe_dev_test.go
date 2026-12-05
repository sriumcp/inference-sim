package kernelmodel

// DEV ONLY, NOT COMMITTED (lane BA2): prices measured live iterations of MiniMax-M3-NVFP4 on b200
// (vLLM 0.28.0, tp4, concurrency 15) and writes each row's device time and host time apart.
//   BA2_PROBE_ROWS=<rows.csv> BA2_PROBE_OUT=<out.csv> go test ./engines/vllm/core/kernelmodel -run TestBA2Probe -count=1

import (
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

func TestBA2HostProbe(t *testing.T) {
	in, out := os.Getenv("BA2_PROBE_ROWS"), os.Getenv("BA2_PROBE_OUT")
	if in == "" {
		t.Skip("dev probe")
	}
	ceiling := os.Getenv("BA2_PROBE_CEILING")
	if ceiling == "" {
		ceiling = "512"
	}
	y := "kind: Scenario\nname: q\nengine: {kind: vllm}\nmodel: minimax-m3-nvfp4\n" +
		"coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]\n" +
		"cluster:\n  hardware: b200\n  nodes: 1\n  gpus_per_node: 8\n---\nkind: Deployment\nname: q\npools:\n" +
		"  - role: colocated\n    nodes: 1\n    parallel: {tp: 4, pp: 1, dp: 1}\n    engine:\n" +
		"      block_size: 128\n      max_num_batched_tokens: 16384\n      max_num_seqs: 64\n      max_model_len: 1048576\n" +
		"      max_cudagraph_capture_size: " + ceiling + "\n      language_model_only: true\n      enable_prefix_caching: false\n"
	r := repos()
	d, err := DefaultData()
	if err != nil {
		t.Fatal(err)
	}
	r.Data = d
	r.Scenarios = t.TempDir()
	if err := os.WriteFile(filepath.Join(r.Scenarios, "q.yaml"), []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Open("q.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[h] = i
	}
	o, _ := os.Create(out)
	defer o.Close()
	fmt.Fprintf(o, "wall_s,b_n_pre,b_ptok,b_n_dec,dev_ms,host_ms,async\n")
	num := func(rw []string, k string) int { v, _ := strconv.ParseFloat(rw[col[k]], 64); return int(v) }
	async := m.Kernel().Resolved().AsyncScheduling
	for _, rw := range rows[1:] {
		npre, ptok, pkv, ndec, dkv := num(rw, "b_n_pre"), num(rw, "b_ptok"), num(rw, "b_pre_kv"), num(rw, "b_n_dec"), num(rw, "b_dec_kv")
		var reqs []kernel.ReqShape
		for i := 0; i < npre; i++ {
			s := ptok / npre
			if i == 0 {
				s += ptok % npre
			}
			c := pkv / npre
			reqs = append(reqs, kernel.ReqShape{Scheduled: s, Computed: c, PromptLen: c + s + 1024})
		}
		for i := 0; i < ndec; i++ {
			c := dkv / max(ndec, 1)
			reqs = append(reqs, kernel.ReqShape{Scheduled: 1, Computed: c, PromptLen: c})
		}
		if len(reqs) == 0 {
			continue
		}
		e := m.Kernel().StepTime(kernel.Batch{Reqs: reqs, DecodeThreshold: m.decodeThreshold, SMBudget: m.smBudget})
		h := e.PerClass[kernel.ClassUncoveredHost]
		fmt.Fprintf(o, "%s,%d,%d,%d,%.4f,%.4f,%v\n", rw[col["wall_s"]], npre, ptok, ndec,
			float64(e.NoOverlap-h)/1e6, float64(h)/1e6, async)
	}
}

// TestBA2SpecProbe: verify, plain-decode and mixed step prices by batch for one scenario file.
//   BA2_SCEN=<dir>/<file.yaml> go test ./engines/vllm/core/kernelmodel -run TestBA2SpecProbe -v
func TestBA2SpecProbe(t *testing.T) {
	sc := os.Getenv("BA2_SCEN")
	if sc == "" {
		t.Skip("dev probe")
	}
	r := repos()
	d, err := DefaultData()
	if err != nil {
		t.Fatal(err)
	}
	r.Data = d
	r.Scenarios = filepath.Dir(sc)
	m, err := Open(filepath.Base(sc), r)
	if err != nil {
		t.Fatal(err)
	}
	ctx := 1024 + 512
	w, _ := strconv.Atoi(os.Getenv("BA2_W"))
	if w == 0 {
		w = 1
	}
	ms := func(e kernel.StepEstimate) (float64, float64) {
		h := e.PerClass[kernel.ClassUncoveredHost]
		return float64(e.NoOverlap) / 1e6, float64(h) / 1e6
	}
	fmt.Printf("width %d async %v\n", w, m.Kernel().Resolved().AsyncScheduling)
	for _, n := range []int{1, 4, 8, 16, 24, 32, 48, 64, 128} {
		var ver, mix []kernel.ReqShape
		for i := 0; i < n; i++ {
			ver = append(ver, kernel.ReqShape{Scheduled: w, Computed: ctx, PromptLen: 1024})
		}
		mix = append(mix, ver[:n-1]...)
		mix = append(mix, kernel.ReqShape{Scheduled: 1024, Computed: 0, PromptLen: 1024})
		v, vh := ms(m.Kernel().StepTime(kernel.Batch{Reqs: ver, DecodeThreshold: m.decodeThreshold, SMBudget: m.smBudget}))
		x, xh := ms(m.Kernel().StepTime(kernel.Batch{Reqs: mix, DecodeThreshold: m.decodeThreshold, SMBudget: m.smBudget}))
		fmt.Printf("n %3d verify %7.2f ms (host %5.2f)  mixed %7.2f ms (host %5.2f)\n", n, v, vh, x, xh)
	}
}
