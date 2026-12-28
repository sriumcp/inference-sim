// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// The Mamba2 mixer's core (MambaMixer2 between in_proj and the gated norm): the causal conv over the conv
// channels, then the selective state space, as the two pinned engines run it. Cited at SGLang c4af57ff
// (sg) and vLLM 3b3ffc977c (vl).
//
//   - decode rows (one new token on a computed context): causal_conv1d_update, then selective_state_update
//     (sg layers/attention/mamba/mamba.py:686,747; vl mamba_mixer2.py, the decode branch). A decode's work
//     is a constant per request (its state is read and written whole), so decodes are priced from their
//     count alone (DESIGN_R4 §2.9 rule 1); in a full graph the launches run at the graph's padded rows.
//   - prefill rows: causal_conv1d_fn, then mamba_chunk_scan_combined (cumsum, chunk state, state passing,
//     bmm, chunk scan). The engines cut the step's prefill tokens into chunks differently, and the entry's
//     row says which way:
//   - SGLang (row library "sglang"): chunks of L run over the concatenated batch, ceil(T/L) of them,
//     and may span sequences; state passing runs one serial loop over all of them (grid batch axis 1);
//     with a sequence carrying a prefix, the chunk scan runs over the logical chunks (one more per
//     sequence boundary off a multiple of L); then each sequence's final state is recomputed from its
//     last partial chunk (chunk_state_varlen) and scattered into the cache (an index_put) (sg
//     kernels/ops/mamba/triton_ops/ssd_combined.py:127-210, ssd_chunk_state.py:641,
//     ssd_state_passing.py:233; mamba2_metadata.py _query_start_loc_to_chunk_indices_offsets;
//     mamba.py:640). A mixed batch's decode rows run in the extend path as one-token sequences with
//     a prefix (ForwardMode.MIXED).
//   - vLLM (row library "vllm-csrc"): chunks never cross a sequence and sit on multiples of L of its
//     absolute position; state passing loops over each sequence's chunks (grid batch axis the
//     sequences) and writes the final state into the cache; decode rows take the decode branch (vl
//     v1/attention/backends/mamba_attn.py:283-356; ssd_state_passing.py:64-122,158). Under prefix caching
//     the chunk that ends a prompt keeps the state at the last block a later request could reuse: a chunk
//     ends there, the scan leaves every chunk's state in a buffer instead of the cache, one kernel copies
//     the checkpoint and its conv window into a slot of their own, and the final states follow by index
//     (vl v1/core/sched/scheduler.py:597-707; mamba_mixer2.py conv_ssm_forward has_checkpoints;
//     mamba/checkpoint.py store_cache_checkpoints_kernel).
//     With a prefix, the initial states are gathered first (torch.where over the cache rows, sg mamba.py:
//     598-605; vl mamba_mixer2.py:933-940).
//
// Speculative verifies (a chain's Width rows a request on a computed context): the conv update and the state
// update over every row of the request, each row's conv window and state written to the intermediate
// buffers and the cache left for the commit (sg mamba.py:643-746, disable_state_update with
// intermediate_states_buffer and cache_steps the draft tokens); in a full graph at the graph's padded
// requests. SGLang's verify step carries no other rows, and one that does is refused. vLLM schedules
// verifies beside prefills and plain decodes: they take the decode branch, where each row's state and
// window go to a cache slot of its own (vl state_indices_tensor_d, one slot per draft) and acceptance only
// picks the slot, so no commit follows; plain decodes and verifies of fewer drafts beside them run in the same
// two launches, counted at the widest's rows. The mixer is an op of its own that vLLM splits out of piecewise graphs
// (vl config/compilation.py:971-995 vllm::mamba_mixer2), so there its launches are eager.
// The commit (plan.RoleMamba2Commit) then scatters each request's accepted state and window into the
// cache, one launch each over every Mamba layer (sg hybrid_linear_attn_backend.py:1644-1790,
// scatter_mamba_states_after_mtp_verify; kernels/ops/mamba/mamba_state_scatter_triton.py:791-841).
package mamba2

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"sync"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm2 "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mamba2"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// The layouts by the entry row's library.
const (
	LibrarySGLang = "sglang"
	LibraryVLLM   = "vllm-csrc"
)

// aten is the row PyTorch's copies run on (the state gather and scatter).
var aten = [2]string{"pytorch", "aten"}

const (
	queryWidth = 1 // a decode row's scheduled tokens
	convBlock  = 8 // tokens per prefill-conv program (motif/mamba2)
	f32        = 4
	bf16       = 2
)

// geometry is everything the core reads of a step: decode rows Bd (decode branch), and the extend path's
// tokens T, sequences B and those with a prefix, its chunk counts and longest serial run, the conv's
// token blocks launched and busy, and the tail tokens of each sequence's last chunk.
type geometry struct {
	Bd, T, B, Pre, Chunks, ScanChunks, Chain, Launched, Busy, Tail int64
	// Vn verifies of Vw rows each (SGLang: a verify step has no other rows)
	Vn, Vw int64
	// Ckpt is the prompts whose state at a block boundary is kept (vLLM under prefix caching)
	Ckpt int64
}

func (g geometry) key(sglang bool) op.ContextKey {
	if !sglang { // Launched, ScanChunks and Tail follow from the others
		return op.ContextKey{g.Bd, g.T, g.B, g.Pre, g.Chunks, g.Chain, g.Busy, g.Ckpt, g.Vn, g.Vw}
	}
	if g.Vn > 0 {
		return op.ContextKey{g.Vn, 0, -g.Vw} // B is never negative otherwise
	}
	return op.ContextKey{g.Bd, g.T, g.B, g.Pre, g.Chunks, g.ScanChunks, g.Chain, g.Launched, g.Busy, g.Tail}
}

// row is a prefill row: its tokens, those computed before them, and the checkpoint's place among its tokens (0: none).
type row struct{ n, c, keep int64 }

// checkpoint is where in the n tokens after the c computed ones of a prompt of length prompt vLLM keeps a state, in tokens
// from their start (0: nowhere): the last multiple of block below the prompt's end, on the chunk that ends the prompt
// (sched/scheduler.py:597-707@3b3ffc97; other chunks end on the block they cache).
func checkpoint(n, c, prompt, block int64) int64 {
	if block <= 0 || prompt <= 0 || c+n < prompt || c%block != 0 {
		return 0
	}
	return max((prompt-1)/block*block-c, 0)
}

// geometryOf is the step's geometry under layout sglang (true) or vLLM's, chunk size l, mamba block size block (vLLM; 0: no
// prefix caching).
func geometryOf(s *op.Shape, sglang bool, l, block int64) (geometry, error) {
	var g geometry
	vn, vw, listed := forward.VerifiesOf(s)
	if vn > 0 && sglang {
		if s.Decodes.Count > 0 || len(s.Prefill) > listed {
			return geometry{}, fmt.Errorf("layer 5 (operators): mamba2 core: %d verifies beside %d decodes and %d other listed rows are not lowered",
				vn, s.Decodes.Count, len(s.Prefill)-listed)
		}
		return geometry{Vn: vn, Vw: vw}, nil
	}
	if !sglang {
		g.Vn, g.Vw = int64(s.Verifies.Count), vw
	}
	g.Bd = int64(s.Decodes.Count)
	var rows []row
	for _, r := range s.Prefill {
		n, c := int64(r.Scheduled), int64(r.Computed)
		if n <= queryWidth && c > 0 {
			g.Bd++
			continue
		}
		if !sglang && forward.IsVerify(&r) { // verifies of several widths run together (query_start_loc_d), here at the widest
			g.Vn, g.Vw = g.Vn+1, max(g.Vw, n)
			continue
		}
		at := row{n: n, c: c}
		if !sglang {
			at.keep = checkpoint(n, c, int64(r.PromptLen), block)
		}
		rows = append(rows, at)
	}
	if len(rows) == 0 {
		return g, nil
	}
	if sglang {
		// the decode rows join the extend path as one-token sequences with a prefix
		for range g.Bd {
			rows = append(rows, row{n: 1, c: 1})
		}
		g.Bd = 0
	}
	var longest int64
	for _, r := range rows {
		g.T += r.n
		g.B++
		if r.c > 0 {
			g.Pre++
		}
		longest = max(longest, r.n)
		g.Busy += cdiv(r.n, convBlock)
	}
	if sglang {
		g.Launched = g.B * cdiv(longest, convBlock)
		g.Chunks = cdiv(g.T, l)
		g.Chain = g.Chunks
		g.ScanChunks = g.Chunks
		var at int64
		for i, r := range rows {
			if i > 0 && g.Pre > 0 && at%l != 0 {
				g.ScanChunks++
			}
			end := at + r.n
			g.Tail += end - max(at, (end-1)/l*l)
			at = end
		}
		return g, nil
	}
	g.Launched = g.Busy
	for _, r := range rows {
		n := chunksOf(r.c, r.n-r.keep, l)
		if r.keep > 0 {
			n = chunksOf(r.c, r.keep, l) + chunksOf(r.c+r.keep, r.n-r.keep, l)
			g.Ckpt++
		}
		g.Chunks += n
		g.Chain = max(g.Chain, n)
	}
	g.ScanChunks = g.Chunks
	return g, nil
}

// chunksOf is vLLM's chunks of n tokens after c computed ones, cut at multiples of l.
func chunksOf(c, n, l int64) int64 {
	if head := (l - c%l) % l; head > 0 {
		return 1 + cdiv(max(n-head, 0), l)
	}
	return cdiv(n, l)
}

func cdiv(a, b int64) int64 { return (a + b - 1) / b }

func tagged(r facts.RowID, kind dispatch.ProblemKind, k facts.KernelID, s motif.Shape) op.Problem {
	s.Flags |= mm2.Tag(k)
	var p op.Problem
	p.Row = r
	p.Desc = dispatch.ProblemDesc{Kind: kind, Shape: s}
	return p
}

// copyEW is a plain PyTorch copy of elems elements, rd bytes read and wr written.
func copyEW(r facts.RowID, elems, rd, wr int64, g uint32) op.Problem {
	var p op.Problem
	p.Row = r
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: elems, N: rd, K: wr, Batch: 1, Flags: g}}
	return p
}

// entry is the core entry's geometry: heads H, head dim P, groups G, state S, conv channels C, conv width
// W, chunk size L, and the layout.
type entry struct {
	h, p, g, st, c, w, l int64
	block                int64 // the mamba block size under prefix caching (vLLM; 0: off)
	sglang               bool
}

func entryOf(l *plan.LoweredLayer) (entry, error) {
	e := entry{h: int64(l.Shape.Heads), p: int64(l.Shape.HeadDim), g: int64(l.Shape.KVHeads), st: int64(l.Shape.M),
		c: int64(l.Shape.N), w: int64(l.Shape.K), l: int64(l.Shape.Window), block: int64(l.Shape.Experts)}
	switch l.KernelImpl.Library {
	case LibrarySGLang:
		e.sglang = true
	case LibraryVLLM:
	default:
		return e, fmt.Errorf("layer 5 (operators): mamba2 core entry (layer %d) on library %q: no chunk layout", l.Layer, l.KernelImpl.Library)
	}
	if e.h <= 0 || e.p <= 0 || e.g <= 0 || e.h%e.g != 0 || e.st <= 0 || e.w < 2 || e.l <= 0 || e.c != e.h*e.p+2*e.g*e.st || e.block < 0 || e.sglang && e.block > 0 {
		return e, fmt.Errorf("layer 5 (operators): mamba2 core entry (layer %d): heads %d, head dim %d, groups %d, state %d, channels %d, conv width %d, chunk %d",
			l.Layer, e.h, e.p, e.g, e.st, e.c, e.w, e.l)
	}
	return e, nil
}

// core (plan.RoleMamba2Core): entry Shape Heads the heads H on this rank, HeadDim P, KVHeads the groups G
// on this rank, M the state size S, N the conv channels (H·P + 2·G·S), K the conv width, Window the chunk
// size, Experts vLLM's mamba block size under prefix caching (0: off); the row the recurrent Triton row, whose library
// selects the layout.
func core(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	e, err := entryOf(l)
	if err != nil {
		return dst, err
	}
	g, err := geometryOf(s, e.sglang, e.l, e.block)
	if err != nil {
		return dst, err
	}
	gr := forward.GraphFlag(l, s.Launch)
	if !e.sglang && s.Launch != plan.LaunchGraph {
		gr = 0
	}
	r := o.Row(l)
	wide := [3]int64{e.p, e.st}
	// SGLang's two decode kernels are dependent launches (sg causal_conv1d_triton.py:1323, mamba_ssm.py:498, launch_pdl, and each
	// triggers), so in a captured step the state's update is prepared under the convolution's.
	linked := e.sglang && gr != 0
	first := linked && l.Linked > 0 && o.Padded(&s.Counts) <= int64(l.Linked)
	if g.Vn > 0 {
		b := g.Vn + g.Bd
		if gr != 0 && g.T == 0 {
			b = max(b, o.Padded(&s.Counts)/g.Vw) // a graph replays its captured requests
		}
		dst = append(dst,
			tagged(r, dispatch.ProblemScan, mm2.KernelConvUpdate, motif.Shape{M: b, N: e.c, K: e.w, Batch: g.Vw, Groups: 1, Linked: first, Flags: gr}),
			tagged(r, dispatch.ProblemScan, mm2.KernelSSU, motif.Shape{M: b, N: e.h, K: e.g, Batch: g.Vw, Groups: 1, Wide: wide, Linked: linked, Flags: gr}))
	} else if g.Bd > 0 {
		b := g.Bd
		if gr != 0 && g.T == 0 {
			b = max(b, o.Padded(&s.Counts)) // a graph replays its captured rows
		}
		dst = append(dst,
			tagged(r, dispatch.ProblemScan, mm2.KernelConvUpdate, motif.Shape{M: b, N: e.c, K: e.w, Linked: first, Flags: gr}),
			tagged(r, dispatch.ProblemScan, mm2.KernelSSU, motif.Shape{M: b, N: e.h, K: e.g, Wide: wide, Linked: linked, Flags: gr}))
	}
	if g.T == 0 {
		return dst, nil
	}
	at, err := o.RowFor(aten[0], aten[1])
	if err != nil {
		return dst, err
	}
	state := e.h * e.p * e.st
	if g.Pre > 0 {
		dst = append(dst, copyEW(at, g.Pre*state, g.Pre*state*f32, g.Pre*state*f32, gr))
	}
	dst = append(dst,
		tagged(r, dispatch.ProblemScan, mm2.KernelConvFwd, motif.Shape{M: g.T, N: e.c, K: e.w, Batch: g.Launched, Groups: g.Busy,
			Wide: [3]int64{g.B, g.Pre}, Flags: gr}),
		tagged(r, dispatch.ProblemScan, mm2.KernelCumsum, motif.Shape{M: g.Chunks, N: e.h, K: e.l, Batch: g.T, Flags: gr}),
		tagged(r, dispatch.ProblemScan, mm2.KernelChunkState, motif.Shape{M: g.Chunks, N: e.h, K: e.l, Batch: e.g, Wide: wide, Flags: gr}))
	batch := g.B
	if e.sglang {
		batch = 1
	}
	dst = append(dst,
		tagged(r, dispatch.ProblemScan, mm2.KernelStatePass, motif.Shape{M: g.Chunks, N: e.h, K: g.Chain, Batch: batch, Groups: g.Pre, Wide: wide, Flags: gr}),
		tagged(r, dispatch.ProblemScan, mm2.KernelBmm, motif.Shape{M: g.Chunks, N: e.g, K: e.l, Wide: wide, Flags: gr}),
		tagged(r, dispatch.ProblemScan, mm2.KernelChunkScan, motif.Shape{M: g.ScanChunks, N: e.h, K: e.l, Batch: e.g, Wide: wide, Flags: gr}))
	if e.sglang {
		dst = append(dst,
			tagged(r, dispatch.ProblemScan, mm2.KernelStateVarlen, motif.Shape{M: g.B, N: e.h, K: g.Tail, Batch: e.g, Wide: wide, Flags: gr}),
			copyEW(at, g.B*state, g.B*state*f32, g.B*state*f32, gr))
	}
	if g.Ckpt > 0 {
		final := copyEW(at, g.B*state, g.B*state*f32, g.B*state*f32, gr)
		window := e.c * (e.w - 1)
		kept := g.Ckpt * (state*f32 + window*bf16)
		dst = append(dst, final, copyEW(at, g.Ckpt*(state+window), kept, kept, gr), final)
	}
	return dst, nil
}

// key: everything core reads of a step.
func key(_ *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	e, err := entryOf(l)
	if err != nil {
		return op.ContextKey{}, false
	}
	g, err := geometryOf(s, e.sglang, e.l, e.block)
	if err != nil {
		return op.ContextKey{}, false
	}
	k := g.key(e.sglang)
	if g.T == 0 && forward.GraphFlag(l, s.Launch) != 0 { // a verify's T slot is 0 too
		k[1] = -1 - int64(s.Padded) // a graphed decode reads the padded rows (T is 0)
	}
	return k, true
}

// class: entries with the same shape on the same row share their context prices.
func class(l *plan.LoweredLayer) int {
	mu.Lock()
	defer mu.Unlock()
	k := fmt.Sprint(l.Shape, l.KernelImpl, l.Eager, l.Linked)
	c, ok := classes[k]
	if !ok {
		c = len(classes)
		classes[k] = c
	}
	return c
}

var (
	mu      sync.Mutex
	classes = map[string]int{}
)

// norm (plan.RoleMamba2Norm): the gated RMSNorm over the step's padded tokens, one group of N elements per
// group on this rank (entry Shape N the group width, K the groups on this rank).
func norm(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n, g := int64(l.Shape.N), int64(l.Shape.K)
	if n <= 0 || g <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): mamba2 norm entry (layer %d): width %d, groups %d", l.Layer, n, g)
	}
	t := max(o.Padded(c), 1)
	return append(dst, tagged(o.Row(l), dispatch.ProblemElementwise, mm2.KernelGatedNorm,
		motif.Shape{M: t, N: n, K: g, Flags: forward.GraphFlag(l, c.Launch)})), nil
}

// commit (plan.RoleMamba2Commit): after a verify step, each verifying request's accepted state and conv
// window scattered from the intermediate buffers into the cache, one launch each over every Mamba layer.
// Entry Shape: Experts the Mamba layers, Heads H, HeadDim P, M the state S, N the conv channels C, K the
// conv width W (all on this rank). A step with no verify runs none.
func commit(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	layers, h, p, st, c, w := int64(l.Shape.Experts), int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.M), int64(l.Shape.N), int64(l.Shape.K)
	if layers <= 0 || h <= 0 || p <= 0 || st <= 0 || c <= 0 || w < 2 {
		return dst, fmt.Errorf("layer 5 (operators): mamba2 commit entry (layer %d): shape %+v", l.Layer, l.Shape)
	}
	n, width, _ := forward.VerifiesOf(s)
	if n == 0 {
		return dst, nil
	}
	folds := n
	if room := forward.ReplayRing - 2*width; l.Shape.Window == shapeflag.CommitFoldsRecord && width <= room {
		folds = motifs.Cdiv(n*width, room+1) // as if every draft were accepted, which fills the record soonest
	}
	gr, r := forward.GraphFlag(l, s.Launch), o.Row(l)
	var indexed int64
	if l.Shape.Window == shapeflag.CommitIndexed {
		indexed = 1
	}
	state := mm2.KernelStateScatter
	if l.Shape.Dtype == plan.DtypeBF16 {
		state = mm2.KernelConvScatter // the same scatter over 2-byte elements
	}
	return append(dst,
		tagged(r, dispatch.ProblemCopy, state, motif.Shape{M: folds, N: h * p * st, K: layers, Groups: indexed, Flags: gr}),
		tagged(r, dispatch.ProblemCopy, mm2.KernelConvScatter, motif.Shape{M: n, N: c * (w - 1), K: layers, Groups: indexed, Flags: gr})), nil
}

func commitKey(_ *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	n, width, _ := forward.VerifiesOf(s)
	if l.Shape.Window != shapeflag.CommitFoldsRecord {
		width = 0
	}
	return op.ContextKey{n, width}, true
}

func init() {
	forward.RegisterRole(plan.RoleMamba2Core, forward.Role{Context: core, Class: class, Key: key})
	forward.RegisterRole(plan.RoleMamba2Norm, forward.Role{Counts: norm})
	forward.RegisterRole(plan.RoleMamba2Commit, forward.Role{Context: commit, Class: class, Key: commitKey})
}
