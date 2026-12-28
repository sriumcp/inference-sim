package gemm_test

import (
	"math"
	"math/rand"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// GIVEN random bf16 products of few tokens on SGLang's own kernels: tiled, tiled in pairs, split over the depth, and direct
// WHEN each is costed
// THEN its blocks cover every output of every token with less than a tile to spare on either side, it reads both operands
// and writes the output, twice the depth is at least twice the reads less the output's and no less work, a split of the depth
// changes no operand's reads from memory, and a product of another type is refused.
func TestAFewTokenProductCoversItsOutputsAndReadsItsOperands(t *testing.T) {
	r, env := rand.New(rand.NewSource(7)), &motif.Env{SMs: 148}
	cost := func(i facts.Instance, s motif.Shape) motif.Work {
		t.Helper()
		f := gemm.BF16Tile
		if i.Kernel == gemm.KernelBF16Direct {
			f = gemm.BF16Direct
		}
		ws, err := f(i, s, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil || len(ws) != 1 {
			t.Fatalf("%+v %+v: %v, %v", i, s, ws, err)
		}
		if s.In = plan.DtypeFP8; true {
			if _, err := f(i, s, motif.Load{}, facts.KernelFacts{}, env, nil); err == nil {
				t.Fatalf("%+v: an fp8 product is costed", i)
			}
		}
		return ws[0]
	}
	for range 2000 {
		s := motif.Shape{M: int64(1 + r.Intn(64)), N: int64(256 + 16*r.Intn(500)), K: int64(1024 * (1 + r.Intn(8))), In: plan.DtypeBF16, Out: plan.DtypeBF16}
		i := facts.Instance{Kernel: gemm.KernelBF16Tile, Tile: [3]uint16{[]uint16{64, 128}[r.Intn(2)], []uint16{8, 16, 32, 64}[r.Intn(4)], 0}}
		apart := float64(1) // the blocks that share an output
		switch r.Intn(4) {
		case 0:
			i.Algo = gemm.AlgoPaired
		case 1:
			i.Split = uint16(2 << r.Intn(2))
			apart = float64(i.Split)
		case 2:
			i = facts.Instance{Kernel: gemm.KernelBF16Direct, Tile: [3]uint16{2, uint16(1 + r.Intn(8)), 0}}
		}
		w := cost(i, s)
		rows, cols := float64(i.Tile[0]), float64(i.Tile[1])
		if i.Algo&gemm.AlgoPaired != 0 {
			rows *= 2 // a pair's blocks come together
		}
		blocks := math.Ceil(float64(s.N)/rows) * math.Ceil(float64(s.M)/cols)
		if i.Algo&gemm.AlgoPaired != 0 {
			blocks *= 2
		}
		if w.Grid != blocks*apart {
			t.Fatalf("%+v of %+v: %v blocks, want %v", i, s, w.Grid, blocks*apart)
		}
		operands, out := float64(2*(s.M+s.N)*s.K), float64(2*s.M*s.N)
		if w.HBM < operands+out {
			t.Fatalf("%+v of %+v: %v bytes, its operands and output are %v", i, s, w.HBM, operands+out)
		}
		deep := s
		deep.K *= 2
		if d := cost(i, deep); d.HBM < 2*w.HBM-out-1 || d.L2 < w.L2 || d.CC < w.CC {
			t.Fatalf("%+v: twice the depth of %+v costs %+v after %+v", i, s, d, w)
		}
		if i.Split > 0 {
			whole := i
			whole.Split = 0
			if u := cost(whole, s); u.HBM != w.HBM {
				t.Fatalf("%+v: %v bytes, %v unsplit", i, w.HBM, u.HBM)
			}
		}
	}
}
