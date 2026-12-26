// EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2). The layered pricing core's
// assembly for a SGLang pool that selects it (pricing: {core: layered}): Layer 6 is the plan's Forward
// (engines/sglang/lower/forward.go), Layer 5 the forward roles with SGLang's row aliases, Layer 4
// SGLang's rules (engines/sglang/kernels/dispatch, handed in by sglang_engine.go, the one file that
// imports the engine) ahead of the libraries' (cuBLAS, NCCL 2.31.2) and the streaming rule, Layer 3 the
// motifs and the waves form, Layer 1 the registry's θ.

package cmd

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/ncclsel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/libsel/nccl"

	// The forward roles and motif families register themselves.
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gdn"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mamba2"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/norm"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/sampling"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/attention"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/coll"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/csa"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/gdn"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/mamba2"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/misc"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/mla"
)

// sglangLayers is what the engine states for the layered core: its Layer 4 rules (given the NCCL
// rule at its release's version) and the rows its launches run that the roles name by vLLM's rows.
type sglangLayers struct {
	Rules       func(nccl rules.Rule) rules.Set
	Facts       facts.Source
	Aliases     map[[2]string][2]string
	RoleAliases map[string]map[[2]string][2]string
	// observe, when set, wraps the core's Layer 4 chooser (tests read the choices through it).
	observe func(dispatch.Chooser) dispatch.Chooser
}

// sglangNCCL is the NCCL the SGLang release image installs (docker/Dockerfile:23,531-535@c4af57ff).
const sglangNCCL = nccl.Version2312

// sglangNCCLEnv is the NCCL SGLang's processes run: the release image's tuner, with NVLS disabled.
// _set_envs_and_config sets NCCL_NVLS_ENABLE to int(enable_nccl_nvls or enable_symm_mem), both
// False by default, whenever the variable is unset (python/sglang/srt/entrypoints/engine.py:1959-1967,
// arg_groups/fields/exec_.py:848-857@c4af57ff), and the release image sets no NCCL_NVLS_ENABLE
// (docker/Dockerfile@c4af57ff).
var sglangNCCLEnv = ncclsel.Env{Version: sglangNCCL, NVLS: false}

// sglangLayeredKernel is k with its step time priced by the layered core over in's plan.
func sglangLayeredKernel(in latencykernel.Inputs, k *latencykernel.Kernel, s sglangLayers) (kernel.Kernel, error) {
	if in.Lowered == nil || len(in.Lowered.Plan.Forward) == 0 {
		return nil, fmt.Errorf("layered pricing core: the SGLang pool states no forward (layer 6)")
	}
	p := &in.Lowered.Plan
	ops, err := forward.New(p)
	if err != nil {
		return nil, err
	}
	ops.Aliases, ops.RoleAliases = s.Aliases, s.RoleAliases
	var choose dispatch.Chooser = rules.Chooser{s.Rules(ncclsel.RuleIn(sglangNCCLEnv)), ncclsel.SetIn(sglangNCCLEnv), cublas.Set(), rules.Streaming}
	if s.observe != nil {
		choose = s.observe(choose)
	}
	ls := layered.Layers{
		Facts:    s.Facts,
		Costs:    motifs.Coster{},
		Prices:   waves.Pricer{},
		Dispatch: choose,
		Ops:      ops,
	}
	core, err := layered.New(layered.Inputs{Plan: p, Chip: in.Chip, Fabric: in.Fabric, Theta: in.Layered, Layers: ls})
	if err != nil {
		return nil, err
	}
	// SGLang has no short-chunk attention class (sglangengine's batches state no threshold but a verify's width).
	if err := core.Probe(1); err != nil {
		return nil, err
	}
	return latencykernel.NewLayered(k, core), nil
}
