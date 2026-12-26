// Original to blis.

package layered

import (
	"errors"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	lt "github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

var errNoPrice = errors.New("this shape is not lowered")

// failing are operators that answer every question but the price of some steps.
type failing struct {
	*lt.Ops
	fails func(*op.Counts)
}

func (f failing) Counts(l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	defer func() { f.fails(c) }()
	if c.Tokens == 1 {
		return nil, errNoPrice
	}
	return f.Ops.Counts(l, c, dst)
}

// GIVEN a plan construction accepts, whose decode step a layer cannot price WHEN it is probed
// THEN the probe returns the layer's reason; and a defect in the code (a runtime panic) is not
// passed off as a refusal.
func TestProbeReturnsWhatALayerCannotPrice(t *testing.T) {
	in := inputsFor(t, lt.Model(4, 1))
	fails := func(*op.Counts) {}
	in.Layers.Ops = failing{lt.NewOps(in.Plan, lt.All), func(c *op.Counts) { fails(c) }}
	c, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Probe(8); !errors.Is(err, errNoPrice) || !strings.Contains(err.Error(), "layer 5") {
		t.Errorf("got %v, want the layer's own reason", err)
	}
	fails = func(*op.Counts) { var none []int; _ = none[len(none)] }
	defer func() {
		if recover() == nil {
			t.Error("a defect in a layer was returned as a refusal")
		}
	}()
	if c, err = New(in); err != nil {
		t.Fatal(err)
	}
	_ = c.Probe(8)
}

// GIVEN two cores of one plan WHEN one is probed first THEN every step prices the same on both.
func TestProbeChangesNoPrice(t *testing.T) {
	core := func() *Core {
		c, err := New(inputsFor(t, lt.Model(4, 1)))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	plain, probed := core(), core()
	if err := probed.Probe(8); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 4096; n *= 2 {
		for _, r := range []kernel.ReqShape{{Scheduled: n, PromptLen: n}, {Scheduled: 1, Computed: n, PromptLen: n}} {
			b := kernel.Batch{Reqs: []kernel.ReqShape{r}, DecodeThreshold: 8}
			if a, z := plain.StepTime(b), probed.StepTime(b); a.Overlap != z.Overlap || a.Trust != z.Trust {
				t.Errorf("%+v: %v, after a probe %v", r, a.Overlap, z.Overlap)
			}
		}
	}
}
