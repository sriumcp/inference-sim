package dispatch

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
)

// GIVEN a gate over bf16 weights of each width the served models have, on GPUs of several sizes
// WHEN a release with the CUDA-core form alone, and one with both forms, choose at 1 to 16 tokens
// THEN the first always runs on the CUDA cores and the second does from one token up to a row count past which it never does; the
// blocks divide the experts and, where any division does, fit the SMs at once; and a cluster and its warps never outnumber the
// chunks of K they share.
func TestTinyGateCoversItsExperts(t *testing.T) {
	for _, sms := range []int32{132, 148, 160} {
		for _, x := range [][2]int64{{256, 6144}, {256, 7168}, {384, 7168}, {128, 6144}, {128, 3072}, {160, 4096}} {
			n, k, tensor := x[0], x[1], false
			for m := int64(1); m <= 16; m++ {
				choose := func(flags uint32) facts.Instance {
					q := &dispatch.Query{Ctx: dispatch.Ctx{SMs: sms}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM,
						Shape: motif.Shape{M: m, N: n, K: k, In: plan.DtypeBF16, Out: plan.DtypeFP32, Flags: gate.FlagTiny | flags}}}
					c, err := fewRows(q, nil)
					if err != nil {
						t.Fatal(err)
					}
					return c.Instance()
				}
				if i := choose(0); i.Kernel != gate.KernelTinyCores || n%int64(i.Tile[0]) != 0 || n/int64(i.Tile[0]) > int64(sms) {
					t.Fatalf("%d SMs, %d tokens, %v: %+v", sms, m, x, i)
				}
				i := choose(gate.FlagTinyTensor)
				if on := i.Kernel == gate.KernelTinyTensor; m == 1 && on || tensor && !on {
					t.Fatalf("%d SMs, %d tokens, %v: %+v", sms, m, x, i)
				} else if on {
					tensor = true
					if c := int64(i.Tile[0]); c < 1 || c > 8 || i.Warps < 1 || c*int64(i.Warps) > k/64 {
						t.Fatalf("%d SMs, %d tokens, %v: %+v", sms, m, x, i)
					}
				}
			}
			if !tensor {
				t.Fatalf("%v never reaches the tensor form", x)
			}
		}
	}
}
