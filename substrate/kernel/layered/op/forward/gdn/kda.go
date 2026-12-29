// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Kimi delta attention's core as vLLM 3b3ffc97 runs it for GLM-5.3-Flash under speculation (KimiDeltaAttention._forward,
// vllm/models/glm5next/common/kda.py:958-1430, the custom op that breaks a captured graph).

package gdn

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mgdn "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gdn"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/csa"
)

// FlashKDA is the chunked prefill's row.
var FlashKDA = csa.Row{Library: "flashkda", Variant: "flash_kda_fwd"}

const (
	streams = 3 // query, key and value
	// The gated norm's operations an element, and its exponentials in tenths (the gate's sigmoid).
	gatedNormOps, gatedNormTenths = 8, 20
)

// planarTokens is planar_conv_pays_off's least prefill tokens by a rank's heads (kda_prefill_conv.py:689-710).
var planarTokens = []struct{ heads, tokens int64 }{{64, 1024}, {32, 1536}, {16, 2048}, {8, 4096}, {0, 8192}}

func planar(tokens, heads int64) bool {
	for _, p := range planarTokens {
		if heads >= p.heads {
			return tokens > p.tokens
		}
	}
	return false
}

// kdaCore (plan.RoleKDACore): entry Shape Heads this rank's, HeadDim 128, K the convolution's width, Window 1 where prefix
// caching keeps a prompt's states, M shapeflag's KDA bits; row the Triton recurrent one. A step's verifies update the convolution's window and walk their states in one launch each, or run FlashInfer's
// packed decode alone; its prompts run a convolution, gather their states, run FlashKDA, and scatter the states and the
// checkpoints. Where a step has both, their rows are parted before and merged after. The checkpoint of a chunk of a prompt is
// one state and window a request.
func kdaCore(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	h, w, m := int64(l.Shape.Heads), int64(l.Shape.K), l.Shape.M
	if h <= 0 || w < 2 || l.Shape.HeadDim != headDim || l.Shape.Window < 0 || l.Shape.Dtype != plan.DtypeFP32 {
		return dst, fmt.Errorf("layer 5 (operators): kda core entry (layer %d): %d heads of %d, conv width %d, %s states", l.Layer, h, l.Shape.HeadDim, w, l.Shape.Dtype)
	}
	g := csa.GeometryFor(o, s)
	verifies, prompts := g.Reqs, g.Bp
	if verifies+prompts == 0 {
		return dst, nil
	}
	var wide int64
	if verifies > 0 {
		wide = max(int64(math.RoundToEven(float64(g.Bd)/float64(verifies))), 1)
	}
	tri, gr := o.Row(l), graphed(l, s.Launch)
	at, err := row(o, Aten)
	if err != nil {
		return dst, err
	}
	fk, err := row(o, FlashKDA)
	if err != nil {
		return dst, err
	}
	c := streams * h * headDim
	scan := func(r facts.RowID, k facts.KernelID, x motif.Shape) {
		x.Flags |= gr
		dst = append(dst, tagged(r, dispatch.ProblemScan, k, x))
	}
	copies := func(elems, bytes int64) { dst = append(dst, copyEW(at, elems, bytes, bytes, gr)) }
	packed := m&shapeflag.KDAPacked != 0
	if packed && prompts == 0 {
		fi, err := row(o, FlashInfer)
		if err != nil {
			return dst, err
		}
		scan(fi, mgdn.KernelKDAPacked, motif.Shape{M: verifies, N: wide, K: h, Batch: w})
		return dst, nil
	}
	parts := [2]int64{verifies * wide, g.Pp}
	mixed := verifies > 0 && prompts > 0
	if mixed {
		for _, n := range parts {
			for _, e := range [partedCopies]int64{c, h * headDim, h} { // the channels, the decay's gate and beta
				copies(n*e, n*e*bf16)
			}
		}
	}
	if verifies > 0 {
		scan(tri, mgdn.KernelConvUpdate, motif.Shape{M: verifies, N: c * wide, K: w})
	}
	if prompts > 0 {
		if m&shapeflag.KDAPlanar != 0 && planar(g.Pp, h) {
			scan(tri, mgdn.KernelKDAConv, motif.Shape{M: prompts, N: g.Pp, K: c, Batch: w})
		} else {
			scan(tri, mgdn.KernelConvMixed, motif.Shape{N: prompts, K: g.Sqp, Batch: g.Pp, Groups: c, Wide: [3]int64{w}})
		}
	}
	if verifies > 0 {
		scan(tri, mgdn.KernelKDAWalk, motif.Shape{M: verifies, N: wide, K: h})
	}
	if prompts > 0 {
		state := prompts * h * headDim * headDim
		copies(state, state*fp32)
		x := motif.Shape{M: prompts, N: g.Sqp, K: g.Pp, Groups: h}
		if l.Shape.Window > 0 {
			x.Wide[0] = 1
		}
		scan(fk, mgdn.KernelKDAPrefill, x)
		if l.Shape.Window > 0 {
			n := state + prompts*c*(w-1)
			b := state*fp32 + prompts*c*(w-1)*bf16
			dst = append(dst, tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream, motif.Shape{M: n, N: b, K: b, Batch: 1, Flags: gr}))
		}
		copies(state, state*fp32)
	}
	if mixed {
		for _, n := range parts {
			copies(n*h*headDim, n*h*headDim*bf16)
		}
	}
	if packed { // FusedRMSNormGated, and the copy back of what it returns
		n := (parts[0] + parts[1]) * h * headDim
		dst = append(dst, tagged(tri, dispatch.ProblemElementwise, mgdn.KernelStream, motif.Shape{M: n, N: 2 * n * bf16, K: n * bf16, Batch: gatedNormOps, Groups: gatedNormTenths, Flags: gr}))
		copies(n, n*bf16)
	}
	return dst, nil
}

func kdaKey(o *forward.Lowerer, _ *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	g := csa.GeometryFor(o, s)
	return op.ContextKey{g.Reqs, g.Bd, g.Bp, g.Pp, g.Sqp}, true
}

func init() {
	forward.RegisterRole(plan.RoleKDACore, forward.Role{Context: kdaCore, Class: class, Key: kdaKey})
}
