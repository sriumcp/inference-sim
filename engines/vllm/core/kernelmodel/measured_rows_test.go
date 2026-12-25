package kernelmodel

// The price of one kernel launch as the layered core gives it, for the shapes of a table of measured kernel rows: what
// a measured kernel surface (DESIGN_R4 §2.7.2) is the ratio to. Off unless BLIS_KERNEL_ROWS names a CSV of rows
// "kind,hardware,model,a,b,c,d,e,f,g,h"; it writes the microseconds of each to BLIS_KERNEL_OUT, one per line, "nan" where the
// core refuses. experiments/invariance/surfaces/build.py calls it; it gates nothing.
//
//	linear     a rows, b outputs, c inputs (the model's linear layer gives the kernel and the weight format)
//	allreduce  a bytes, b ranks
//	decode     a requests, b context, c heads, d key-value heads, e head dim, f window, g 1 for an fp8 cache
//	prefill    a prompts, b prompt tokens, c..g as decode
//	experts    a tokens, b outputs per rank, c hidden, d experts, e top-k, f expert ranks, g the ratio of the busiest expert to the least (0 even)

import (
	"bufio"
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
)

const kernelRowsDoc = `kind: Scenario
name: f
model: %s
engine: {kind: vllm}
cluster: {hardware: %s, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 1024, enable_prefix_caching: false, max_model_len: 131072}
`

func TestKernelRows(t *testing.T) {
	in := os.Getenv("BLIS_KERNEL_ROWS")
	if in == "" {
		t.Skip("BLIS_KERNEL_ROWS unset")
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	o, err := os.Create(os.Getenv("BLIS_KERNEL_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(o)
	defer func() {
		if err := errors.Join(w.Flush(), o.Close()); err != nil {
			t.Error(err)
		}
	}()
	models, cores, bad := map[string]*Model{}, map[string]*layered.Core{}, map[string]bool{}
	for _, r := range rows {
		var x [8]int
		for i := range x {
			x[i], _ = strconv.Atoi(r[3+i])
		}
		kind, tp := r[0], 1
		role := map[string]string{"linear": plan.RoleLinear, "allreduce": plan.RoleAllReduceNorm, "decode": plan.RoleAttention, "prefill": plan.RoleAttention, "experts": plan.RoleExperts}[kind]
		switch kind {
		case "allreduce":
			tp = x[1]
		case "linear":
			tp = 4
		}
		mk := fmt.Sprint(r[1], r[2], tp)
		if models[mk] == nil {
			models[mk] = marlinRowModel(t, fmt.Sprintf(kernelRowsDoc, r[2], r[1], tp))
		}
		m := models[mk]
		ck := strings.Join([]string{mk, kind, fmt.Sprint(x[1:])}, " ")
		if kind == "decode" || kind == "prefill" {
			ck = strings.Join([]string{mk, kind, fmt.Sprint(x[2:])}, " ")
		}
		core := cores[ck]
		if core == nil && !bad[ck] {
			p := m.lowered.Plan
			var l plan.LoweredLayer
			for i := range p.Forward {
				if p.Forward[i].Role == role && p.Forward[i].Layer == 5 {
					l = p.Forward[i]
					break
				}
			}
			l.Layer = 0
			switch kind {
			case "linear":
				l.Shape.N, l.Shape.K = x[1], x[2]
			case "decode", "prefill":
				l.Shape.Heads, l.Shape.KVHeads, l.Shape.HeadDim, l.Shape.Window = x[2], x[3], x[4], x[5]
				l.Shape.Dtype = plan.DtypeBF16
				if x[6] == 1 {
					l.Shape.Dtype = plan.DtypeFP8
				}
			case "experts":
				l.Shape.N, l.Shape.K, l.Shape.Experts, l.Shape.M, l.Shape.KVHeads, l.Shape.Spread = x[1], x[2], x[3], x[4], x[5], 0
			}
			p.Forward = []plan.LoweredLayer{l}
			ls, err := layers(&p)
			if err == nil {
				core, err = layered.New(layered.Inputs{Plan: &p, Chip: m.layered.chip, Fabric: m.layered.fabric, Theta: m.layered.theta, Options: options(&p), Layers: ls})
			}
			if err != nil {
				bad[ck] = true
				t.Logf("%s: %v", ck, err)
			} else {
				cores[ck] = core
			}
		}
		us := math.NaN()
		if core != nil {
			us = kernelRowPrice(core, m, kind, x)
		}
		_, _ = fmt.Fprintf(w, "%.4f\n", us) // a write error is kept for Flush
	}
}

// kernelRowPrice is one step of the row's requests on core, in microseconds; NaN where the core refuses the shape.
func kernelRowPrice(core *layered.Core, m *Model, kind string, x [8]int) (us float64) {
	defer func() {
		if recover() != nil {
			us = math.NaN()
		}
	}()
	var b kernel.Batch
	switch kind {
	case "decode":
		for i := 0; i < x[0]; i++ {
			b.Reqs = append(b.Reqs, kernel.ReqShape{Scheduled: 1, Computed: x[1], PromptLen: x[1]})
		}
	case "prefill":
		for i := 0; i < x[0]; i++ {
			b.Reqs = append(b.Reqs, kernel.ReqShape{Scheduled: x[1], PromptLen: x[1]})
		}
	case "allreduce":
		n := x[0] / 2 / m.lowered.Plan.Forward[0].Shape.N
		b.Reqs = []kernel.ReqShape{{Scheduled: max(n, 1), PromptLen: max(n, 1)}}
	default:
		b.Reqs = []kernel.ReqShape{{Scheduled: x[0], PromptLen: x[0]}}
	}
	return float64(core.StepTime(b).Overlap) / 1e3
}
