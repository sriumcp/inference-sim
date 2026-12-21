package ncclsel

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/libsel/nccl"
)

// GIVEN a process whose NCCL runs with NCCL_NVLS_ENABLE=0 (SGLang's default) and one that leaves
// NVLS on
// WHEN every collective is chosen over a grid of ops, groups, sizes, capture states and both
// ported tuners
// THEN the NVLS-off process never launches NVLS, the NVLS-on process answers exactly ChooseAt (the
// default is unchanged), and somewhere on the grid the default does pick NVLS (so the law is not
// vacuous: switching it off changes the launch).
func TestNVLSDisabledNeverLaunchesNVLS(t *testing.T) {
	picked := false
	for _, v := range []string{nccl.Version2307, nccl.Version2312} {
		for _, op := range []Op{AllReduce, AllGather, ReduceScatter} {
			for _, n := range []int{2, 4, 8} {
				for S := int64(1024); S <= 256<<20; S *= 4 {
					S := S * int64(n) * elem
					for _, capture := range []bool{false, true} {
						def, errD := ChooseAt(v, op, n, S, capture)
						on, errOn := ChooseIn(Env{Version: v, NVLS: true}, op, n, S, capture)
						if (errD != nil) != (errOn != nil) || def != on {
							t.Fatalf("%s op %d n %d S %d capture %v: ChooseAt %+v (%v), NVLS on %+v (%v)", v, op, n, S, capture, def, errD, on, errOn)
						}
						off, err := ChooseIn(Env{Version: v, NVLS: false}, op, n, S, capture)
						if err != nil {
							t.Fatalf("%s op %d n %d S %d capture %v, NVLS off: %v", v, op, n, S, capture, err)
						}
						if off.Algo == coll.NCCLNVLS {
							t.Fatalf("%s op %d n %d S %d capture %v: NVLS disabled but chose %+v", v, op, n, S, capture, off)
						}
						picked = picked || def.Algo == coll.NCCLNVLS
					}
				}
			}
		}
	}
	if !picked {
		t.Fatal("NVLS is never chosen with it enabled: the grid does not exercise the switch")
	}
}
