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
	m := map[string]*float64{"grid": &l.Grid, "occ": &l.Occ, "units": &l.Units, "u_tc_bf16": &l.TCBF16,
		"u_tc_fp8": &l.TCFP8, "u_tc_tf32": &l.TCTF32, "u_cc": &l.CC, "u_sfu": &l.SFU, "skew": &l.Skew,
		"hbm_bytes": &l.HBM, "l2_bytes": &l.L2, "dep": &l.Dep, "graph": &l.Graph, "link_bytes": &l.LinkBytes,
		"link_steps": &l.LinkSteps, "nvls_bytes": &l.NVLSBytes, "net_bytes": &l.NetBytes, "net_steps": &l.NetSteps,
		"pcie_bytes": &l.PCIeBytes, "pcie_steps": &l.PCIeSteps, "comm_sms": &l.CommSMs, "mma_v2": &l.MMAV2,
		"ilp": &l.ILP, "host_ops": &l.HostOps, "u_chain": &l.UChain, "u_gdep": &l.UGdep, "u_mchain": &l.UMchain,
		"smem_bytes": &l.Smem}
	p, ok := m[name]
	return p, ok
}
