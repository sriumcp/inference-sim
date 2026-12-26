// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). The step's host actions outside any
// launch, as round 3's pin recipe counts them (step/recipes/vllm-0.35.0.py host_terms and compose,
// :1173-1220; step/shared.py t_drv and piece_pyops, :332-360; 88021c79a).

package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// Host is host work with no launch (KernelHost): Shape M framework operations and views,
// HostFrames Python frames (priced by Layer 1: t_frame where θ has it, else t_pyop), N CUDA-graph replays (one driver call each) and Groups the host
// channel the work runs on (motif.HostStep, HostUpdate or HostSerial). Its Work has Grid 0.
func Host(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.M < 0 || s.N < 0 || s.HostFrames < 0 || s.HostViews < 0 || s.HostUnrecorded < 0 || s.Groups < motif.HostStep || s.Groups > motif.HostSerial {
		return dst, fmt.Errorf("host: actions %d, frames %d, replays %d, channel %d", s.M, s.HostFrames, s.N, s.Groups)
	}
	if s.M == 0 && s.N == 0 && s.HostFrames == 0 && s.HostViews == 0 && s.HostUnrecorded == 0 {
		return dst, nil
	}
	return append(dst, motif.Work{HostOps: float64(s.M), HostViews: float64(s.HostViews), HostFrames: float64(s.HostFrames), HostUnrecorded: float64(s.HostUnrecorded), Replays: float64(s.N), HostChannel: float64(s.Groups)}), nil
}

func init() { Register(KernelHost, Host) }
