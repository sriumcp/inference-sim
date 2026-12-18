// Original to blis-vllm. EXPERIMENTAL: the waves evaluator against breadth/launch.py on a launch fixture
// covering every branch of launch_time(form="waves") (step/stepir_launch_fixture.py writes it).

package expstep

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

func TestEvaluatorFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/launch_fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Evaluator string             `json:"evaluator"`
		Coef      map[string]float64 `json:"coef"`
		Chip      map[string]float64 `json:"chip"`
		Fields    []string           `json:"fields"`
		Launches  [][]float64        `json:"launches"`
		T         []float64          `json:"t"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.Evaluator != EvaluatorDigest {
		t.Fatalf("the fixture is of launch.py evaluator %.16s, this build implements %.16s: port launch.py to waves.go and bump EvaluatorDigest",
			f.Evaluator, EvaluatorDigest)
	}
	e, err := coefsFrom(f.Coef, f.Chip)
	if err != nil {
		t.Fatal(err)
	}
	worst := 0.0
	for i, v := range f.Launches {
		l := launch{}
		for j, name := range f.Fields {
			p, ok := launchField(&l, name)
			if !ok {
				t.Fatalf("fixture field %s has no place in waves.go's launch", name)
			}
			*p = v[j]
		}
		got := e.time(&l)
		d := math.Abs(got/f.T[i] - 1)
		worst = max(worst, d)
		if d > 1e-12 {
			t.Errorf("launch %d: go %.17g, launch.py %.17g", i, got, f.T[i])
		}
	}
	t.Logf("%d launches: max rel diff %.3e", len(f.Launches), worst)
}

func launchField(l *launch, name string) (*float64, bool) {
	m := map[string]*float64{"grid": &l.grid, "occ": &l.occ, "units": &l.units, "u_tc_bf16": &l.tcBF16,
		"u_tc_fp8": &l.tcFP8, "u_tc_tf32": &l.tcTF32, "u_cc": &l.cc, "u_sfu": &l.sfu, "skew": &l.skew,
		"hbm_bytes": &l.hbm, "l2_bytes": &l.l2, "dep": &l.dep, "graph": &l.graph, "link_bytes": &l.linkBytes,
		"link_steps": &l.linkSteps, "nvls_bytes": &l.nvlsBytes, "net_bytes": &l.netBytes, "net_steps": &l.netSteps,
		"pcie_bytes": &l.pcieBytes, "pcie_steps": &l.pcieSteps, "comm_sms": &l.commSMs, "mma_v2": &l.mmaV2,
		"ilp": &l.ilp, "host_ops": &l.hostOps, "u_chain": &l.uChain, "u_gdep": &l.uGdep, "u_mchain": &l.uMchain,
		"smem_bytes": &l.smem}
	p, ok := m[name]
	return p, ok
}
