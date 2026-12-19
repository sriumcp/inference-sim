// Original to blis. EXPERIMENTAL: memo transparency across builds (DESIGN_R4 §6, §2.7.3; W2 finding
// 21). The memos-on build prices a suite of realistic steps and runs this package's memos-off
// build (-tags blis_nomemo) on the same suite as a subprocess, which compares.

package layered

import (
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	lt "github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
)

const memoReference = "LAYERED_MEMO_REFERENCE"

// suite is the steps both builds price: a two-stage model with a drafter, micro-batching, launch
// changes and every count field of the batch, priced exactly, and the same with a grid.
type suite struct {
	Exact, Grid []kernel.StepEstimate
}

func priceSuite(t *testing.T) suite {
	t.Helper()
	p := lt.Model(8, 2)
	p.Drafts.Chain, p.DraftLayers = 2, p.Layers[:3]
	p.Microbatch = true
	p.Launches = []plan.LaunchChange{{FromTokens: 1, ToTokens: 96, PerLayer: -1}, {FromTokens: 97, ToTokens: 9000, PerLayer: 2}}
	in := inputsFor(t, p)
	in.Layers.Ops = lt.NewOps(p, lt.All).WithScan()
	exact, err := New(in)
	if err != nil {
		t.Fatal(err)
	}
	grid := gridded(t, p)
	var s suite
	bs := batches("memo-builds", exact, 300)
	for i, b := range bs {
		// price each batch twice, interleaved with another, as the engine does
		_ = exact.StepTime(bs[(i+7)%len(bs)])
		s.Exact = append(s.Exact, exact.StepTime(b))
		s.Grid = append(s.Grid, grid.StepTime(b))
	}
	return s
}

// GIVEN a suite of realistic steps WHEN the memos-on build and the memos-off build price it THEN
// every exact step is identical, and every step of a kind with a declared grid is within the grid's
// declared bound of the exact price.
func TestMemosOnAndOffPriceTheSameAcrossBuilds(t *testing.T) {
	got := priceSuite(t)
	if ref := os.Getenv(memoReference); ref != "" {
		raw, err := os.ReadFile(ref)
		if err != nil {
			t.Fatal(err)
		}
		var on suite
		if err := json.Unmarshal(raw, &on); err != nil {
			t.Fatal(err)
		}
		if memo.On || len(on.Exact) != len(got.Exact) {
			t.Fatalf("the reference run is the memos-off build (memo.On %v), over the same suite (%d, %d steps)", memo.On, len(on.Exact), len(got.Exact))
		}
		for i := range got.Exact {
			if !reflect.DeepEqual(roundTrip(t, got.Exact[i]), on.Exact[i]) {
				t.Fatalf("step %d: memos off %+v, memos on %+v", i, got.Exact[i], on.Exact[i])
			}
			if d := math.Abs(float64(on.Grid[i].NoOverlap - got.Exact[i].NoOverlap)); d > gridBound*float64(got.Exact[i].NoOverlap)+1 {
				t.Fatalf("step %d: the grid's %v is outside its bound of the exact %v", i, on.Grid[i].NoOverlap, got.Exact[i].NoOverlap)
			}
		}
		t.Logf("memo-builds: compared %d steps", len(got.Exact))
		return
	}
	if !memo.On {
		t.Skip("the memos-on build runs this build as its reference")
	}
	if testing.Short() {
		t.Skip("builds the package a second time")
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	ref := filepath.Join(t.TempDir(), "on.json")
	if err := os.WriteFile(ref, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-tags", "blis_nomemo", "-count=1", "-v", "-run", "^TestMemosOnAndOffPriceTheSameAcrossBuilds$", ".")
	cmd.Env = append(os.Environ(), memoReference+"="+ref)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "memo-builds: compared 300 steps") {
		t.Fatalf("the memos-off build: %v\n%s", err, out)
	}
}

func roundTrip(t *testing.T, e kernel.StepEstimate) kernel.StepEstimate {
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var out kernel.StepEstimate
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
