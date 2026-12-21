package cublas

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// NvjetSpace is the nvjet candidate space at M <= SmallM: every configuration with M's token tile,
// clustered as the rule clusters, persistent when its tiles exceed the SMs, and every split that
// fits the SMs and keeps two k-blocks (the space the argmin is scored over against the rule).
func NvjetSpace(m, n, k, sms int64, dst []facts.Instance) []facts.Instance {
	m = max(m, 1)
	t := uint16(motifs.Cdiv(m, tokenTileStep) * tokenTileStep)
	for i, c := range nvjetTiles {
		if c.T != t {
			continue
		}
		wt := motifs.Cdiv(n, int64(c.W))
		cl := int64(1)
		for cl*2 <= min(wt, maxCluster) {
			cl *= 2
		}
		grid := motifs.Cdiv(wt, cl) * cl * motifs.Cdiv(m, int64(t))
		algo := gemm.ClusterAlgo(cl)
		maxSplit := int64(1)
		if grid > sms {
			algo |= gemm.AlgoPersistentGrid
		} else {
			maxSplit = max(1, sms/grid)
		}
		for sp := int64(1); sp <= maxSplit; sp++ {
			inst := facts.Instance{Kernel: gemm.KernelCublas, Config: facts.ConfigID(nvjetConfig + i),
				Tile: [3]uint16{c.T, c.W, gemm.BK}, Stages: uint8(c.Stages), Split: uint16(sp), Algo: algo}
			if gemm.Valid(inst, k) {
				dst = append(dst, inst)
			}
		}
	}
	return dst
}
