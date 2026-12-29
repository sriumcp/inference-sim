// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2).
// The layered pricing core's assembly for a vLLM pool that selects it (pricing: {core: layered}):
// Layer 6 is the plan's Forward (core/lowering/forward.go), Layer 5 the forward roles, Layer 4
// vLLM's rules (engines/vllm/kernels) and the libraries' (cuBLAS, NCCL), Layer 3 the motifs and
// the waves form, Layer 1 the registry's θ. Layer 2 holds no compiled facts yet: no motif of
// this forward reads one (motifs.FactFree refuses any that does).

package kernelmodel

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/fimoe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/ncclsel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"

	kcsa "github.com/inference-sim/inference-sim/engines/vllm/kernels/csa"
	kgdn "github.com/inference-sim/inference-sim/engines/vllm/kernels/gdn"
	kmamba "github.com/inference-sim/inference-sim/engines/vllm/kernels/mamba"

	// The forward roles and motif families register themselves.
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gdn"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/norm"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/sampling"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/attention"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/coll"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/csa"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/fused"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/gate"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/gdn"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/mamba2"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/misc"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/mla"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/qknorm"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/allreduce"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/cache"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fa3"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fa4"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fixed"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fp8linear"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/inductor"
	mlarules "github.com/inference-sim/inference-sim/engines/vllm/kernels/mla"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/scaledmm"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/trtattn"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/xqa"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// layeredKernel is k with its step time priced by the layered core over in's plan; a pool whose
// plan states no forward (an architecture Layer 6 does not lower yet) is refused by the core.
func layeredKernel(in latencykernel.Inputs, k *latencykernel.Kernel) (kernel.Kernel, layeredEnv, error) {
	env := layeredEnv{chip: in.Chip, fabric: in.Fabric, theta: in.Layered}
	core, err := env.core(&in.Lowered.Plan)
	if err != nil {
		return nil, env, err
	}
	if err := core.Probe(decodeThresholdOf(k)); err != nil {
		return nil, env, err
	}
	return latencykernel.NewLayered(k, core), env, nil
}

// layeredEnv is what the layered core reads beside the plan: Layer 1's chip, fabric and θ.
type layeredEnv struct {
	chip   *hardware.Chip
	fabric *hardware.Fabric
	theta  []*coefficient.Set
}

// core is the layered core over plan p in this environment.
func (e layeredEnv) core(p *plan.PoolPlan) (*layered.Core, error) {
	ls, err := layers(p)
	if err != nil {
		return nil, err
	}
	return layered.New(layered.Inputs{Plan: p, Chip: e.chip, Fabric: e.fabric, Theta: e.theta, Options: options(p), Layers: ls})
}

// layers are Layers 2-5 of plan p's forward.
func layers(p *plan.PoolPlan) (layered.Layers, error) {
	ops, err := forward.New(p)
	if err != nil {
		return layered.Layers{}, err
	}
	return layered.Layers{
		Facts:    moe.Facts{Next: motifs.FactFree{}},
		Costs:    motifs.Coster{},
		Prices:   waves.Pricer{},
		Dispatch: kgdn.Chooser{Next: kcsa.Chooser{Next: rules.Chooser{mlarules.Set(), kmamba.Set(), fa3.Set(), cache.Set(), allreduce.Set(), moe.Rules(), ncclsel.Set(), cublas.Set(), fp8linear.Rules(), fixed.Set(), fimoe.Set(), fa4.Set(), xqa.Set(), trtattn.Set(), scaledmm.Set(), inductor.Set(), rules.Streaming}}},
		Ops:      ops,
	}, nil
}

// options are the library options the plan resolves. FA3's ahead-of-time scheduling is on unless
// the model's attention layers use more than one window configuration (the metadata builder's
// aot_schedule, vllm/v1/attention/backends/flash_attn.py:871-891@3b3ffc97). A forward on XQA carries
// the block table's KV tiles: its max_seq_len is the table's columns times the page
// (flashinfer/xqa.py:361-363@f0f9df2b), the columns cdiv(max_model_len, block_size)
// (vllm/v1/core/single_type_kv_cache_manager.py:145-167, kv_cache_interface.py:889-908@3b3ffc97).
func options(p *plan.PoolPlan) uint64 {
	windows := map[int]bool{}
	var o uint64
	for i := range p.Forward {
		l := &p.Forward[i]
		if l.Role != plan.RoleAttention {
			continue
		}
		windows[l.Shape.Window] = true
		if l.KernelImpl.Library == xqa.Library && l.KernelImpl.Variant == xqa.Variant && p.PageTokens > 0 {
			page := int64(p.PageTokens)
			seq := (int64(p.MaxContext) + page - 1) / page * page
			o |= uint64(min((seq+xqa.Tile-1)/xqa.Tile, int64(xqa.OptionTilesMask))) << xqa.OptionTilesShift
		}
	}
	if len(windows) == 1 {
		o |= fa3.OptionAOT
	}
	return o
}
