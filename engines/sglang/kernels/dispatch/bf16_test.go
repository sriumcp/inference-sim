package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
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

// GIVEN the tiles FlashInfer's own code takes for products of up to 16 tokens (dense_bf16_gemm_warp_splitk.py default_tactic, run
// from its source), and those it refuses
// WHEN v1.0.0's rule is asked for them in a captured pass, in an eager one, and v0.5.22's in a captured one
// THEN the captured pass runs those tiles, and cuBLAS or SGLang's own kernels where FlashInfer refuses; the others never do for a
// shape SGLang has not timed; and a launch behind them is a dependent one exactly up to the tokens that run there.
func TestCapturedProductsOfFewTokensRunOnTheRing(t *testing.T) {
	var golden [][]any
	b, err := os.ReadFile("testdata/bf16_rings.json")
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
	for _, g := range golden {
		m, n, k, sms := int64(g[0].(float64)), int64(g[1].(float64)), int64(g[2].(float64)), int32(g[3].(float64))
		picked := func(build string, flags uint32) facts.Instance {
			return choose(t, rule, &dispatch.Query{Row: facts.Row{Version: build}, Ctx: dispatch.Ctx{SMs: sms}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM,
				Shape: motif.Shape{M: m, N: n, K: k, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: flags}}})
		}
		i := picked(config.SmallProductsV100, motifs.FlagGraph)
		if g[4] == nil {
			if i.Kernel == gemm.KernelBF16Ring {
				t.Fatalf("%v: %+v, which FlashInfer refuses", g, i)
			}
			continue
		}
		var want [4]int
		for x, v := range g[4].([]any) {
			want[x] = int(v.(float64))
		}
		if got := [4]int{int(i.Tile[0]), int(i.Tile[1]), int(i.Tile[2]), int(i.Split)}; i.Kernel != gemm.KernelBF16Ring || got != want {
			t.Fatalf("%v: %+v", g, i)
		}
		if OwnUpTo(config.SmallProductsV100, n, k) < mostCaptured {
			t.Fatalf("%d x %d: dependent up to %d tokens", n, k, OwnUpTo(config.SmallProductsV100, n, k))
		}
		_, timed := ringOf(config.SmallProductsV100, m, n, k)
		if e, old := picked(config.SmallProductsV100, 0), picked(config.SmallProductsV20, motifs.FlagGraph); e.Kernel == gemm.KernelBF16Ring && !timed || old.Kernel == gemm.KernelBF16Ring {
			t.Fatalf("%v: eager %+v, v0.5.22 %+v", g, e, old)
		}
	}
}
