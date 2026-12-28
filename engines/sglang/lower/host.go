// Original to blis-sglang. EXPERIMENTAL (DESIGN_R4 §2, Layer 6: host-action counts).

package lower

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// hostActions are the overlap scheduler's host actions per step, counted from SGLang c4af57ff's
// source in substrate/registry/experiments/invariance/attrib/host_counts_l6_sglang.json (each
// action there cites its file:line):
//
//   - Chain is event_loop_overlap's decode iteration (loop top, decode scheduling, run_batch's issue,
//     the decode graph's forward, run_batch's tail): {50 ops, 221 views, 895 frames}. The previous
//     step's result processing ({3, 0, 120}, {0, 0, 27} a request) runs on the same scheduler
//     thread in series with that chain, both beside forward k, so it is folded into Chain and
//     ChainPerRequest and Update stays zero: the compose takes max(device, chain, update), which
//     would price the two as running beside each other.
//   - The decode set stands for every step: decodes outnumber prefills by the output length, and
//     HostActions carries one set (a prefill step's chain is short by about {70, -95, 419} fixed
//     and {15, 12, 202} a request, listed in kernels/BASIS.md).
//   - Pieces: a prefill step under the breakable graph replays layers+1 segments around its layers
//     eager attention breaks; PieceGlue is the replay call alone, {1, 0, 1}.
//   - EagerAttention: an absorbed-MLA break's host work, {5 ops, 64 views, 98 frames} (KV write,
//     FA3, the output copy, the zero-fill and one no-op dispatch).
func hostActions(a *config.ServerArgs, layers int) plan.HostActions {
	return plan.HostActions{Async: !a.DisableOverlapSchedule,
		Chain:           plan.HostCount{Ops: 50 + 3, Views: 221, Frames: 895 + 120},
		ChainPerRequest: plan.HostCount{Frames: 6 + 27},
		Pieces:          layers + 1, PieceGlue: plan.HostCount{Ops: 1, Frames: 1},
		EagerAttention: plan.HostCount{Ops: 5, Views: 64, Frames: 98}}
}

// serialDraftWorker is what EAGLEWorker's host does in a step beyond one forward's work, counted in v0.5.9's source:
//
//   - draft (speculative/eagle_worker.py:532-613, eagle_draft_cuda_graph_runner.py:319-396): 5 operators to allocate the slots,
//     9 to fill and replay the graph, 1 metadata launch, 4 to build the tree; 10 slices; 40 frames.
//   - verify (eagle_worker.py:691-781, eagle_info.py:215-540): 20 operators to pick, read back and place the accepted tokens; 5
//     slices; 40 frames.
//   - draft extend (eagle_worker.py:902-985, eagle_info.py:693-723): 7 operators to prepare it, 10 to fill and replay; 10
//     slices; 40 frames.
//
// serialDraftWorkerPerRequest is verify's walk over the requests (eagle_info.py:396-431): 3 frames each and 7 per accepted
// token, of which every verify has at least one, and a slice of the accepted rows, which are 2 views. The plan does not know
// how many tokens a verify accepts, so the walk over the rest is not counted.
var (
	serialDraftWorker           = plan.HostCount{Ops: 19 + 20 + 17, Views: 10 + 5 + 10, Frames: 40 + 40 + 40}
	serialDraftWorkerPerRequest = plan.HostCount{Views: 2, Frames: 3 + 7}
)

// attentionPlans is what the host does for FlashInfer's compiled attention in a speculative step while the GPU waits
// (layers/attention/flashinfer_backend.py init_forward_metadata_out_graph@v0.5.16; FlashInfer v0.6.12): it lays out and plans
// each captured pass's attention before the pass is replayed.
//
//   - draft (call_begin_forward; decode.py fast_decode_plan): 3 operators for the cache indices, 4 for the host's offsets, 4
//     copies into the graph's buffers, 11 in the plan; 6 slices; 8 frames.
//   - verify (eagle_info.py generate_attn_arg_prefill; prefill.py plan): 7 operators for the indices, 13 to read the offsets
//     back and measure them, 19 to place and pack the mask, 7 to copy and plan; 20 slices; 14 frames.
//
// The drafter's pass over the accepted tokens is planned beside the verify, which hides it.
var attentionPlans = plan.HostCount{Ops: 22 + 46, Views: 6 + 20, Frames: 8 + 14}
