// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

// Package mamba is Layer 4 for vLLM's Mamba2 kernels on the Triton recurrent row, at vllm@3b3ffc977c
// (vllm/model_executor/layers/mamba/ops):
//
//   - selective_state_update takes BLOCK_SIZE_M and its warps from the tuned file of its head dim, state size, state dtype and
//     device at the nearest effective batch, requests times heads (mamba_ssm.py:60-158,632-634). The entries are those of
//     configs/selective_state_update/headdim=64,dstate=128,device_name=NVIDIA_H200,cache_dtype=float32.json; the H100 file has
//     the same from 16 to 4,096.
//   - the scan's kernels are autotuned over the sets their sources list, keyed on the head dims alone and never on the batch, on
//     the profile run's warm-up of up to 32 chunks (mamba_mixer2.py:83,620-650). Which configuration wins cannot be read from
//     the source. The rule takes each set's smallest tile, an assumption kernels/BASIS.md lists: chunk state (32, 32, 32) on 4
//     warps, bmm (64, 32, 32) on 2, chunk scan (32, 32, 32) on 4 (a tile of 32 rows is not among those ssd_chunk_scan.py:27-45
//     drops on Hopper), state passing BLOCK_SIZE 64 and cumsum BLOCK_SIZE_H 2 on Triton's default of 4 warps;
//   - the convolutions launch with constants (causal_conv1d.py).
package mamba

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm2 "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mamba2"
)

// Row is the Triton recurrent row, which the gated-delta-net kernels share (kernels/gdn answers theirs first).
var Row = rules.RowKey{Library: "vllm-csrc", Variant: "triton.recurrent[jit]"}

// Set is the row's rule.
func Set() rules.Set { return rules.Set{ByRow: map[rules.RowKey]rules.Rule{Row: rule}} }

// HeadDim and State are the head dim and state size the tuned file and the smallest tiles are for.
const (
	HeadDim = 64
	State   = 128
)

// tuned is one entry of the tuned file: the state update's launch parameters at an effective batch.
type tuned struct {
	batch  int64
	blockM uint16
	warps  uint8
}

var stateUpdate = []tuned{{8, 8, 4}, {16, 4, 1}, {32, 4, 1}, {64, 4, 1}, {128, 4, 1}, {256, 4, 1}, {512, 4, 1}, {1024, 4, 1}, {2048, 4, 1},
	{4096, 4, 1}, {8192, 4, 1}, {12288, 8, 1}, {16384, 8, 1}, {24576, 8, 1}, {32768, 4, 1}, {49152, 4, 1}, {65536, 8, 2}, {98304, 4, 1},
	{131072, 32, 4}, {196608, 16, 1}, {262144, 16, 1}}

// nearest is the entry whose effective batch is closest to b, the smaller of two as close (min over the file's order).
func nearest(b int64) tuned {
	best, off := stateUpdate[0], int64(-1)
	for _, t := range stateUpdate {
		if d := max(t.batch-b, b-t.batch); off < 0 || d < off {
			best, off = t, d
		}
	}
	return best
}

var instances = map[facts.KernelID]facts.Instance{
	mm2.KernelChunkState: {Kernel: mm2.KernelChunkState, Tile: [3]uint16{32, 32, 32}, Stages: 3, Warps: 4},
	mm2.KernelBmm:        {Kernel: mm2.KernelBmm, Tile: [3]uint16{64, 32, 32}, Stages: 5, Warps: 2},
	mm2.KernelChunkScan:  {Kernel: mm2.KernelChunkScan, Tile: [3]uint16{32, 32, 32}, Stages: 3, Warps: 4},
	mm2.KernelStatePass:  {Kernel: mm2.KernelStatePass, Tile: [3]uint16{64}, Warps: 4},
	mm2.KernelCumsum:     {Kernel: mm2.KernelCumsum, Tile: [3]uint16{2}, Warps: 4},
	mm2.KernelConvFwd:    {Kernel: mm2.KernelConvFwd},
	mm2.KernelConvUpdate: {Kernel: mm2.KernelConvUpdate},
}

func rule(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	k, ok := mm2.KernelOf(s.Flags)
	if ok && k == mm2.KernelSSU {
		if s.Wide[0] != HeadDim || s.Wide[1] != State {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm %s): the state update's tuned file for a head dim of %d and a state of %d was not read", q.Row, s.Wide[0], s.Wide[1])
		}
		t := nearest(max(s.M, 1) * s.N)
		return dispatch.NewKernelChoice(facts.Instance{Kernel: k, Tile: [3]uint16{t.blockM}, Warps: t.warps}), nil
	}
	in, listed := instances[k]
	if !ok || !listed {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm %s): the problem names no Mamba2 kernel vLLM runs (flags %#x)", q.Row, s.Flags)
	}
	return dispatch.NewKernelChoice(in), nil
}
