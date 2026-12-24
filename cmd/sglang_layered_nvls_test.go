// EXPERIMENTAL (DESIGN_R4 §2): the NCCL SGLang's processes run.

package cmd

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"

	sgldispatch "github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// ncclSeen records every NCCL launch the wrapped chooser answers.
type ncclSeen struct {
	next  dispatch.Chooser
	insts []coll.NCCL
}

func (r *ncclSeen) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	ch, err := r.next.Choose(q, env)
	if err == nil && ch.Instance().Kernel == coll.KernelNCCL {
		r.insts = append(r.insts, coll.NCCLOf(ch.Instance()))
	}
	return ch, err
}

// GIVEN the SGLang layered core over Nemotron-3 Super and Kimi-K2.5 at tp 8
// WHEN prefills of 2048 and 8192 tokens and decode batches are priced
// THEN NCCL runs, and never as NVLS: SGLang starts its processes with NCCL_NVLS_ENABLE=0
// (engine.py:1959-1967@c4af57ff), so NCCL's tuner never considers NVLS.
func TestSGLangLayeredNCCLNeverLaunchesNVLS(t *testing.T) {
	for _, name := range []string{sglLayeredNemotron, sglLayeredKimi} {
		in, k := sglangPoolOf(t, name, "layered")
		seen := &ncclSeen{}
		l, err := sglangLayeredKernel(in, k, sglangLayers{Rules: sgldispatch.Set, Facts: sgldispatch.Facts{Next: motifs.FactFree{}},
			Aliases: sglanglower.LayeredAliases(), RoleAliases: sglanglower.LayeredRoleAliases(),
			observe: func(c dispatch.Chooser) dispatch.Chooser { seen.next = c; return seen }})
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{2048, 8192} {
			l.StepTime(prefillBatch(n))
		}
		for _, b := range []int{1, 64, 512} {
			l.StepTime(decodeBatch(b, 4096))
		}
		if len(seen.insts) == 0 {
			t.Fatalf("%s: no NCCL launch priced; the law is vacuous", name)
		}
		for _, n := range seen.insts {
			if n.Algo == coll.NCCLNVLS {
				t.Fatalf("%s: NCCL launched as NVLS %+v", name, n)
			}
		}
	}
}
