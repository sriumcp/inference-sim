package gemm_test

import (
	"math/rand"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

func serial(t *testing.T, on bool) {
	s := motif.SerialPath
	motif.SerialPath = on
	t.Cleanup(func() { motif.SerialPath = s })
}

// GIVEN random cuBLAS bf16 problems and candidates (tiles, stages, splits, clusters)
// WHEN the motif costs each with the serial path off (round 3) and on (DECODE_GAP §18)
// THEN off states neither a dependent round trip nor a limit on bytes in flight; on, the main loop
// waits one round trip on its first stage and keeps Stages stages of its A tile and its share of the
// B tile in flight (a multicast pair halves B), so InFlight doubles with the stages; the split-K
// reduction waits one round trip on its partials; and every other term of every launch is unchanged.
func TestCublasSerialPathAndBytesInFlight(t *testing.T) {
	r := rand.New(rand.NewSource(18))
	me := &motif.Env{SMs: 132}
	tiles := [][2]uint16{{8, 64}, {16, 128}, {64, 256}, {128, 128}, {256, 128}}
	for i := 0; i < 2000; i++ {
		tl := tiles[r.Intn(len(tiles))]
		inst := facts.Instance{Kernel: gemm.KernelCublas, Tile: [3]uint16{tl[0], tl[1], gemm.BK},
			Stages: uint8(1 + r.Intn(16)), Split: uint16(1 + r.Intn(8)), Algo: gemm.ClusterAlgo(int64(1) << r.Intn(3))}
		s := motif.Shape{M: int64(1 + r.Intn(4096)), N: int64(64 + r.Intn(16384)), K: int64(1024 + r.Intn(16384)), In: plan.DtypeBF16, Out: plan.DtypeBF16}
		if !gemm.Valid(inst, s.K) {
			continue
		}
		serial(t, false)
		off, err := gemm.Cublas(inst, s, motif.Load{}, facts.KernelFacts{}, me, nil)
		if err != nil {
			t.Fatal(err)
		}
		serial(t, true)
		on, err := gemm.Cublas(inst, s, motif.Load{}, facts.KernelFacts{}, me, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(on) != len(off) {
			t.Fatalf("%+v: %d launches on, %d off", inst, len(on), len(off))
		}
		mcB := int64(1)
		if tl[0] >= 128 && tl[1] >= 128 {
			mcB = 2
		}
		want := float64(int64(inst.Stages) * (int64(tl[0]) + int64(tl[1])/mcB) * gemm.BK * 2)
		for j := range on {
			if off[j].Dep != 0 || off[j].InFlight != 0 {
				t.Fatalf("%+v launch %d: round 3 states dep %v in flight %v", inst, j, off[j].Dep, off[j].InFlight)
			}
			if on[j].Dep != 1 {
				t.Errorf("%+v launch %d: dep %v, want 1", inst, j, on[j].Dep)
			}
			if j == 0 && on[j].InFlight != want {
				t.Errorf("%+v: in flight %v, want %v", inst, on[j].InFlight, want)
			}
			if j > 0 && on[j].InFlight != 0 {
				t.Errorf("%+v: the reduction states bytes in flight %v", inst, on[j].InFlight)
			}
			x := on[j]
			x.Dep, x.InFlight = 0, 0
			if x != off[j] {
				t.Errorf("%+v launch %d: the serial path moved another term:\n on %+v\noff %+v", inst, j, on[j], off[j])
			}
		}
		twice := inst
		twice.Stages = inst.Stages * 2
		if twice.Stages <= 32 {
			w2, _ := gemm.Cublas(twice, s, motif.Load{}, facts.KernelFacts{}, me, nil)
			if w2[0].InFlight != 2*on[0].InFlight {
				t.Errorf("%+v: twice the stages, in flight %v -> %v", inst, on[0].InFlight, w2[0].InFlight)
			}
		}
	}
}
