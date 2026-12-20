package csa

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// next answers every problem it is passed with one kernel, so a test sees who answered.
type next struct{}

const nextKernel facts.KernelID = 1

func (next) Choose(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error) {
	return dispatch.NewKernelChoice(facts.Instance{Kernel: nextKernel}), nil
}

// GIVEN an attention problem whose sliding window (1024, Gemma 4's) sets bits 24-31 of the flags on
// a row that is not the family's, and a tagged problem on the family's row WHEN the chooser answers
// THEN the window problem goes to the engine's other rules and the tagged one is its kernel: the
// tag is read only where the family's kernels run.
func TestTheTagIsReadOnlyOnTheFamilysRows(t *testing.T) {
	c := Chooser{Next: next{}}
	win := &dispatch.Query{Row: facts.Row{Library: "vllm-flash-attn", Variant: "cute.flash_attn_varlen_func[jit]"}}
	win.Desc.Kind = dispatch.ProblemAttention
	win.Desc.Shape.Flags = uint32(1024) << motifs.WindowShift
	if _, ok := mcsa.KernelOf(win.Desc.Shape.Flags); !ok {
		t.Fatal("the window no longer reaches the tag's bits: the test states nothing")
	}
	got, err := c.Choose(win, nil)
	if err != nil || got.Instance().Kernel != nextKernel {
		t.Errorf("window 1024 on another row: kernel %d, %v; want the other rules' %d", got.Instance().Kernel, err, nextKernel)
	}
	tag := &dispatch.Query{Row: facts.Row{Library: "flashmla", Variant: "flash_mla_with_kvcache"}}
	tag.Desc.Kind = dispatch.ProblemAttention
	tag.Desc.Shape.Flags = mcsa.Tag(mcsa.KernelFMLADecode)
	got, err = c.Choose(tag, nil)
	if err != nil || got.Instance().Kernel != mcsa.KernelFMLADecode {
		t.Errorf("tagged on the family's row: kernel %d, %v; want %d", got.Instance().Kernel, err, mcsa.KernelFMLADecode)
	}
}
