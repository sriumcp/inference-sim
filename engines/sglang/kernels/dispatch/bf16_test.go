package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// GIVEN the kernels SGLang's own rules pick for bf16 products of 1 to 600 tokens, run from each release's source
// WHEN the rule of a release's rows is asked for the same products
// THEN it names the same kernel at every number of tokens, and cuBLAS's own choice for a row that names no release of SGLang, a product
// that is not of bf16, and a step without tokens.
func TestSmallProductsRunTheKernelTheReleasePicks(t *testing.T) {
	var golden struct {
		Releases map[string][]struct {
			N, K int64
			Runs [][2]any
		}
	}
	b, err := os.ReadFile("testdata/bf16_products.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &golden); err != nil {
		t.Fatal(err)
	}
	library := facts.Instance{Kernel: 1, Tile: [3]uint16{7, 7, 7}}
	rule := bf16Rule(func(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error) {
		return dispatch.NewKernelChoice(library), nil
	})
	picked := func(build string, m, n, k int64, in plan.Dtype) string {
		q := &dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: motif.Shape{M: m, N: n, K: k, In: in, Out: in}}, Row: facts.Row{Version: build}}
		switch i := choose(t, rule, q); {
		case i == library:
			return "cublas"
		case i.Kernel == gemm.KernelBF16Direct:
			return "direct"
		case i.Split > 0:
			return fmt.Sprintf("split %dx%dx%d", i.Tile[0], i.Tile[1], i.Split)
		default:
			return fmt.Sprintf("%dx%dx%d", i.Tile[0], i.Tile[1], 1+i.Algo&gemm.AlgoPaired)
		}
	}
	kinds := map[string]int{}
	for release, rows := range golden.Releases {
		for _, r := range rows {
			m := int64(1)
			for _, run := range r.Runs {
				want := run[1].(string)
				for ; m <= int64(run[0].(float64)); m++ {
					if got := picked("bf16-"+release, m, r.N, r.K, plan.DtypeBF16); got != want {
						t.Fatalf("%s, %d tokens of %d x %d: %s, SGLang runs %s", release, m, r.N, r.K, got, want)
					}
				}
				kinds[want[:2]]++
			}
			for what, got := range map[string]string{"no release": picked("", 4, r.N, r.K, plan.DtypeBF16), "the library's version": picked("13.0.2", 4, r.N, r.K, plan.DtypeBF16), "fp32": picked("bf16-"+release, 4, r.N, r.K, plan.DtypeFP32), "no tokens": picked("bf16-"+release, 0, r.N, r.K, plan.DtypeBF16)} {
				if got != "cublas" {
					t.Errorf("%s: %s runs %s", release, what, got)
				}
			}
		}
	}
	for _, k := range []string{"cu", "di", "sp", "64", "12"} {
		if kinds[k] == 0 {
			t.Errorf("no product runs the kernel %q: the answers hold too little", k)
		}
	}
}
